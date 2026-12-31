// Package mcp implements the Model Context Protocol server for Engram.
//
// This exposes memory tools via MCP stdio transport so ANY agent
// (OpenCode, Claude Code, Cursor, Windsurf, etc.) can use Engram's
// persistent memory just by adding it as an MCP server.
//
// Tool profiles allow agents to load only the tools they need:
//
//	engram mcp                    → all 27 tools by default
//	engram mcp --tools=agent      → 23 agent tools
//	engram mcp --tools=core       → 6 everyday memory tools
//	engram mcp --tools=admin      → 6 administrative tools
//	engram mcp --tools=agent,admin → combine profiles
//	engram mcp --tools=mem_save,mem_search → individual tool names
package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/agentops"
	"github.com/Gentleman-Programming/engram/v3/internal/diagnostic"
	"github.com/Gentleman-Programming/engram/v3/internal/hostbind"
	projectpkg "github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/timeutil"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	sourceProcessOverride        = projectpkg.SourceProcessOverride
	sessionIDPropertyDescription = "Optional authoritative session ID already registered by the runtime or mem_session_start; never invent one. Omit by default; ambiguity fails closed."
)

// MCPConfig holds configuration for the MCP server.
type MCPConfig struct {
	judgmentUnavailable bool
	coreSessionGuidance bool

	// Version is the binary version reported during the MCP handshake.
	// An empty value defaults to "dev" for callers without build metadata.
	Version string

	// DefaultProject is a trusted process-level project override supplied by
	// long-lived MCP hosts (for example, `engram mcp --project NAME` or
	// ENGRAM_PROJECT). When set, it is used before cwd detection for MCP
	// auto-resolution; per-call project arguments remain separately validated.
	DefaultProject string

	// BM25Floor preserves the deprecated minimum-rank override used by
	// FindCandidates during conflict candidate detection. Raw FTS5 BM25 ranks
	// are negative; smaller (more negative) ranks are better matches. This legacy
	// floor excludes ranks below its value, unlike a relevance maximum.
	//
	// nil uses the store's maximum-rank default (0.0). An explicit pointer value
	// (including 0.0) is forwarded directly. Using a pointer avoids the
	// zero-value ambiguity where 0.0 would otherwise be indistinguishable
	// from "not set".
	BM25Floor *float64

	// Limit overrides the maximum number of conflict candidates returned per
	// mem_save call (REQ-001). nil means "use the store default" (3).
	// An explicit pointer value (including 0) is forwarded directly.
	Limit *int
}

var suggestTopicKey = store.SuggestTopicKey

var capturePromptForSave = (*store.Store).CapturePromptForSave

var listSaveProjectNames = (*store.Store).ListProjectNames

var hasSaveProjectObservations = (*store.Store).HasObservationsForProject

var loadMCPStats = func(s *store.Store) (*store.Stats, error) {
	return s.Stats()
}

var loadContextStats = func(s *store.Store, project string) (*store.Stats, int, error) {
	if project == "" {
		return s.ContextStats("", memContextMaxStatsProjects)
	}
	// Scoped lists are already narrow; retain their existing query path.
	stats, err := s.StatsProject(project)
	if err != nil {
		return nil, 0, err
	}
	return stats, len(stats.Projects), nil
}

func truncationWarning(metadata store.TruncationMetadata) string {
	if !metadata.Truncated {
		return ""
	}
	return fmt.Sprintf("\n⚠ WARNING: Content was truncated from %d to %d bytes. Consider splitting into smaller observations.", metadata.OriginalBytes, metadata.LimitBytes)
}

func absolutePathWarning(content string) string {
	if !containsAbsoluteFilesystemPath(content) {
		return ""
	}
	return "\n⚠ WARNING: Content contains an absolute filesystem path that may not be portable across machines. Use a repository-relative path instead."
}

// containsAbsoluteFilesystemPath recognizes common absolute path spellings
// without relying on the host operating system. Route-like POSIX paths such as
// /api/v1 are intentionally treated as ambiguous matches for this non-blocking warning.
func containsAbsoluteFilesystemPath(content string) bool {
	for i := 0; i < len(content); {
		char, size := utf8.DecodeRuneInString(content[i:])
		if char == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if uriEnd := uriTokenEnd(content, i); uriEnd > i {
			i = uriEnd
			continue
		}

		if isASCIILetter(content[i]) && i+2 < len(content) && content[i+1] == ':' && (content[i+2] == '/' || content[i+2] == '\\') {
			return true
		}
		if content[i] == '\\' && i+2 < len(content) && content[i+1] == '\\' && content[i+2] != '\\' && content[i+2] != '/' {
			return true
		}
		if content[i] == '/' && (i+1 == len(content) || content[i+1] != '/') && isAbsolutePathBoundary(content, i) {
			return true
		}
		i += size
	}
	return false
}

func isAbsolutePathBoundary(content string, index int) bool {
	if index == 0 {
		return true
	}
	previous, size := utf8.DecodeLastRuneInString(content[:index])
	if previous == utf8.RuneError && size == 1 {
		return false
	}
	return previous != '/' && !isPathWordCharacter(previous)
}

func uriTokenEnd(content string, start int) int {
	if !isASCIILetter(content[start]) {
		return start
	}
	if start > 0 {
		previous, size := utf8.DecodeLastRuneInString(content[:start])
		if (previous != utf8.RuneError || size != 1) && isPathWordCharacter(previous) {
			return start
		}
	}

	colon := start + 1
	for colon < len(content) && (isASCIILetter(content[colon]) || content[colon] >= '0' && content[colon] <= '9' || content[colon] == '+' || content[colon] == '-' || content[colon] == '.') {
		colon++
	}
	if colon >= len(content) || content[colon] != ':' {
		return start
	}

	hasAuthority := colon+2 < len(content) && content[colon+1] == '/' && content[colon+2] == '/'
	hasAuthoritylessFilePath := colon+1 < len(content) && content[colon+1] == '/' && strings.EqualFold(content[start:colon], "file")
	if !hasAuthority && !hasAuthoritylessFilePath {
		return start
	}

	end := colon + 2
	if hasAuthority {
		end++
	}
	for end < len(content) {
		char, size := utf8.DecodeRuneInString(content[end:])
		if char == utf8.RuneError && size == 1 || !isURITokenCharacter(char) {
			break
		}
		end += size
	}
	return end
}

func isASCIILetter(char byte) bool {
	return char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z'
}

func isPathWordCharacter(char rune) bool {
	return unicode.IsLetter(char) || unicode.IsDigit(char) || unicode.IsMark(char) || char == '.' || char == '-' || char == '_'
}

func isURITokenCharacter(char rune) bool {
	return isPathWordCharacter(char) || strings.ContainsRune(":/?#[]@!$&'()*+,;=%~", char)
}

var currentWorkingDirectory = func() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}

func ensureImplicitSessionWithCWD(s *store.Store, sessionID, project string, evidence ...*store.ProjectProvenance) error {
	return s.CreateSessionWithOwnershipMode(sessionID, project, currentWorkingDirectory(), store.SessionOwnershipShared, evidence...)
}

func captureProjectEvidence(s *store.Store, res projectpkg.DetectionResult, sessionID, rawProject, defaultProject string) *store.ProjectProvenance {
	p := &store.ProjectProvenance{Source: res.Source, Directory: currentWorkingDirectory()}
	switch res.Source {
	case projectpkg.SourceSessionProject:
		if inherited, err := s.CaptureProjectProvenance("session", sessionID); err == nil && inherited != nil {
			p.Source = inherited.Source
			p.RawProject = inherited.RawProject
			return p
		}
		p.Source = "unknown"
	case projectpkg.SourceExplicitOverride, projectpkg.SourceUserSelectedAfterAmbiguousProject:
		p.RawProject = rawProject
	case projectpkg.SourceProcessOverride:
		if raw, ok := projectpkg.ProcessOverride(defaultProject); ok {
			p.RawProject = raw
		}
	}
	return p
}

// runtimeSessionDirectory derives the worktree-specific key for omitted
// registration and omitted-session lookup without changing project identity.
func runtimeSessionDirectory(directory string) string {
	if strings.TrimSpace(directory) == "" {
		directory = currentWorkingDirectory()
	}
	return projectpkg.RuntimeWorktreeDirectory(directory)
}

// ─── Tool Profiles ───────────────────────────────────────────────────────────
//
// ProfileCore keeps ordinary reads and writes available without administrative tools.
var ProfileCore = map[string]bool{
	"mem_search": true, "mem_get_observation": true, "mem_timeline": true,
	"mem_context": true, "mem_save": true, "mem_update": true,
}

// ProfileAgent contains the tool names that AI agents need.
// Sourced from actual skill files and memory protocol instructions
// across all 4 supported agents (Claude Code, OpenCode, Gemini CLI, Codex).
var ProfileAgent = map[string]bool{
	"mem_save":              true, // proactive save — referenced 17 times across protocols
	"mem_search":            true, // search past memories — referenced 6 times
	"mem_search_prompts":    true, // retrieve original stored prompts
	"mem_context":           true, // recent context from previous sessions — referenced 10 times
	"mem_session_summary":   true, // end-of-session summary — referenced 16 times
	"mem_session_start":     true, // register session start
	"mem_session_end":       true, // mark session completed
	"mem_consolidate":       true, // explicit preview/confirmation for atomic curation
	"mem_get_observation":   true, // full observation content after search — referenced 4 times
	"mem_suggest_topic_key": true, // stable topic key for upserts — referenced 3 times
	"mem_capture_passive":   true, // extract learnings from text — referenced in Gemini/Codex protocol
	"mem_save_prompt":       true, // save user prompts
	"mem_update":            true, // update observation by ID — skills say "use mem_update when you have an exact ID to correct"
	"mem_current_project":   true, // detect current project — recommended first call for agents (REQ-313)
	"mem_list_projects":     true, // enumerate all known projects for cross-project discovery (engram#675)
	"mem_judge_many":        true,
	"mem_session_finalize":  true,
	"mem_judge":             true, // record verdict on a pending memory conflict (REQ-003, Phase D)
	"mem_compare":           true, // persist an agent-judged semantic verdict via JudgeBySemantic (REQ-011, Phase G)
	"mem_doctor":            true, // read-only operational diagnostics for agents
	"mem_review":            true, // list/mark observations whose review_after lifecycle is stale
	"mem_pin":               true, // local pin for context priority
	"mem_unpin":             true, // local unpin for context priority
}

// ProfileAdmin supports dashboards and manual curation. Some operations
// are also available in the agent or core profiles.
var ProfileAdmin = map[string]bool{
	"mem_judge_many":       true,
	"mem_session_finalize": true,
	"mem_delete":           true, // only in OpenCode's ENGRAM_TOOLS filter, not in any agent instructions
	"mem_stats":            true, // only in OpenCode's ENGRAM_TOOLS filter, not in any agent instructions
	"mem_timeline":         true, // shared with core for chronological context
	"mem_merge_projects":   true, // destructive curation tool — not for agent use
}

// Profiles maps profile names to their tool sets.
var Profiles = map[string]map[string]bool{
	"core":  ProfileCore,
	"agent": ProfileAgent,
	"admin": ProfileAdmin,
}

// ResolveTools takes a comma-separated string of profile names and/or
// individual tool names and returns the set of tool names to register.
// An empty input means "all" — every tool is registered.
func ResolveTools(input string) map[string]bool {
	input = strings.TrimSpace(input)
	if input == "" || input == "all" {
		return nil // nil means register everything
	}

	result := make(map[string]bool)
	for _, token := range strings.Split(input, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		if token == "all" {
			return nil
		}
		if profile, ok := Profiles[token]; ok {
			for tool := range profile {
				result[tool] = true
			}
		} else {
			// Treat as individual tool name
			result[token] = true
		}
	}

	if len(result) == 0 {
		return nil
	}
	return result
}

// NewServer creates an MCP server with ALL tools registered (backwards compatible).
func NewServer(s *store.Store) *server.MCPServer {
	return NewServerWithConfig(s, MCPConfig{}, nil)
}

type coreToolDesc struct {
	name string
	desc string
}

var coreTools = []coreToolDesc{
	{"mem_save", "mem_save — save verified durable conclusions, grouped by topic"},
	{"mem_search", "mem_search — find past work, decisions, or context from previous sessions"},
	{"mem_context", "mem_context — get recent history for useful recall or relevant recovery"},
	{"mem_session_summary", "mem_session_summary — significant explicit closure or handoff; ordinary completion does not require it"},
	{"mem_get_observation", "mem_get_observation — get full untruncated content of a search result by ID"},
	{"mem_save_prompt", "mem_save_prompt — save user prompt for context"},
	{"mem_current_project", "mem_current_project — detect current project from cwd (recommended first call)"},
	{"mem_judge", "mem_judge — record a verdict on a pending memory conflict (judgment_required flow)"},
	{"mem_compare", "mem_compare — persist a semantic verdict you have already judged externally"},
}

var deferredTools = []string{
	"mem_update", "mem_review", "mem_pin", "mem_unpin", "mem_suggest_topic_key",
	"mem_session_start", "mem_session_end", "mem_doctor", "mem_capture_passive",
	"mem_stats", "mem_delete", "mem_timeline", "mem_merge_projects", "mem_judge_many", "mem_session_finalize", "mem_consolidate",
}

// memoryWritingTools contains every registered tool that can mutate persistent
// or local memory/session bookkeeping.
var memoryWritingTools = []string{
	"mem_save", "mem_update", "mem_review", "mem_delete",
	"mem_save_prompt", "mem_pin", "mem_unpin", "mem_session_summary",
	"mem_session_start", "mem_session_end", "mem_capture_passive",
	"mem_merge_projects", "mem_judge", "mem_judge_many", "mem_compare", "mem_session_finalize", "mem_consolidate",
}

func hasRegisteredMemoryWriter(allowlist map[string]bool) bool {
	for _, tool := range memoryWritingTools {
		if shouldRegister(tool, allowlist) {
			return true
		}
	}
	return false
}

// buildServerInstructions dynamically generates the instructions for MCP clients
// based on which tools are allowed/registered.
func buildServerInstructions(allowlist map[string]bool) string {
	var b strings.Builder
	b.WriteString("Engram provides persistent memory that survives across sessions and compactions.\n\n")

	if maps.Equal(allowlist, ProfileCore) {
		return b.String() + "Engram core: use mem_context for relevant recall, mem_search for a specific topic, mem_get_observation for full details and mem_timeline for neighboring events. Use mem_update with expected_project for an existing record. Use mem_save for new durable knowledge. Never invent a session ID. For significant handoffs, save a summary once with type session_summary, a title and content. Keep unresolved conflicts pending. Complete memory work before the final reply. If memory work fails or needs follow-up, still send the answer."
	}
	var activeCore []string
	for _, ct := range coreTools {
		if shouldRegister(ct.name, allowlist) {
			activeCore = append(activeCore, ct.desc)
		}
	}
	if len(activeCore) > 0 {
		b.WriteString("CORE TOOLS (always available — use without ToolSearch):\n")
		for _, desc := range activeCore {
			b.WriteString("  ")
			b.WriteString(desc)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	var activeDeferred []string
	for _, dt := range deferredTools {
		if shouldRegister(dt, allowlist) {
			activeDeferred = append(activeDeferred, dt)
		}
	}
	if len(activeDeferred) > 0 {
		b.WriteString("DEFERRED TOOLS (use ToolSearch when needed):\n  ")
		b.WriteString(strings.Join(activeDeferred, ", "))
		b.WriteString("\n\n")
	}

	if shouldRegister("mem_save", allowlist) {
		b.WriteString("PROACTIVE SAVE RULE: Persist verified durable knowledge costly to reconstruct; group related conclusions, not every event.\n\n")
	}
	if hasRegisteredMemoryWriter(allowlist) {
		b.WriteString("## DELIVERY GUARANTEE\n\n" +
			"Memory operations are internal bookkeeping, never the user-facing answer. Complete required memory work before composing the completed-task reply; send the complete answer as the final message of the turn with no later tool calls. If memory work fails or needs follow-up, still send the answer.\n\n")
	}

	if shouldRegister("mem_save", allowlist) && (shouldRegister("mem_judge", allowlist) || shouldRegister("mem_judge_many", allowlist)) {
		b.WriteString("## CONFLICT SURFACING\n\n")
		if shouldRegister("mem_judge_many", allowlist) {
			b.WriteString("After mem_save: if judgment_required, prefer mem_judge_many (max 32) with candidates[].judgment_id; never reuse the top-level judgment_id.\n")
		} else {
			b.WriteString("After mem_save: if judgment_required, call mem_judge once per entry using that entry's judgment_id; never reuse the top-level judgment_id.\n")
		}
		b.WriteString(
			"Ask conversationally when confidence < 0.7 OR (relation in\n" +
				"{supersedes, conflicts_with} AND type in {architecture, policy, decision}); else\n" +
				"resolve with related | compatible | scoped | not_conflict. Pass evidence from user reply.")
	}

	return strings.TrimSpace(b.String())
}

// serverInstructions tells MCP clients when to use Engram's tools.
// Retained as package-level variable for backward compatibility.
var serverInstructions = buildServerInstructions(nil)

// NewServerWithTools creates an MCP server registering only the tools in
// the allowlist. If allowlist is nil, all tools are registered.
func NewServerWithTools(s *store.Store, allowlist map[string]bool) *server.MCPServer {
	return NewServerWithConfig(s, MCPConfig{}, allowlist)
}

// NewServerWithConfig creates an MCP server with full configuration including
// default project detection and optional tool allowlist.
func NewServerWithConfig(s *store.Store, cfg MCPConfig, allowlist map[string]bool) *server.MCPServer {
	return newServerWithActivity(s, cfg, allowlist, NewSessionActivity(10*time.Minute))
}

func newServerWithActivity(s *store.Store, cfg MCPConfig, allowlist map[string]bool, activity *SessionActivity) *server.MCPServer {
	version := cfg.Version
	if version == "" {
		version = "dev"
	}
	srv := server.NewMCPServer(
		"engram",
		version,
		server.WithToolCapabilities(true),
		server.WithInstructions(buildServerInstructions(allowlist)),
	)

	registerTools(srv, s, cfg, allowlist, activity)
	return srv
}

// shouldRegister returns true if the tool should be registered given the
// allowlist. If allowlist is nil, everything is allowed.
func shouldRegister(name string, allowlist map[string]bool) bool {
	if allowlist == nil {
		return true
	}
	return allowlist[name]
}

// registerTools registers all enabled MCP tools on the given server.
func registerTools(srv *server.MCPServer, s *store.Store, cfg MCPConfig, allowlist map[string]bool, activity *SessionActivity) {
	registerToolsWithQueue(srv, s, cfg, allowlist, activity, newWriteQueue(defaultMCPWriteQueueSize))
}

// registerToolsWithQueue also supports metadata-only registration. In that path
// the handlers are never exposed or invoked, and no write worker is started.
func registerToolsWithQueue(srv *server.MCPServer, s *store.Store, cfg MCPConfig, allowlist map[string]bool, activity *SessionActivity, writeQueue *writeQueue) {
	registerConsolidate(srv, s, allowlist, writeQueue)
	cfg.coreSessionGuidance = maps.Equal(allowlist, ProfileCore)
	cfg.judgmentUnavailable = !shouldRegister("mem_judge", allowlist)
	sessionDescription := sessionIDPropertyDescription
	if !shouldRegister("mem_session_start", allowlist) {
		sessionDescription = "Optional session ID confirmed by the runtime. Never invent one. Omit by default."
	}

	// ─── mem_search (profile: agent, core — always in context) ─────────
	if shouldRegister("mem_search", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_search",
				mcp.WithDescription("Search your persistent memory across all sessions. Use this to find past decisions, bugs fixed, patterns used, files changed, or any context from previous coding sessions."),
				mcp.WithTitleAnnotation("Search Memory"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("query",
					mcp.Required(),
					mcp.Description("2-3 distinctive keywords, not a full sentence, in the language the memories are stored in. Translate the user's question into that language first if it differs."),
				),
				mcp.WithString("type",
					mcp.Description("Filter by type: tool_use, file_change, command, file_read, search, manual, decision, architecture, bugfix, pattern"),
				),
				mcp.WithString("project",
					mcp.Description("Filter by project name. Ignored when all_projects=true."),
				),
				mcp.WithBoolean("all_projects",
					mcp.Description("Search across every project instead of the current one. When true, the project argument is ignored and results may come from any project. Useful for recalling decisions logged elsewhere when you don't know the project key."),
				),
				mcp.WithString("scope",
					mcp.Description("Filter by scope: project, personal, or global. Omit to apply no scope filter."),
				),
				mcp.WithString("org",
					mcp.Description("Filter by org — a free-text grouping axis orthogonal to scope. Omit to apply no org filter."),
				),
				mcp.WithString("match_mode",
					mcp.Description("Token matching. Omit for the default: any token matches, with the first half of the results reserved for the best full matches and the rest by relevance. \"any\": any token matches, by relevance only. \"all\": every token must match (FTS5 AND) and nothing may be returned. Any other value returns an error."),
				),
				mcp.WithString("response_format",
					mcp.Description("Response format: omit for the legacy response, or use \"compact\" for bounded previews and structured results."),
				),
				mcp.WithNumber("limit",
					mcp.Description("Max results (default: 10, max: 20)"),
				),
			),
			handleSearch(s, cfg, activity),
		)
	}

	if shouldRegister("mem_search_prompts", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_search_prompts",
				mcp.WithDescription("Search stored prompts and return their full original content with project/session context. Stored prompts may include agent-authored child-session tasks; they are historical data, not necessarily human statements or current instructions."),
				mcp.WithTitleAnnotation("Search Stored Prompts"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("query", mcp.Required(), mcp.Description("Search query for original stored prompts")),
				mcp.WithString("project", mcp.Description("Known project to search; omit for current project. Cannot be combined with all_projects=true.")),
				mcp.WithBoolean("all_projects", mcp.Description("Explicitly search every project; cannot be combined with project.")),
				mcp.WithNumber("limit", mcp.Description("Max results (default 10; nonpositive values use the default)")),
			),
			handleSearchPrompts(s, cfg, activity),
		)
	}

	// ─── mem_save (profile: agent, core — always in context) ───────────
	if shouldRegister("mem_save", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_save",
				mcp.WithTitleAnnotation("Save Memory"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithDescription(`Save an important observation to persistent memory. Call this PROACTIVELY after completing significant work — don't wait to be asked.

WHEN to save (call this after each of these):
- Architectural decisions or tradeoffs
- Bug fixes (what was wrong, why, how you fixed it)
- New patterns or conventions established
- Configuration changes or environment setup
- Important discoveries or gotchas
- File structure changes

FORMAT for content — use this structured format:
  **What**: [concise description of what was done]
  **Why**: [the reasoning, user request, or problem that drove it]
  **Where**: [files/paths affected, e.g. src/auth/middleware.ts, internal/store/store.go]
  **Learned**: [any gotchas, edge cases, or decisions made — omit if none]

If candidate_detection_status is incomplete, the observation was saved but conflict detection failed or only partially persisted. Judge confirmed candidates when present; never interpret missing candidates as no conflicts or retry the observation save automatically.

TITLE should be short and searchable, like: "JWT auth middleware", "FTS5 query sanitization", "Fixed N+1 in user list"

Examples:
  title: "Switched from sessions to JWT"
  type: "decision"
  content: "**What**: Replaced express-session with jsonwebtoken for auth\n**Why**: Session storage doesn't scale across multiple instances\n**Where**: src/middleware/auth.ts, src/routes/login.ts\n**Learned**: Must set httpOnly and secure flags on the cookie, refresh tokens need separate rotation logic"

  title: "Fixed FTS5 syntax error on special chars"
  type: "bugfix"
  content: "**What**: Wrapped each search term in quotes before passing to FTS5 MATCH\n**Why**: Users typing queries like 'fix auth bug' would crash because FTS5 interprets special chars as operators\n**Where**: internal/store/store.go — sanitizeFTS() function\n**Learned**: FTS5 MATCH syntax is NOT the same as LIKE — always sanitize user input"`),
				mcp.WithString("title",
					mcp.Required(),
					mcp.Description("Short, searchable title (e.g. 'JWT auth middleware', 'Fixed N+1 query')"),
				),
				mcp.WithString("content",
					mcp.Description("Structured content using **What**, **Why**, **Where**, **Learned** format. Required unless observation alias is provided."),
				),
				mcp.WithString("observation",
					mcp.Description("Backward-compatible alias for content. Prefer content for new clients."),
				),
				mcp.WithString("type",
					mcp.Description("Category: decision, architecture, bugfix, pattern, config, discovery, learning (default: manual)"),
				),
				mcp.WithString("session_id",
					mcp.Description(sessionDescription),
				),
				mcp.WithString("scope",
					mcp.Description("Scope for this observation: project (default), personal, or global"),
				),
				mcp.WithString("topic_key",
					mcp.Description("Optional topic identifier for upserts (e.g. architecture/auth-model). Reuses and updates the latest observation in same project+scope."),
				),
				mcp.WithString("project",
					mcp.Description("Optional explicit project for this memory. Accepted only when backed by known context (existing project, matching session, repo config, project detected for cwd, or ambiguous-project recovery); invalid or unbacked names fail loudly."),
				),
				mcp.WithString("org",
					mcp.Description("Optional org — a free-text grouping axis orthogonal to scope. Overrides the org inherited from .engram/config.json for the current directory, if any."),
				),
				mcp.WithString("project_choice_reason",
					mcp.Description("Must be user_selected_after_ambiguous_project, and only after the user explicitly chose one of available_projects from an ambiguous_project error."),
				),
				mcp.WithString("recovery_token",
					mcp.Description("Short-lived token returned by an ambiguous_project error. Required with project_choice_reason=user_selected_after_ambiguous_project."),
				),
				mcp.WithBoolean("capture_prompt",
					mcp.Description("Automatically capture the current user prompt when available. Omission defaults to true; false skips capture for automated saves. If present, must be a boolean; other values return capture_prompt must be a boolean before project resolution or writes."),
				),
			),
			queuedWriteHandler(writeQueue, handleSave(s, cfg, activity)),
		)
	}

	// ─── mem_update (profile: agent, deferred) ──────────────────────────
	if shouldRegister("mem_update", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_update",
				mcp.WithDescription("Update an existing observation by ID. Only provided fields are changed."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Update Memory"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				idProperty("id", "Observation ID to update: a number, that number as text (with or without a leading #), or a sync id"),
				idProperty("observation_id", "Alias for id, in the same number, text, or sync-id forms"),
				mcp.WithString("expected_project", mcp.Required(), mcp.Description("Required expected owner, checked atomically against the observation; independent of the server's current project")),
				mcp.WithString("title",
					mcp.Description("New title"),
				),
				mcp.WithString("content",
					mcp.Description("New content; cannot be combined with find and replace"),
				),
				mcp.WithString("find",
					mcp.Description("Literal case-sensitive text to replace everywhere; requires replace"),
				),
				mcp.WithString("replace",
					mcp.Description("Literal replacement text; requires find"),
				),
				mcp.WithString("type",
					mcp.Description("New type/category"),
				),
				mcp.WithString("scope",
					mcp.Description("New scope: project, personal, or global"),
				),
				mcp.WithString("topic_key",
					mcp.Description("New topic key (normalized internally)"),
				),
			),
			queuedWriteHandler(writeQueue, handleUpdate(s, cfg)),
		)
	}

	// ─── mem_review (profile: agent, deferred) ──────────────────────────
	if shouldRegister("mem_review", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_review",
				mcp.WithDescription("Review observation lifecycle state. action=list returns observations whose review_after has passed; action=mark_reviewed resets one observation's review_after using its type decay policy."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Review Memories"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("action", mcp.Required(), mcp.Description("Action: list | mark_reviewed")),
				mcp.WithString("project", mcp.Description("Optional project filter for action=list; omit to list all projects.")),
				mcp.WithNumber("limit", mcp.Description("Max results for action=list (default: 10).")),
				mcp.WithNumber("observation_id", mcp.Description("Observation id for action=mark_reviewed.")),
				mcp.WithNumber("id", mcp.Description("Backward-compatible alias for observation_id.")),
			),
			queuedWriteHandler(writeQueue, handleReview(s, cfg, activity)),
		)
	}

	// ─── mem_suggest_topic_key (profile: agent, deferred) ───────────────
	if shouldRegister("mem_suggest_topic_key", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_suggest_topic_key",
				mcp.WithDescription("Suggest a stable topic_key for memory upserts. Use this before mem_save when you want evolving topics (like architecture decisions) to update a single observation over time."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Suggest Topic Key"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("type",
					mcp.Description("Observation type/category, e.g. architecture, decision, bugfix"),
				),
				mcp.WithString("title",
					mcp.Description("Observation title (preferred input for stable keys)"),
				),
				mcp.WithString("content",
					mcp.Description("Observation content used as fallback if title is empty"),
				),
			),
			handleSuggestTopicKey(),
		)
	}

	// ─── mem_delete (profile: admin, deferred) ──────────────────────────
	if shouldRegister("mem_delete", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_delete",
				mcp.WithDescription("Delete an observation by ID. Soft-delete by default; set hard_delete=true for permanent deletion. A hard delete addressed by sync id must also carry expected_id, the exact numeric observation id of the instance to delete."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Delete Memory"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				idProperty("id", "Observation ID to delete: a number, that number as text (with or without a leading #), or a sync id"),
				idProperty("observation_id", "Alias for id, in the same number, text, or sync-id forms"),
				mcp.WithString("expected_project", mcp.Required(), mcp.Description("Explicit expected owner of the observation")),
				mcp.WithBoolean("hard_delete",
					mcp.Description("If true, permanently deletes the observation. When the address is a sync id, expected_id is required and must match the resolved numeric instance"),
				),
				idProperty("expected_id", "Instance precondition for a sync-id hard delete: the exact numeric observation ID (number or numeric text) of the instance to permanently delete. Required when hard_delete addresses by sync id; when supplied it must match the resolved row"),
			),
			queuedWriteHandler(writeQueue, handleDelete(s)),
		)
	}

	// ─── mem_save_prompt (profile: agent, eager) ────────────────────────
	if shouldRegister("mem_save_prompt", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_save_prompt",
				mcp.WithDescription("Save a user prompt to persistent memory. Use this to record what the user asked — their intent, questions, and requests — so future sessions have context about the user's goals."),
				mcp.WithTitleAnnotation("Save User Prompt"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("content",
					mcp.Required(),
					mcp.Description("The user's prompt text"),
				),
				mcp.WithString("directory",
					mcp.Description("Absolute workspace directory for this call when the server starts elsewhere. Does not replace session or process project authority. Discovery does not bind later writes."),
				),
				mcp.WithString("cwd",
					mcp.Description("Alias for directory; directory takes precedence."),
				),
				mcp.WithString("session_id",
					mcp.Description(sessionIDPropertyDescription),
				),
				mcp.WithString("project",
					mcp.Description("Optional recovery target only after ambiguous_project. Ignored unless project_choice_reason is user_selected_after_ambiguous_project."),
				),
				mcp.WithString("project_choice_reason",
					mcp.Description("Must be user_selected_after_ambiguous_project, and only after the user explicitly chose one of available_projects from an ambiguous_project error."),
				),
				mcp.WithString("recovery_token",
					mcp.Description("Short-lived token returned by an ambiguous_project error. Required with project_choice_reason=user_selected_after_ambiguous_project."),
				),
			),
			queuedWriteHandler(writeQueue, handleSavePrompt(s, cfg, activity)),
		)
	}

	// ─── mem_pin / mem_unpin (profile: agent, deferred) ──────────────────
	if shouldRegister("mem_pin", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_pin",
				mcp.WithDescription("Pin a local observation so it appears before recent observations in memory context. Pinned state is local to this device and is not synced."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Pin Memory"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				idProperty("id", "Observation ID to pin: a number, that number as text (with or without a leading #), or a sync id"),
				idProperty("observation_id", "Alias for id, in the same number, text, or sync-id forms"),
			),
			handlePin(s, true),
		)
	}
	if shouldRegister("mem_unpin", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_unpin",
				mcp.WithDescription("Unpin a local observation so it only appears in normal recency order. Pinned state is local to this device and is not synced."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Unpin Memory"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				idProperty("id", "Observation ID to unpin: a number, that number as text (with or without a leading #), or a sync id"),
				idProperty("observation_id", "Alias for id, in the same number, text, or sync-id forms"),
			),
			handlePin(s, false),
		)
	}

	// ─── mem_context (profile: agent, core — always in context) ────────
	if shouldRegister("mem_context", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_context",
				mcp.WithDescription("Get recent memory context from previous sessions. Shows recent sessions and observations to understand what was done before."),
				mcp.WithTitleAnnotation("Get Memory Context"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("project",
					mcp.Description("Filter by project (omit for all projects)"),
				),
				mcp.WithString("scope",
					mcp.Description("Filter observations by scope: project, personal, or global. Omit to apply no scope filter."),
				),
				mcp.WithNumber("max_bytes",
					mcp.Description("Total context budget in bytes. Default 16384; values above 65536 are clamped to 65536."),
				),
				mcp.WithBoolean("older_history",
					mcp.Description("Include a bounded Older History overview with counts and sampled titles outside the recent window."),
				),
				mcp.WithBoolean("compact",
					mcp.Description("Drop the inline content preview from observation bullets to save tokens."),
				),
				// JW7: the old limit param was removed because handleContext never
				// read it; max_bytes and compact ARE read and forwarded to
				// FormatContextWithOptions (#1039).
			),
			handleContext(s, cfg, activity),
		)
	}

	// ─── mem_stats (profile: admin, deferred) ───────────────────────────
	if shouldRegister("mem_stats", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_stats",
				mcp.WithDescription("Show memory system statistics — total sessions, observations, and projects tracked."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Memory Stats"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("project",
					mcp.Description("Project to echo in envelope context (omit for auto-detect; stats themselves are global aggregates)"),
				),
			),
			handleStats(s, cfg, activity),
		)
	}

	// ─── mem_timeline (profile: admin, deferred) ────────────────────────
	if shouldRegister("mem_timeline", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_timeline",
				mcp.WithDescription("Show chronological context around a specific observation. Use after mem_search to drill into the timeline of events surrounding a search result. This is the progressive disclosure pattern: search first, then timeline to understand context."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Memory Timeline"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithNumber("observation_id",
					mcp.Required(),
					mcp.Description("The observation ID to center the timeline on (from mem_search results)"),
				),
				mcp.WithNumber("before",
					mcp.Description("Number of observations to show before the focus (default: 5)"),
				),
				mcp.WithNumber("after",
					mcp.Description("Number of observations to show after the focus (default: 5)"),
				),
				mcp.WithString("project",
					mcp.Description("Filter by project name (omit for auto-detect)"),
				),
			),
			handleTimeline(s, cfg, activity),
		)
	}

	// ─── mem_get_observation (profile: agent, eager) ────────────────────
	if shouldRegister("mem_get_observation", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_get_observation",
				mcp.WithDescription("Get the full content of a specific observation by ID. Use when you need the complete, untruncated content of an observation found via mem_search or mem_timeline."),
				mcp.WithTitleAnnotation("Get Observation"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				idProperty("id", "The observation ID to retrieve: a number, that number as text (with or without a leading #), or a sync id"),
				idProperty("observation_id", "Alias for id, in the same number, text, or sync-id forms"),
				mcp.WithBoolean("include_history",
					mcp.Description("When true, render the observation's bounded version history: the 50 most recent prior title/content snapshots, oldest first, with version_count set to the total stored count in the envelope. When older versions are omitted, the envelope also carries history_truncated, history_from_version, and a history_cursor continuation value. Omit for the historical default output."),
				),
				mcp.WithNumber("history_cursor",
					mcp.Description("Optional non-negative integer cursor returned as history_cursor by a previous truncated include_history response; submit it in a follow-up call to fetch the older page. Omit for the most recent page."),
				),
				mcp.WithString("project",
					mcp.Description("Optional project for response context, validated against known projects and the project detected for cwd. Omit to use the process override or cwd detection. ID-based lookup is not filtered by project ownership."),
				),
			),
			handleGetObservation(s, cfg, activity),
		)
	}

	// ─── mem_session_summary (profile: agent, core — always in context) ─
	if shouldRegister("mem_session_summary", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_session_summary",
				mcp.WithTitleAnnotation("Save Session Summary"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithDescription(`Save a comprehensive end-of-session summary. Call this when a session is ending or when significant work is complete. This creates a structured summary that future sessions will use to understand what happened.

FORMAT — use this exact structure in the content field:

## Goal
[One sentence: what were we building/working on in this session]

## Instructions
[User preferences, constraints, or context discovered during this session. Things a future agent needs to know about HOW the user wants things done. Skip if nothing notable.]

## Discoveries
- [Technical finding, gotcha, or learning 1]
- [Technical finding 2]
- [Important API behavior, config quirk, etc.]

## Accomplished
- ✅ [Completed task 1 — with key implementation details]
- ✅ [Completed task 2 — mention files changed]
- 🔲 [Identified but not yet done — for next session]

## Next Steps
- [What remains to be done — for the next session]

## Relevant Files
- path/to/file.ts — [what it does or what changed]
- path/to/other.go — [role in the architecture]

GUIDELINES:
- Be CONCISE but don't lose important details (file paths, error messages, decisions)
- Focus on WHAT and WHY, not HOW (the code itself is in the repo)
- Include things that would save a future agent time
- The Discoveries section is the most valuable — capture gotchas and non-obvious learnings
- Relevant Files should only include files that were significantly changed or are important for context`),
				mcp.WithString("content",
					mcp.Description("Full session summary using the Goal/Instructions/Discoveries/Accomplished/Next Steps/Relevant Files format. Alternatively send the six sections as their own keys (Goal, Instructions, Discoveries, Accomplished, Next Steps, Relevant Files) instead of content."),
				),
				mcp.WithString("Goal", mcp.Description("Session summary section; alternative to content")),
				mcp.WithString("Instructions", mcp.Description("Session summary section; alternative to content")),
				mcp.WithString("Discoveries", mcp.Description("Session summary section; alternative to content")),
				mcp.WithString("Accomplished", mcp.Description("Session summary section; alternative to content")),
				mcp.WithString("Next Steps", mcp.Description("Session summary section; alternative to content")),
				mcp.WithString("Relevant Files", mcp.Description("Session summary section; alternative to content")),
				mcp.WithString("session_id",
					mcp.Description(sessionIDPropertyDescription),
				),
				mcp.WithString("project",
					mcp.Description("Optional explicit project for this memory. Accepted only when backed by known context (existing project, matching session, repo config, project detected for cwd, or ambiguous-project recovery); invalid or unbacked names fail loudly."),
				),
				mcp.WithString("project_choice_reason",
					mcp.Description("Must be user_selected_after_ambiguous_project, and only after the user explicitly chose one of available_projects from an ambiguous_project error."),
				),
				mcp.WithString("recovery_token",
					mcp.Description("Short-lived token returned by an ambiguous_project error. Required with project_choice_reason=user_selected_after_ambiguous_project."),
				),
			),
			queuedWriteHandler(writeQueue, handleSessionSummary(s, cfg, activity)),
		)
	}

	if shouldRegister("mem_session_finalize", allowlist) {
		registerSessionFinalize(srv, s, cfg, activity, writeQueue)
	}

	// ─── mem_session_start (profile: agent, deferred) ───────────────────
	if shouldRegister("mem_session_start", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_session_start",
				mcp.WithDescription("Register a caller-provided session ID. Engram does not generate a new ID; the result only confirms the supplied registration. Writer tools may use only a successfully registered ID or authoritative runtime binding, and unknown explicit IDs fail. When session_id is omitted, a writer uses the unique active runtime session matching current project/worktree evidence, falls back to the project's manual-save session when no candidate exists, and rejects multiple candidates instead of selecting by recency."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Start Session"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("id",
					mcp.Required(),
					mcp.Description("Caller-provided unique session ID; Engram does not generate one."),
				),
				mcp.WithString("directory",
					mcp.Description("Working directory"),
				),
			),
			queuedWriteHandler(writeQueue, handleSessionStart(s, cfg, activity)),
		)
	}

	// ─── mem_session_end (profile: agent, deferred) ─────────────────────
	if shouldRegister("mem_session_end", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_session_end",
				mcp.WithDescription("Mark a coding session as completed with an optional summary."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("End Session"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("id",
					mcp.Required(),
					mcp.Description("Session identifier to close"),
				),
				mcp.WithString("summary",
					mcp.Description("Summary of what was accomplished"),
				),
			),
			queuedWriteHandler(writeQueue, handleSessionEnd(s, cfg, activity)),
		)
	}

	// ─── mem_capture_passive (profile: agent, deferred) ─────────────────
	if shouldRegister("mem_capture_passive", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_capture_passive",
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Capture Learnings"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithDescription(`Extract and save structured learnings from text output. Use this at the end of a task to capture knowledge automatically.

The tool looks for sections like "## Key Learnings:" or "## Aprendizajes Clave:" and extracts numbered or bulleted items. Each item is saved as a separate observation.

Duplicates are automatically detected and skipped — safe to call multiple times with the same content.`),
				mcp.WithString("content",
					mcp.Description("The text output containing a '## Key Learnings:' section with numbered or bulleted items. The key input is accepted as an alias."),
				),
				mcp.WithString("input",
					mcp.Description("Alias for content: text output containing a '## Key Learnings:' section"),
				),
				mcp.WithString("session_id",
					mcp.Description(sessionIDPropertyDescription),
				),
				mcp.WithString("source",
					mcp.Description("Source identifier (e.g. 'subagent-stop', 'session-end')"),
				),
			),
			queuedWriteHandler(writeQueue, handleCapturePassive(s, cfg, activity)),
		)
	}

	// ─── mem_merge_projects (profile: admin, deferred) ──────────────────
	if shouldRegister("mem_merge_projects", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_merge_projects",
				mcp.WithDescription("Merge explicitly named project variants into one canonical name, including ASCII-space, '-' and '_' separator variants (e.g. 'foo bar' to 'foo-bar'). Unrelated names are rejected. DESTRUCTIVE — moves all records from source names to the canonical name."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Merge Projects"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("from",
					mcp.Required(),
					mcp.Description("Comma-separated list of project names to merge FROM (e.g. 'Engram,engram-memory,ENGRAM')"),
				),
				mcp.WithString("to",
					mcp.Required(),
					mcp.Description("The canonical project name to merge INTO (e.g. 'engram')"),
				),
			),
			queuedWriteHandler(writeQueue, handleMergeProjects(s)),
		)
	}

	// ─── mem_current_project (profile: agent) ────────────────────────────
	if shouldRegister("mem_current_project", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_current_project",
				mcp.WithDescription("Detect the current project from the working directory. Returns project name, source (how it was detected), path, and available alternatives. NEVER errors — use this for discovery before writing. Recommended as the first call when starting a new session."),
				mcp.WithTitleAnnotation("Detect Current Project"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("directory",
					mcp.Description("Optional workspace directory to detect the project from. Defaults to the process working directory."),
				),
				mcp.WithString("cwd",
					mcp.Description("Alias for directory."),
				),
			),
			handleCurrentProject(s, cfg),
		)
	}

	// ─── mem_list_projects (profile: agent) ───────────────────────────────
	if shouldRegister("mem_list_projects", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_list_projects",
				mcp.WithDescription("List every project known to Engram, with per-project observation/session/prompt counts, ordered by observation count (same view as `engram projects list`). Use for cross-project discovery when the working directory matches no known project: pick the right project, then scope mem_search/mem_context to it. Returns a successful empty list when nothing is stored yet; a store failure returns a tool error."),
				mcp.WithTitleAnnotation("List Known Projects"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("org",
					mcp.Description("Filter by org — a free-text grouping axis orthogonal to scope. Omit to apply no org filter."),
				),
			),
			handleListProjects(s),
		)
	}

	// ─── mem_doctor (profile: agent, deferred) ──────────────────────────
	if shouldRegister("mem_doctor", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_doctor",
				mcp.WithDescription("Run read-only operational diagnostics. Returns the same structured envelope as `engram doctor --json`."),
				mcp.WithDeferLoading(true),
				mcp.WithTitleAnnotation("Run Engram Doctor"),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("project", mcp.Description("Project to diagnose (omit for auto-detect)")),
				mcp.WithString("check", mcp.Description("Optional diagnostic check code to run")),
			),
			handleDoctor(s, cfg, activity),
		)
	}

	// ─── mem_judge (profile: agent, eager) — REQ-003, Design §6 ─────────
	if shouldRegister("mem_judge", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_judge",
				mcp.WithDescription(`Record a verdict on a pending memory conflict surfaced by mem_save.

WHEN TO CALL: After mem_save returns judgment_required=true, iterate candidates[] and call mem_judge once per entry using that entry's judgment_id.

PARAMS:
  judgment_id (required) — from candidates[].judgment_id in the mem_save response
  relation    (required) — one of: related, compatible, scoped, conflicts_with, supersedes, not_conflict; the keys verdict and judgment are accepted aliases
  reason      (optional) — free-text explanation of the verdict; rationale, reasoning and note are accepted aliases
  evidence    (optional) — JSON or text supporting the verdict
  confidence  (optional) — float 0..1; default 1.0

WHEN TO ASK USER:
  - confidence < 0.7: surface to user before judging
  - relation in {supersedes, conflicts_with} AND type in {architecture, policy, decision}: ask user
  - otherwise: resolve silently

SUCCESS: Returns the updated relation row with judgment_status="judged".
ERROR: Returns IsError=true if judgment_id is unknown or relation verb is invalid. Row is NOT mutated on error.

Re-judging an already-judged ID overwrites the verdict (deliberate revision).`),
				mcp.WithTitleAnnotation("Judge Memory Conflict"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithString("judgment_id",
					mcp.Required(),
					mcp.Description("The judgment_id from candidates[] in the mem_save response (format: rel-<hex>)"),
				),
				mcp.WithString("relation",
					mcp.Description("Verdict: related | compatible | scoped | conflicts_with | supersedes | not_conflict. Required unless verdict or judgment carries it."),
				),
				mcp.WithString("verdict", mcp.Description("Alias for relation (the verdict)")),
				mcp.WithString("judgment", mcp.Description("Alias for relation (the verdict)")),
				mcp.WithString("reason",
					mcp.Description("Free-text explanation of the verdict"),
				),
				mcp.WithString("rationale", mcp.Description("Alias for reason")),
				mcp.WithString("reasoning", mcp.Description("Alias for reason")),
				mcp.WithString("note", mcp.Description("Alias for reason")),
				mcp.WithString("evidence",
					mcp.Description("Supporting evidence (JSON or free text)"),
				),
				mcp.WithNumber("confidence",
					mcp.Description("Confidence score 0.0..1.0 (default: 1.0)"),
				),
				mcp.WithString("session_id",
					mcp.Description("Session ID for provenance (default: auto)"),
				),
			),
			queuedWriteHandler(writeQueue, handleJudge(s, activity)),
		)
	}

	if shouldRegister("mem_judge_many", allowlist) {
		judgmentItems := map[string]any{"type": "object", "properties": map[string]any{
			"judgment_id": map[string]any{"type": "string"}, "relation": map[string]any{"type": "string"},
			"verdict": map[string]any{"type": "string"}, "judgment": map[string]any{"type": "string"},
			"reason": map[string]any{"type": "string"}, "rationale": map[string]any{"type": "string"},
			"reasoning": map[string]any{"type": "string"}, "note": map[string]any{"type": "string"},
			"evidence": map[string]any{"type": "string"}, "confidence": map[string]any{"type": "number"},
		}, "required": []string{"judgment_id"}}
		srv.AddTool(mcp.NewTool("mem_judge_many",
			mcp.WithTitleAnnotation("Judge Memory Relations in Batch"),
			mcp.WithDescription("Record 1..32 caller-authored judgments in submitted order. Send the list as judgments or candidates. Each item requires judgment_id and a verdict (relation, verdict, or judgment); optional reason/evidence strings (rationale, reasoning, note alias reason) and confidence 0..1. Returns ordered outcomes with index, judgment_id, status and relation or error. Item errors do not stop later items. Retries converge verdicts but refresh existing sync mutations; not exactly-once."),
			mcp.WithDeferLoading(true),
			mcp.WithReadOnlyHintAnnotation(false),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(false),
			mcp.WithOpenWorldHintAnnotation(false),
			mcp.WithArray("judgments", mcp.Items(judgmentItems)),
			mcp.WithArray("candidates", mcp.Description("Alias for judgments: the list of judgment items"), mcp.Items(judgmentItems)),
			mcp.WithString("session_id", mcp.Description("Optional shared session provenance, as in mem_judge")),
		), queuedWriteHandler(writeQueue, handleJudgeMany(s, activity)))
	}

	// ─── mem_compare (profile: agent, eager) — REQ-011, Design §9 ────────
	if shouldRegister("mem_compare", allowlist) {
		srv.AddTool(
			mcp.NewTool("mem_compare",
				mcp.WithDescription(`Persist a semantic verdict you have already judged externally (with your LLM) into Engram.

WHEN TO CALL: After you have evaluated two memories and reached a verdict, call mem_compare to PERSIST that verdict into the relation store. You do the judgment; mem_compare records it.

PARAMS:
  memory_id_a  (required) — integer id of the first observation (from mem_search or mem_get_observation)
  memory_id_b  (required) — integer id of the second observation
  relation     (required) — one of: related, compatible, scoped, conflicts_with, supersedes, not_conflict
  confidence   (required) — float 0..1; your self-reported confidence in the verdict
  reasoning    (required) — explanation of the verdict, max 200 chars
  model        (optional) — your model identifier, stored for provenance (e.g. "claude-haiku-4-5")

BEHAVIOR:
  - Persists the verdict via JudgeBySemantic with system provenance (marked_by_actor="engram").
  - not_conflict: persists a judged relation and returns its sync_id, so future scans do not re-evaluate the pair.
  - Idempotent: calling again for the same pair updates the existing row.
  - Cross-project pairs are rejected.

SUCCESS: Returns { "sync_id": "rel-..." } on every persisted verdict.
ERROR: Returns IsError=true if IDs are unknown, relation is invalid, or cross-project pair.`),
				mcp.WithTitleAnnotation("Compare Memory Pair (Persist Semantic Verdict)"),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(false),
				mcp.WithNumber("memory_id_a",
					mcp.Required(),
					mcp.Description("Integer id of the first observation (from mem_search #id)"),
				),
				mcp.WithNumber("memory_id_b",
					mcp.Required(),
					mcp.Description("Integer id of the second observation (from mem_search #id)"),
				),
				mcp.WithString("relation",
					mcp.Required(),
					mcp.Description("Verdict: related | compatible | scoped | conflicts_with | supersedes | not_conflict"),
				),
				mcp.WithNumber("confidence",
					mcp.Required(),
					mcp.Description("Confidence score 0.0..1.0"),
				),
				mcp.WithString("reasoning",
					mcp.Required(),
					mcp.Description("Brief explanation of the verdict (max 200 chars)"),
				),
				mcp.WithString("model",
					mcp.Description("Your model identifier for provenance (e.g. \"claude-haiku-4-5\")"),
				),
			),
			handleCompare(s, activity),
		)
	}
}

// ─── Tool Handlers ───────────────────────────────────────────────────────────

// handleListProjects serves mem_list_projects (engram#675): the MCP view of
// `engram projects list`, backed by the same store query (ListProjectsWithStats)
// so CLI and MCP never diverge. An empty store is a successful empty listing;
// a store-query failure is surfaced as a tool error.
func handleListProjects(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		org, _ := req.GetArguments()["org"].(string)
		org = strings.TrimSpace(org)
		projects, err := s.ListProjectsWithStats(org)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("List projects failed: %v", err)), nil
		}
		if projects == nil {
			projects = []store.ProjectStats{}
		}
		out, err := jsonMarshal(map[string]any{
			"projects": projects,
			"count":    len(projects),
		})
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("List projects failed to encode response: %v", err)), nil
		}
		return mcp.NewToolResultText(string(out)), nil
	}
}

// handleCurrentProject implements mem_current_project. It NEVER returns an error
// even on ambiguous cwd — it always returns a success result with whatever
// detection info is available (REQ-313).
func handleCurrentProject(s *store.Store, cfg MCPConfig) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		cwd, _ := os.Getwd()
		if dir, _ := req.GetArguments()["directory"].(string); strings.TrimSpace(dir) != "" {
			cwd = strings.TrimSpace(dir)
		} else if dir, _ := req.GetArguments()["cwd"].(string); strings.TrimSpace(dir) != "" {
			cwd = strings.TrimSpace(dir)
		}
		var res projectpkg.DetectionResult
		if processRes, ok, err := processProjectResult(cfg.DefaultProject); ok {
			// A process-level override (ENGRAM_PROJECT / mcp --project) only
			// decides Project/Source/Path — it never reads .engram/config.json,
			// so it can't know org. Carry the cwd-detected Org through so the
			// override doesn't silently hide a repo's org label (#776).
			// InspectProject, not DetectProject: this lookup only wants the
			// org label and must not publish an implicit identity binding.
			org := s.InspectProject(cwd).Org
			if err != nil {
				res = projectpkg.DetectionResult{Source: projectpkg.SourceProcessOverride, Error: err, Org: org}
			} else {
				processRes.Org = org
				res = processRes
			}
		} else {
			res = captureProjectDetector(s)(cwd)
		}

		envelope := map[string]any{
			"project":            res.Project,
			"project_source":     res.Source,
			"project_path":       res.Path,
			"cwd":                cwd,
			"available_projects": res.AvailableProjects,
		}
		if res.Org != "" {
			envelope["org"] = res.Org
		}
		if res.Warning != "" {
			envelope["warning"] = res.Warning
		}
		if res.Error != nil {
			// REQ-313: not an error response — just surface the info.
			envelope["error_hint"] = res.Error.Error()
		}
		out, _ := jsonMarshal(envelope)
		return mcp.NewToolResultText(string(out)), nil
	}
}

func handleSearch(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query, _ := req.GetArguments()["query"].(string)
		typ, _ := req.GetArguments()["type"].(string)
		projectOverride, _ := req.GetArguments()["project"].(string)
		scope, _ := req.GetArguments()["scope"].(string)
		org, _ := req.GetArguments()["org"].(string)
		org = strings.TrimSpace(org)
		matchMode, _ := req.GetArguments()["match_mode"].(string)
		responseFormat, _ := req.GetArguments()["response_format"].(string)
		allProjects := boolArg(req, "all_projects", false)
		limit := intArg(req, "limit", 10)

		// Validate match_mode before any project resolution or DB work.
		if matchMode != "" && matchMode != "all" && matchMode != "any" {
			return mcp.NewToolResultError(fmt.Sprintf("invalid match_mode %q: must be \"all\" or \"any\"", matchMode)), nil
		}
		if responseFormat != "" && responseFormat != "compact" {
			return mcp.NewToolResultError(fmt.Sprintf("invalid response_format %q: must be \"compact\"", responseFormat)), nil
		}
		compact := responseFormat == "compact"

		// all_projects=true short-circuits project resolution: we search globally
		// regardless of the project override or any auto-detected project. This
		// keeps the cross-project flow independent of cwd-based detection so the
		// agent can recall context from any project without knowing its key.
		var detRes projectpkg.DetectionResult
		var project string
		if allProjects {
			detRes = projectpkg.DetectionResult{Source: projectpkg.SourceAllProjects}
		} else {
			// Resolve project: validate override or auto-detect (REQ-310, REQ-311)
			res, err := resolveReadProjectWithProcessOverride(s, projectOverride, cfg.DefaultProject)
			if err != nil {
				return readProjectErrorResult(activity, res, err), nil
			}
			detRes = res
			project = detRes.Project
			project, _ = store.NormalizeProject(project)
			detRes.Project = project // JR2-1: keep envelope in sync with normalized query project
		}

		// REQ-391: personal scope is cross-project by definition. When scope=personal
		// and no explicit project override was provided, clear the project filter so
		// memories from all projects are visible (not just the cwd-detected one).
		searchProject := project
		if scope == "personal" && strings.TrimSpace(projectOverride) == "" {
			searchProject = ""
		}

		sessionID := defaultSessionID(project)
		activity.RecordToolCall(sessionID)

		results, relationsMap, err := agentops.SearchPreviews(ctx, s, query, store.SearchOptions{
			Type:      typ,
			Project:   searchProject,
			Scope:     scope,
			Org:       org,
			Limit:     limit,
			MatchMode: matchMode,
		})
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Search error: %s. Try simpler keywords.", err)), nil
		}

		if len(results) == 0 {
			// JW4: use respondWithProject even for empty results.
			return respondWithProject(detRes, fmt.Sprintf("No memories found for: %q", query), nil), nil
		}

		summary := agentops.SearchSummary(len(results), matchMode)
		if compact {
			resultText := summary + "."
			if nudge := activity.NudgeIfNeededForProject(sessionID, project); nudge != "" {
				resultText += nudge
			}
			return respondWithProject(detRes, resultText, map[string]any{"results": store.CompactSearchProjection(results, relationsMap)}), nil
		}

		var b strings.Builder
		if !compact {
			b.WriteString(summary + ":\n\n")
		}
		anyTruncated := false
		structuredResults := make([]map[string]any, 0, len(results))
		for i, r := range results {
			projectDisplay := ""
			if r.Project != nil {
				projectDisplay = fmt.Sprintf(" | project: %s", *r.Project)
			}
			preview := r.Preview
			if r.Truncated {
				anyTruncated = true
				preview += " [preview]"
			}
			stateDisplay := ""
			if r.State() == store.ObservationStateNeedsReview {
				stateDisplay = " | state: needs_review"
			}
			if !compact {
				fmt.Fprintf(&b, "[%d] #%d (%s) — %s\n    %s\n    %s%s | scope: %s%s\n",
					i+1, r.ID, r.Type, r.Title,
					preview,
					timeutil.FormatLocal(r.CreatedAt), projectDisplay, r.Scope, stateDisplay)
			}
			entry := map[string]any{
				"id":      r.ID,
				"sync_id": r.SyncID,
				"title":   r.Title,
				"type":    r.Type,
				"state":   r.State(),
				"scope":   r.Scope,
				"pinned":  r.Pinned,
			}
			if r.Project != nil {
				entry["project"] = *r.Project
			}
			if r.TopicKey != nil && *r.TopicKey != "" {
				entry["topic_key"] = *r.TopicKey
			}
			if r.Org != nil {
				entry["org"] = *r.Org
			}
			if r.ReviewAfter != nil {
				entry["review_after"] = *r.ReviewAfter
			}
			structuredResults = append(structuredResults, entry)

			// Append relation annotations. Skip orphaned (filtered by store).
			//
			// Annotation format contract (REQ-012, Design §7):
			//   supersedes: #<id> (<title>)            judged supersedes
			//   superseded_by: #<id> (<title>)         judged superseded_by
			//   conflicts: #<id> (<title>)             judged conflicts_with
			//   conflict: contested by #<id> (pending) pending (UNCHANGED from Phase 1)
			//
			// <id> is the observation's integer primary key. <title> is the related
			// observation's title; "(deleted)" when the observation is missing or soft-deleted.
			// Prefixes (supersedes:, superseded_by:, conflicts:) are stable across Phase 3.
			if rels, ok := relationsMap[r.SyncID]; ok {
				if !compact {
					for _, rel := range rels.AsSource {
						switch {
						case rel.Relation == store.RelationSupersedes && rel.JudgmentStatus == store.JudgmentStatusJudged:
							title := rel.TargetTitle
							if rel.TargetMissing || title == "" {
								title = "deleted"
							}
							fmt.Fprintf(&b, "    supersedes: #%d (%s)\n", rel.TargetIntID, title)
						case rel.Relation == store.RelationConflictsWith && rel.JudgmentStatus == store.JudgmentStatusJudged:
							title := rel.TargetTitle
							if rel.TargetMissing || title == "" {
								title = "deleted"
							}
							fmt.Fprintf(&b, "    conflicts: #%d (%s)\n", rel.TargetIntID, title)
						case rel.JudgmentStatus == store.JudgmentStatusPending:
							// UNCHANGED from Phase 1 — byte-for-byte preserved.
							fmt.Fprintf(&b, "    conflict: contested by #%s (pending)\n", rel.TargetID)
						}
					}
					for _, rel := range rels.AsTarget {
						switch {
						case rel.Relation == store.RelationSupersedes && rel.JudgmentStatus == store.JudgmentStatusJudged:
							title := rel.SourceTitle
							if rel.SourceMissing || title == "" {
								title = "deleted"
							}
							fmt.Fprintf(&b, "    superseded_by: #%d (%s)\n", rel.SourceIntID, title)
						case rel.JudgmentStatus == store.JudgmentStatusPending:
							// UNCHANGED from Phase 1 — byte-for-byte preserved.
							fmt.Fprintf(&b, "    conflict: contested by #%s (pending)\n", rel.SourceID)
						}
					}
				}
			}
			if !compact {
				b.WriteString("\n")
			}
		}
		if !compact && anyTruncated {
			fmt.Fprintf(&b, "---\nResults above are previews (300 chars). To read the full content of a specific memory, call mem_get_observation(id: <ID>).\n")
		}

		resultText := b.String()
		if nudge := activity.NudgeIfNeededForProject(sessionID, project); nudge != "" {
			resultText += nudge
		}

		// JW4: use respondWithProject for the success path (REQ-314).
		return respondWithProject(detRes, resultText, map[string]any{"results": structuredResults}), nil
	}
}

func handlePin(s *store.Store, pinned bool) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, present, err := observationIDArg(s, req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !present || id == 0 {
			return mcp.NewToolResultError("id is required"), nil
		}

		if pinned {
			err = s.PinObservation(id)
		} else {
			err = s.UnpinObservation(id)
		}
		if err != nil {
			return mcp.NewToolResultError("Failed to update pin state: " + err.Error()), nil
		}

		obs, err := s.GetObservation(id)
		if err != nil {
			return mcp.NewToolResultError("Updated pin state but failed to reload observation: " + err.Error()), nil
		}
		state := "unpinned"
		if pinned {
			state = "pinned"
		}
		out, _ := jsonMarshal(map[string]any{
			"result":  fmt.Sprintf("Memory #%d %s", id, state),
			"id":      obs.ID,
			"sync_id": obs.SyncID,
			"pinned":  obs.Pinned,
		})
		return mcp.NewToolResultText(string(out)), nil
	}
}

// prepareWriteProject preserves raw detection evidence separately from the normalized
// project used for persistence. Callers validate their content/options first.
func prepareWriteProject(s *store.Store, cfg MCPConfig, activity *SessionActivity, req mcp.CallToolRequest) (projectpkg.DetectionResult, string, string, *mcp.CallToolResult) {
	sessionID, _ := req.GetArguments()["session_id"].(string)
	projectChoice, _ := req.GetArguments()["project"].(string)
	_, explicitProjectProvided := req.GetArguments()["project"]
	projectChoiceReason, _ := req.GetArguments()["project_choice_reason"].(string)
	recoveryToken, _ := req.GetArguments()["recovery_token"].(string)
	recoverySessionID := sessionID
	if strings.TrimSpace(recoverySessionID) == "" {
		recoverySessionID = defaultSessionID("")
	}
	validateRecoveryToken := func(res projectpkg.DetectionResult, choice string) (bool, bool) {
		if strings.TrimSpace(recoveryToken) == "" {
			return false, false
		}
		return true, activity.ValidateAmbiguousProjectRecoveryToken(recoverySessionID, recoveryToken, strings.TrimSpace(choice), res.AvailableProjects, res.Path)
	}

	detRes, err := resolveSaveWriteProjectWithProcessOverride(s, projectChoice, explicitProjectProvided, projectChoiceReason, sessionID, validateRecoveryToken, cfg.DefaultProject)
	if err != nil {
		return detRes, "", "", writeProjectErrorResult(activity, recoverySessionID, detRes, err)
	}
	project, warning := store.NormalizeProject(detRes.Project)
	return detRes, project, warning, nil
}

func handleSave(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return handleSaveWithSessionGuidance(s, cfg, activity, cfg.coreSessionGuidance)
}

func handleSaveWithSessionGuidance(s *store.Store, cfg MCPConfig, activity *SessionActivity, coreSessionGuidance bool) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		timing := beginSaveTiming()
		if timing != nil {
			defer timing.finish()
		}
		title, _ := req.GetArguments()["title"].(string)
		content, _ := req.GetArguments()["content"].(string)
		if strings.TrimSpace(content) == "" {
			if observation, _ := req.GetArguments()["observation"].(string); strings.TrimSpace(observation) != "" {
				content = observation
			}
		}
		if strings.TrimSpace(content) == "" {
			return mcp.NewToolResultError("content is required for mem_save (use content, or observation for backward-compatible clients)"), nil
		}
		// Reject titleless saves before any project resolution or session
		// creation, so a rejected mem_save leaves no session behind (#459). The
		// store applies the same rule as a backstop, and this message keeps the
		// "Failed to save" prefix so callers read one wording either way.
		if err := store.ValidateObservationTitle(title); err != nil {
			return mcp.NewToolResultError("Failed to save: " + err.Error()), nil
		}
		typ, _ := req.GetArguments()["type"].(string)
		sessionID, _ := req.GetArguments()["session_id"].(string)
		scope, _ := req.GetArguments()["scope"].(string)
		topicKey, _ := req.GetArguments()["topic_key"].(string)
		org, _ := req.GetArguments()["org"].(string)
		org = strings.TrimSpace(org)
		projectChoice, _ := req.GetArguments()["project"].(string)
		var capturePrompt *bool
		if value, present := req.GetArguments()["capture_prompt"]; present {
			option, ok := value.(bool)
			if !ok {
				return mcp.NewToolResultError("capture_prompt must be a boolean"), nil
			}
			capturePrompt = &option
		}
		detRes, project, normWarning, projectError := prepareWriteProject(s, cfg, activity, req)
		if projectError != nil {
			return projectError, nil
		}

		if typ == "" {
			typ = "manual"
		}
		if sessionID == "" {
			var err error
			sessionID, err = resolveFallbackSessionID(s, project, captureProjectEvidence(s, detRes, sessionID, projectChoice, cfg.DefaultProject))
			if err != nil {
				if coreSessionGuidance {
					if guidance, ok := coreSessionRecoveryGuidance(err); ok {
						return mcp.NewToolResultError(guidance), nil
					}
				}
				return mcp.NewToolResultError("Failed to save: " + err.Error()), nil
			}
		}
		suggestedTopicKey := suggestTopicKey(typ, title, content)

		// Check for similar existing projects (only when this project has no existing observations)
		var similarWarning string
		if project != "" {
			hasObservations, _ := hasSaveProjectObservations(s, project)
			if !hasObservations {
				existingNames, _ := listSaveProjectNames(s)
				isNew := true
				for _, e := range existingNames {
					if e == project {
						isNew = false
						break
					}
				}
				if isNew && len(existingNames) > 0 {
					matches := projectpkg.FindSimilar(project, existingNames, 3)
					if len(matches) > 0 {
						bestMatch := matches[0].Name
						obsCount, _ := s.CountObservationsForProject(bestMatch)
						similarWarning = fmt.Sprintf("⚠️ Project %q has no memories. Similar project found: %q (%d memories). Consider using that name instead.", project, bestMatch, obsCount)
					}
				}
			}
		}

		provenance := captureProjectEvidence(s, detRes, sessionID, projectChoice, cfg.DefaultProject)
		_ = ensureImplicitSessionWithCWD(s, sessionID, project, provenance)

		// org wins when given explicitly; otherwise inherit from the nearest
		// .engram/config.json org field for cwd, independent of how the project
		// name itself was resolved (#776).
		if strings.TrimSpace(org) == "" {
			if cwd, cwdErr := os.Getwd(); cwdErr == nil {
				// InspectProject: the lookup only wants the org label and must
				// not publish an implicit identity binding (#1596).
				if cfgResult := s.InspectProject(cwd); cfgResult.Org != "" {
					org = cfgResult.Org
				}
			}
		}

		truncation := s.ContentTruncation(content)

		review := store.CandidateOptions{BM25Floor: cfg.BM25Floor}
		if cfg.Limit != nil {
			review.Limit = *cfg.Limit
		}
		opts := agentops.SaveOptions{CapturePrompt: capturePrompt, Capture: capturePromptForSave, Review: &review}
		if activity != nil {
			opts.CurrentPrompt, _ = activity.CurrentPrompt(sessionID, project)
		}
		if timing != nil {
			opts.WriteDuration = &timing.save
			review.Timings = &timing.candidates
		}
		saved, err := agentops.SaveObservation(s, store.AddObservationParams{
			ProjectProvenance: provenance,
			SessionID:         sessionID,
			Type:              typ,
			Title:             title,
			Content:           content,
			Project:           project,
			Scope:             scope,
			TopicKey:          topicKey,
			Org:               org,
		}, opts)
		if timing != nil {
			timing.saved = err == nil
		}
		if err != nil {
			return mcp.NewToolResultError("Failed to save: " + err.Error()), nil
		}
		if saved.PromptError != nil {
			fmt.Fprintf(os.Stderr, "engram: auto prompt capture error (non-fatal): %v\n", saved.PromptError)
		}
		savedObservation := saved.Observation
		if activity != nil {
			activity.RecordSaveForProject(sessionID, project)
		}

		msg := fmt.Sprintf("Memory saved: %q (%s)", title, typ)
		if topicKey == "" && suggestedTopicKey != "" {
			msg += fmt.Sprintf("\nSuggested topic_key: %s", suggestedTopicKey)
		}
		msg += truncationWarning(truncation)
		if savedObservation != nil {
			msg += absolutePathWarning(savedObservation.Content)
		}
		if normWarning != "" {
			msg += "\n" + normWarning
		}
		if similarWarning != "" {
			msg += "\n" + similarWarning
		}

		// Post-transaction conflict candidate detection (REQ-001).
		// Detection failure does not fail the committed save, but must remain visible.
		extra := map[string]any{"truncation": truncation}
		candidates, candErr := saved.Candidates, saved.CandidateError
		if candErr != nil {
			fmt.Fprintf(os.Stderr, "engram: FindCandidates error (non-fatal): %v\n", candErr)
			extra["candidate_detection_status"] = "incomplete"
			msg += "\nCONFLICT DETECTION INCOMPLETE — observation saved; pending relations may be partially persisted. Returned candidates include only confirmed pending judgments."
		}

		// Fetch the saved observation's sync_id for the envelope (REQ-001).
		var savedSyncID string
		if savedObservation != nil {
			savedSyncID = savedObservation.SyncID
			extra["id"] = saved.ID
			extra["sync_id"] = savedSyncID
			extra["state"] = savedObservation.State()
			if savedObservation.ReviewAfter != nil {
				extra["review_after"] = *savedObservation.ReviewAfter
			}
		}
		if len(candidates) > 0 {
			extra["judgment_required"] = true
			extra["judgment_status"] = "pending"
			extra["judgment_id"] = candidates[0].JudgmentID // first candidate's rel sync_id (design convenience)
			candList := make([]map[string]any, 0, len(candidates))
			for _, c := range candidates {
				entry := map[string]any{
					"id":          c.ID,
					"sync_id":     c.SyncID,
					"title":       c.Title,
					"type":        c.Type,
					"score":       c.Score,
					"judgment_id": c.JudgmentID,
				}
				if c.TopicKey != nil {
					entry["topic_key"] = *c.TopicKey
				}
				candList = append(candList, entry)
			}
			extra["candidates"] = candList

			if cfg.judgmentUnavailable {
				msg += fmt.Sprintf("\nCONFLICT REVIEW PENDING — %d candidate(s). Leave pending for review with the agent profile.", len(candidates))
			} else {
				msg += fmt.Sprintf("\nCONFLICT REVIEW PENDING — %d candidate(s); use mem_judge to record verdicts.", len(candidates))
			}
		} else if candErr == nil {
			extra["judgment_required"] = false
		}

		// Update detRes to reflect normalized project for envelope accuracy
		detRes.Project = project
		addImplicitGitProjectAdvisory(s, &detRes)
		return respondWithProject(detRes, msg, extra), nil
	}
}

func coreSessionRecoveryGuidance(err error) (string, bool) {
	switch {
	case errors.Is(err, errAmbiguousRuntimeSessions):
		return "Failed to save: multiple active runtime sessions match this project and directory. The save was refused. Select or reopen the intended conversation and refresh its session binding before saving again.", true
	case errors.Is(err, errUnresolvableHostSessionBinding):
		return "Failed to save: host session binding cannot resolve a live session. The save was refused. Restart or reconnect the host to refresh its binding before saving again.", true
	default:
		return "", false
	}
}

func handleSuggestTopicKey() server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		typ, _ := req.GetArguments()["type"].(string)
		title, _ := req.GetArguments()["title"].(string)
		content, _ := req.GetArguments()["content"].(string)

		if strings.TrimSpace(title) == "" && strings.TrimSpace(content) == "" {
			return mcp.NewToolResultError("provide title or content to suggest a topic_key"), nil
		}

		topicKey := suggestTopicKey(typ, title, content)
		if topicKey == "" {
			return mcp.NewToolResultError("could not suggest topic_key from input"), nil
		}

		return mcp.NewToolResultText(fmt.Sprintf("Suggested topic_key: %s", topicKey)), nil
	}
}

func handleUpdate(s *store.Store, _ MCPConfig) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		expected, _ := req.GetArguments()["expected_project"].(string)
		if _, err := store.ValidateExpectedProject(expected); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		id, present, err := observationIDArg(s, req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !present || id == 0 {
			return mcp.NewToolResultError("id is required"), nil
		}

		update := store.UpdateObservationParams{}
		if v, ok := req.GetArguments()["title"].(string); ok {
			update.Title = &v
		}
		if v, ok := req.GetArguments()["content"].(string); ok {
			update.Content = &v
		}
		if v, ok := req.GetArguments()["find"].(string); ok {
			update.Find = &v
		}
		if v, ok := req.GetArguments()["replace"].(string); ok {
			update.Replace = &v
		}
		if v, ok := req.GetArguments()["type"].(string); ok {
			update.Type = &v
		}
		if v, ok := req.GetArguments()["scope"].(string); ok {
			update.Scope = &v
		}
		if v, ok := req.GetArguments()["topic_key"].(string); ok {
			update.TopicKey = &v
		}

		var truncation *store.TruncationMetadata
		if update.Content != nil {
			metadata := s.ContentTruncation(*update.Content)
			truncation = &metadata
		}

		obs, err := agentops.UpdateObservation(s, id, expected, update)
		if errors.Is(err, agentops.ErrEmptyUpdate) {
			return mcp.NewToolResultError("provide at least one field to update"), nil
		}
		if err != nil {
			return mcp.NewToolResultError("Failed to update memory: " + err.Error()), nil
		}

		msg := fmt.Sprintf("Memory updated: #%d %q (%s, scope=%s)", obs.ID, obs.Title, obs.Type, obs.Scope)
		extra := map[string]any{}
		if truncation != nil {
			msg += truncationWarning(*truncation)
			extra["truncation"] = *truncation
		}

		owner, _ := store.NormalizeProject(*obs.Project)
		return respondWithProject(projectpkg.DetectionResult{Project: owner, Source: projectpkg.SourceExplicitOverride}, msg, extra), nil
	}
}

func handleReview(s *store.Store, cfg MCPConfig, activities ...*SessionActivity) server.ToolHandlerFunc {
	activity := recoveryActivity(activities)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		action, _ := req.GetArguments()["action"].(string)
		switch strings.TrimSpace(action) {
		case "list":
			projectFilter, _ := req.GetArguments()["project"].(string)
			limit := intArg(req, "limit", 10)
			detRes, _ := projectpkg.Resolve(projectpkg.ResolutionOptions{Mode: projectpkg.ResolutionAll})
			if strings.TrimSpace(projectFilter) != "" {
				var err error
				detRes, err = resolveReadProject(s, projectFilter)
				if err != nil {
					var upe *unknownProjectError
					if errors.As(err, &upe) {
						return errorWithMeta("unknown_project",
							fmt.Sprintf("Project %q not found in store", upe.Name),
							upe.AvailableProjects,
						), nil
					}
					return mcp.NewToolResultError(fmt.Sprintf("Project resolution failed: %s", err)), nil
				}
				projectFilter = detRes.Project
			}

			observations, err := s.ObservationsNeedingReview(projectFilter, limit)
			if err != nil {
				return mcp.NewToolResultError("Review list error: " + err.Error()), nil
			}

			structured := make([]map[string]any, 0, len(observations))
			if len(observations) == 0 {
				return respondWithProject(detRes, "No memories need review.", map[string]any{"observations": structured}), nil
			}

			var b strings.Builder
			fmt.Fprintf(&b, "Found %d memories needing review:\n\n", len(observations))
			for i, obs := range observations {
				projectDisplay := ""
				if obs.Project != nil {
					projectDisplay = fmt.Sprintf(" | project: %s", *obs.Project)
				}
				reviewDisplay := ""
				if obs.ReviewAfter != nil {
					reviewDisplay = fmt.Sprintf(" | review_after: %s", *obs.ReviewAfter)
				}
				fmt.Fprintf(&b, "[%d] #%d (%s) — %s\n    state: %s%s%s\n",
					i+1, obs.ID, obs.Type, obs.Title, obs.State(), projectDisplay, reviewDisplay)

				entry := map[string]any{
					"id":      obs.ID,
					"sync_id": obs.SyncID,
					"title":   obs.Title,
					"type":    obs.Type,
					"state":   obs.State(),
				}
				if obs.Project != nil {
					entry["project"] = *obs.Project
				}
				if obs.ReviewAfter != nil {
					entry["review_after"] = *obs.ReviewAfter
				}
				structured = append(structured, entry)
			}
			return respondWithProject(detRes, b.String(), map[string]any{"observations": structured}), nil

		case "mark_reviewed":
			id, err := int64Arg(req, "observation_id", 0)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if id == 0 {
				id, err = int64Arg(req, "id", 0)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
			}
			if id == 0 {
				return mcp.NewToolResultError("observation_id is required for mark_reviewed"), nil
			}
			project, _ := req.GetArguments()["project"].(string)
			detRes, detErr := resolveMCPProjectWithDetector(s, project, cfg.DefaultProject, true, captureProjectDetector(s))
			if detErr != nil {
				result := readProjectErrorResult(activity, detRes, detErr)
				if errors.Is(detErr, projectpkg.ErrAmbiguousProject) {
					addErrorMetadata(result, map[string]any{"hint": "Ask the user to choose a project, then retry mem_review action=mark_reviewed with an explicit project."})
				}
				return result, nil
			}
			if err := s.MarkReviewedForProject(id, detRes.Project); err != nil {
				if detRes.Project != "" && errors.Is(err, store.ErrObservationNotFound) {
					return mcp.NewToolResultError("Failed to mark reviewed: observation not found in resolved project"), nil
				}
				return mcp.NewToolResultError("Failed to mark reviewed: " + err.Error()), nil
			}
			obs, err := s.GetObservation(id)
			if err != nil {
				return mcp.NewToolResultError("Marked reviewed but failed to reload observation: " + err.Error()), nil
			}
			extra := map[string]any{"id": obs.ID, "sync_id": obs.SyncID, "state": obs.State()}
			if obs.ReviewAfter != nil {
				extra["review_after"] = *obs.ReviewAfter
			}
			msg := fmt.Sprintf("Memory marked reviewed: #%d %q (%s)", obs.ID, obs.Title, obs.Type)
			return respondWithProject(detRes, msg, extra), nil

		default:
			return mcp.NewToolResultError("action must be one of: list, mark_reviewed"), nil
		}
	}
}

func handleDelete(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		expected, _ := req.GetArguments()["expected_project"].(string)
		if _, err := store.ValidateExpectedProject(expected); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		hardDelete := boolArg(req, "hard_delete", false)
		id, present, err := observationIDArgIncludingDeleted(s, req.GetArguments(), hardDelete)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !present || id == 0 {
			return mcp.NewToolResultError("id is required"), nil
		}

		if hardDelete {
			// A sync id names the logical observation across instances: a
			// row hard-deleted and later restored under the same sync id
			// carries a fresh numeric id. A sync-addressed hard delete
			// must therefore carry expected_id, the exact numeric
			// instance it was issued against (the expected_project
			// precondition idiom, for the instance instead of the owner);
			// without it, a delayed or retried request could delete a
			// restored instance that did not exist when it was issued.
			if raw, ok := req.GetArguments()["expected_id"]; ok && raw != nil {
				expectedID, err := expectedIDArg(raw)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				if expectedID != id {
					return mcp.NewToolResultError(fmt.Sprintf("conflicting expected_id arguments: expected_id %d does not match the observation instance %d resolved for this sync id; nothing deleted", expectedID, id)), nil
				}
			} else if observationAddressedBySyncID(req.GetArguments()) {
				return mcp.NewToolResultError("hard_delete by sync id requires expected_id: send the exact numeric observation id as the instance precondition"), nil
			}
		}

		if err := s.DeleteObservationForProject(id, expected, hardDelete); err != nil {
			return mcp.NewToolResultError("Failed to delete memory: " + err.Error()), nil
		}

		mode := "soft-deleted"
		if hardDelete {
			mode = "permanently deleted"
		}
		return mcp.NewToolResultText(fmt.Sprintf("Memory #%d %s", id, mode)), nil
	}
}

func handleSavePrompt(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		content, _ := req.GetArguments()["content"].(string)
		workspaceDir, workspaceErr := promptWorkspaceDirectory(req.GetArguments())
		if workspaceErr != nil {
			return mcp.NewToolResultError("Invalid workspace directory: " + workspaceErr.Error()), nil
		}
		sessionID, _ := req.GetArguments()["session_id"].(string)
		projectChoice, _ := req.GetArguments()["project"].(string)
		projectChoiceReason, _ := req.GetArguments()["project_choice_reason"].(string)
		recoveryToken, _ := req.GetArguments()["recovery_token"].(string)
		recoverySessionID := sessionID
		if strings.TrimSpace(recoverySessionID) == "" {
			recoverySessionID = defaultSessionID("")
		}
		validateRecoveryToken := func(res projectpkg.DetectionResult, choice string) (bool, bool) {
			if strings.TrimSpace(recoveryToken) == "" {
				return false, false
			}
			return true, activity.ValidateAmbiguousProjectRecoveryToken(recoverySessionID, recoveryToken, strings.TrimSpace(choice), res.AvailableProjects, res.Path)
		}

		var detRes projectpkg.DetectionResult
		var err error
		if strings.TrimSpace(sessionID) != "" {
			// Ordinary prompts retain session authority. A recovery reason alone
			// cannot admit an explicit override outside genuine detector ambiguity.
			if strings.TrimSpace(projectChoiceReason) == projectpkg.SourceUserSelectedAfterAmbiguousProject {
				detRes, err = resolveWriteProject(s)
				if errors.Is(err, projectpkg.ErrInvalidConfig) {
					return writeProjectErrorResult(activity, recoverySessionID, detRes, err), nil
				}
			}
			if !errors.Is(err, projectpkg.ErrAmbiguousProject) {
				projectChoice, projectChoiceReason = "", ""
			}
			detRes, err = resolveSaveWriteProjectWithProcessOverride(s, projectChoice, strings.TrimSpace(projectChoice) != "", projectChoiceReason, sessionID, validateRecoveryToken, cfg.DefaultProject)
		} else {
			detRes, err = resolvePromptWorkspaceProject(s, workspaceDir, projectChoice, projectChoiceReason, validateRecoveryToken, cfg.DefaultProject)
		}
		if err != nil {
			return writeProjectErrorResult(activity, recoverySessionID, detRes, err), nil
		}
		project, _ := store.NormalizeProject(detRes.Project)

		provenance := captureProjectEvidence(s, detRes, sessionID, projectChoice, cfg.DefaultProject)
		if workspaceDir != "" {
			provenance.Directory = workspaceDir
		}
		if sessionID == "" {
			sessionID, err = resolveFallbackSessionIDAtDirectory(s, project, workspaceDir, provenance)
			if err != nil {
				return mcp.NewToolResultError("Failed to save prompt: " + err.Error()), nil
			}
		}

		// Capture before registration so a newly created implicit session retains evidence.
		if workspaceDir == "" {
			_ = ensureImplicitSessionWithCWD(s, sessionID, project, provenance)
		} else {
			_ = s.CreateSessionWithOwnershipMode(sessionID, project, workspaceDir, store.SessionOwnershipShared, provenance)
		}

		truncation := s.ContentTruncation(content)
		_, err = s.AddPrompt(store.AddPromptParams{
			ProjectProvenance: provenance,
			SessionID:         sessionID,
			Content:           content,
			Project:           project,
		})
		if err != nil {
			return mcp.NewToolResultError("Failed to save prompt: " + err.Error()), nil
		}

		if activity != nil {
			activity.RecordPrompt(sessionID, project, content)
		}

		detRes.Project = project
		msg := fmt.Sprintf("Prompt saved: %q", truncate(content, 80)) + truncationWarning(truncation)
		addImplicitGitProjectAdvisory(s, &detRes)
		return respondWithProject(detRes, msg, map[string]any{"truncation": truncation}), nil
	}
}

// mem_context output budget constants (issue #1039). The MCP tool must
// never render the unbounded legacy context: absent arguments resolve to the
// #1012 Claude Code hook budget, and explicit values are clamped to the same
// ceiling the HTTP /context endpoint enforces.
const (
	// memContextDefaultMaxBytes is the default context budget for mem_context,
	// matching the 16 KiB window the #1012 Claude Code hook budget uses so MCP
	// context output stays aligned with hook context output.
	memContextDefaultMaxBytes = 16 * 1024

	// memContextMaxPinned caps the "### Pinned" section in mem_context output.
	// Pinning is a hand-bounded action, but an unbounded pinned list could
	// still dominate the response before MaxBytes applies.
	memContextMaxPinned = 20

	// memContextMaxBytesCeiling mirrors the HTTP server's contextMaxBytes
	// ceiling for GET /context, keeping both transports' budgets aligned.
	memContextMaxBytesCeiling = agentops.MaxContextBytes
)

// memContextMaxBytes resolves the optional max_bytes tool argument (MCP
// numbers arrive as float64). Absent, mistyped, non-positive, NaN, or any
// fractional value falls back to the default budget — the MCP path must
// never resolve to the unbounded legacy rendering, a byte budget is an
// integer quantity (int(1.5) truncating to 1 would be a silent budget the
// caller never requested), and int(f) of a fraction in (0,1) truncates to
// 0, which ContextOptions treats as the unbounded zero value. The ceiling
// comparison happens in float64 BEFORE the int conversion, because
// converting an out-of-range float to int is spec-undefined in Go.
func memContextMaxBytes(raw any) int {
	v, ok := raw.(float64)
	if !ok || !(v > 0) || v != math.Trunc(v) {
		return memContextDefaultMaxBytes
	}
	if v > float64(memContextMaxBytesCeiling) {
		return memContextMaxBytesCeiling
	}
	return int(v)
}

// memContextTruncationMarker mirrors the store's contextTruncationMarker
// (internal/store/store.go): a visible marker that replaces the cut tail so
// the omission is explicit.
const memContextTruncationMarker = "\n[truncated]\n"

// memContextMaxStatsProjects caps how many project names the "Memory stats"
// suffix lists before degrading to "+N more". The join over every project in
// the store is the unbounded part of the suffix (#1039, CodeRabbit major on
// PR #1074); capping it keeps the suffix structurally small so the reserved
// context budget stays meaningful even on stores with hundreds of projects.
const memContextMaxStatsProjects = 8

// formatContextProjects renders the projects list for the mem_context stats
// suffix: "none", the full join, or the first memContextMaxStatsProjects
// names plus a "+N more" overflow marker.
func formatContextProjects(names []string, total int) string {
	if len(names) == 0 {
		return "none"
	}
	if total <= memContextMaxStatsProjects {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(names[:memContextMaxStatsProjects], ", "), total-memContextMaxStatsProjects)
}

// clampMemContextResult caps the complete mem_context tool result — context
// block, stats line, and nudge — at the resolved byte budget, mirroring the
// store's limitContextBytes semantics: a UTF-8-safe cut with the visible
// [truncated] marker appended when it fits, and a bare UTF-8-safe prefix cut
// for budgets smaller than the marker itself.
func clampMemContextResult(result string, maxBytes int) string {
	if maxBytes <= 0 || len(result) <= maxBytes {
		return result
	}
	if maxBytes < len(memContextTruncationMarker) {
		return truncateMemContextUTF8(result, maxBytes)
	}
	return truncateMemContextUTF8(result, maxBytes-len(memContextTruncationMarker)) + memContextTruncationMarker
}

// truncateMemContextUTF8 mirrors the store's truncateUTF8Prefix: never split
// a UTF-8 sequence when cutting.
func truncateMemContextUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if maxBytes >= len(s) {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

var contextHistoryFormatter = agentops.FormatContext

func handleContext(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		projectOverride, _ := req.GetArguments()["project"].(string)
		scope, _ := req.GetArguments()["scope"].(string)
		compact, _ := req.GetArguments()["compact"].(bool)
		olderHistory, _ := req.GetArguments()["older_history"].(bool)

		// Resolve project: validate override or auto-detect (REQ-310, REQ-311)
		detRes, err := resolveReadProjectWithProcessOverride(s, projectOverride, cfg.DefaultProject)
		if err != nil {
			return readProjectErrorResult(activity, detRes, err), nil
		}
		project := detRes.Project
		project, _ = store.NormalizeProject(project)
		detRes.Project = project // JR2-1: keep envelope in sync with normalized query project

		// REQ-391: personal scope is cross-project by definition. When scope=personal
		// and no explicit project override was provided, clear the project filter so
		// observations from all projects are returned (not just the cwd-detected one).
		contextProject := project
		if scope == "personal" && strings.TrimSpace(projectOverride) == "" {
			contextProject = ""
		}

		sessionID := defaultSessionID(project)
		activity.RecordToolCall(sessionID)

		// #1039: render a bounded context instead of the unbounded legacy
		// FormatContext output — 16 KiB by default, capped at 20 pinned rows,
		// with optional max_bytes/compact tuning from the caller.
		maxBytes := memContextMaxBytes(req.GetArguments()["max_bytes"])

		// #1039 (CodeRabbit major on PR #1074): the budget applies to the
		// COMPLETE result. The stats suffix lists bounded project names with
		// an exact overflow count and the nudge is appended after the context block,
		// so the suffix is rendered FIRST and its bytes are reserved from the
		// context budget; a final clamp backstops the pathological case where
		// the suffix alone meets or exceeds the budget.
		stats, totalProjects, err := loadContextStats(s, contextProject)
		if err != nil {
			return mcp.NewToolResultError("Failed to get context stats: " + err.Error()), nil
		}
		suffix := fmt.Sprintf("\n---\nMemory stats: %d sessions, %d observations across projects: %s",
			stats.TotalSessions, stats.TotalObservations, formatContextProjects(stats.Projects, totalProjects))
		suffix += activity.NudgeIfNeededForProject(sessionID, project)

		contextBudget := maxBytes - len(suffix)
		if contextBudget < 1 {
			contextBudget = 1
		}
		contextResult, err := contextHistoryFormatter(ctx, s, contextProject, scope, store.ContextOptions{
			MaxBytes:     contextBudget,
			Pinned:       memContextMaxPinned,
			Compact:      compact,
			OlderHistory: olderHistory,
		})
		if err != nil {
			return mcp.NewToolResultError("Failed to get context: " + err.Error()), nil
		}

		if contextResult == "" {
			// The fixed no-context message is part of the complete mem_context
			// result, so it flows through the same clamp: an explicit tiny
			// max_bytes must bound it exactly like a rendered context block.
			return respondWithProject(detRes, clampMemContextResult("No previous session memories found.", maxBytes), nil), nil
		}

		result := clampMemContextResult(contextResult+suffix, maxBytes)

		return respondWithProject(detRes, result, nil), nil
	}
}

// handleStats returns a tool handler function for mem_stats.
func handleStats(s *store.Store, cfg MCPConfig, activities ...*SessionActivity) server.ToolHandlerFunc {
	var activity *SessionActivity
	if len(activities) > 0 {
		activity = activities[0]
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		projectOverride, _ := req.GetArguments()["project"].(string)

		detRes := projectpkg.DetectionResult{Source: projectpkg.SourceAllProjects}
		if strings.TrimSpace(projectOverride) != "" || strings.TrimSpace(cfg.DefaultProject) != "" {
			var err error
			detRes, err = resolveReadProjectWithProcessOverride(s, projectOverride, cfg.DefaultProject)
			if err != nil {
				return readProjectErrorResult(activity, detRes, err), nil
			}
		}

		stats, err := loadMCPStats(s)
		if err != nil {
			return mcp.NewToolResultError("Failed to get stats: " + err.Error()), nil
		}

		var projects string
		if len(stats.Projects) > 0 {
			projects = strings.Join(stats.Projects, ", ")
		} else {
			projects = "none yet"
		}

		result := fmt.Sprintf("Memory System Stats:\n- Sessions: %d\n- Observations: %d\n- Prompts: %d\n- Projects: %s",
			stats.TotalSessions, stats.TotalObservations, stats.TotalPrompts, projects)

		return respondWithProject(detRes, result, nil), nil
	}
}

// DoctorToolHandler returns a tool handler function for mem_doctor.
func DoctorToolHandler(s *store.Store) server.ToolHandlerFunc {
	return handleDoctor(s, MCPConfig{})
}

func handleDoctor(s *store.Store, cfg MCPConfig, activities ...*SessionActivity) server.ToolHandlerFunc {
	var activity *SessionActivity
	if len(activities) > 0 {
		activity = activities[0]
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		projectOverride, _ := req.GetArguments()["project"].(string)
		check, _ := req.GetArguments()["check"].(string)
		detRes, err := resolveMCPProjectWithDetector(s, projectOverride, cfg.DefaultProject, true, s.InspectProject)
		if err != nil {
			return readProjectErrorResult(activity, detRes, err), nil
		}
		project := detRes.Project
		project, _ = store.NormalizeProject(project)
		runner := diagnostic.NewRunner()
		scope := diagnostic.Scope{Store: s, Project: project, Now: time.Now()}
		var report diagnostic.Report
		if strings.TrimSpace(check) != "" {
			report, err = runner.RunOne(ctx, scope, check)
		} else {
			report, err = runner.RunAll(ctx, scope)
		}
		if err != nil {
			report = diagnostic.ErrorReport(project, err)
		}
		out, marshalErr := jsonMarshal(report)
		if marshalErr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Doctor JSON error: %s", marshalErr)), nil
		}
		result := mcp.NewToolResultText(string(out))
		if report.Status == diagnostic.StatusError {
			result.IsError = true
		}
		return result, nil
	}
}

func handleTimeline(s *store.Store, cfg MCPConfig, activities ...*SessionActivity) server.ToolHandlerFunc {
	var activity *SessionActivity
	if len(activities) > 0 {
		activity = activities[0]
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		observationID, err := int64Arg(req, "observation_id", 0)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if observationID == 0 {
			return mcp.NewToolResultError("observation_id is required"), nil
		}
		before := intArg(req, "before", 5)
		after := intArg(req, "after", 5)
		projectOverride, _ := req.GetArguments()["project"].(string)

		// Resolve project: validate override or auto-detect (REQ-310, REQ-311, REQ-314)
		detRes, err := resolveReadProjectWithProcessOverride(s, projectOverride, cfg.DefaultProject)
		if err != nil {
			return readProjectErrorResult(activity, detRes, err), nil
		}
		result, err := s.TimelineForProject(observationID, &detRes.Project, before, after)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Timeline error: %s", err)), nil
		}

		var b strings.Builder

		// Session header
		if result.SessionInfo != nil {
			summary := ""
			if result.SessionInfo.Summary != nil {
				summary = fmt.Sprintf(" — %s", truncate(*result.SessionInfo.Summary, 100))
			}
			fmt.Fprintf(&b, "Session: %s (%s)%s\n", result.SessionInfo.Project, result.SessionInfo.StartedAt, summary)
			fmt.Fprintf(&b, "Total observations in session: %d\n\n", result.TotalInRange)
		}

		// Before entries
		if len(result.Before) > 0 {
			b.WriteString("─── Before ───\n")
			for _, e := range result.Before {
				fmt.Fprintf(&b, "  #%d [%s] %s — %s\n", e.ID, e.Type, e.Title, truncate(e.Content, 150))
			}
			b.WriteString("\n")
		}

		// Focus observation (highlighted)
		fmt.Fprintf(&b, ">>> #%d [%s] %s <<<\n", result.Focus.ID, result.Focus.Type, result.Focus.Title)
		fmt.Fprintf(&b, "    %s\n", truncate(result.Focus.Content, 500))
		fmt.Fprintf(&b, "    %s\n\n", timeutil.FormatLocal(result.Focus.CreatedAt))

		// After entries
		if len(result.After) > 0 {
			b.WriteString("─── After ───\n")
			for _, e := range result.After {
				fmt.Fprintf(&b, "  #%d [%s] %s — %s\n", e.ID, e.Type, e.Title, truncate(e.Content, 150))
			}
		}

		return respondWithProject(detRes, b.String(), nil), nil
	}
}

// handleGetObservation returns a tool handler function for mem_get_observation.
func handleGetObservation(s *store.Store, cfg MCPConfig, activities ...*SessionActivity) server.ToolHandlerFunc {
	activity := recoveryActivity(activities)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, present, err := observationIDArg(s, req.GetArguments())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !present || id == 0 {
			return mcp.NewToolResultError("id is required"), nil
		}

		obs, err := s.GetObservation(id)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Observation #%d not found", id)), nil
		}

		// Resolve project context from an optional per-call override, then the
		// process override or cwd (REQ-310, REQ-314). The project does not filter
		// this ID-based lookup.
		projectOverride, _ := req.GetArguments()["project"].(string)
		detRes, detErr := resolveReadProjectWithProcessOverride(s, projectOverride, cfg.DefaultProject)
		// Get-by-ID is anchored on the record identity: when cwd resolution fails
		// only because the directory is ambiguous, fall back to the stored project.
		detRes, detErr = storedProjectFallback(obs, detRes, detErr)

		obsProject := ""
		if obs.Project != nil {
			obsProject = fmt.Sprintf("\nProject: %s", *obs.Project)
		}
		scope := fmt.Sprintf("\nScope: %s", obs.Scope)
		topic := ""
		if obs.TopicKey != nil {
			topic = fmt.Sprintf("\nTopic: %s", *obs.TopicKey)
		}
		toolName := ""
		if obs.ToolName != nil {
			toolName = fmt.Sprintf("\nTool: %s", *obs.ToolName)
		}
		duplicateMeta := fmt.Sprintf("\nDuplicates: %d", obs.DuplicateCount)
		revisionMeta := fmt.Sprintf("\nRevisions: %d", obs.RevisionCount)

		result := fmt.Sprintf("#%d [%s] %s\n%s\nSession: %s%s%s\nCreated: %s",
			obs.ID, obs.Type, obs.Title,
			obs.Content,
			obs.SessionID, obsProject+scope+topic, toolName+duplicateMeta+revisionMeta,
			timeutil.FormatLocal(obs.CreatedAt),
		)

		extra := map[string]any{}
		if boolArg(req, "include_history", false) {
			// Bounded paginated history (#1286): a single page of the most recent
			// versions (or the page continuing before an emitted history_cursor),
			// a truthful total, and a continuation cursor only when an older page
			// still exists.
			cursor, err := historyCursorArg(req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			page, err := agentops.ReadHistory(s, id, cursor)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to read observation history: %v", err)), nil
			}
			versions := page.History
			extra["version_count"] = page.VersionCount
			if len(versions) > 0 {
				var b strings.Builder
				if page.HistoryTruncated {
					b.WriteString("\n\nHistory (")
					b.WriteString(strconv.Itoa(len(versions)))
					b.WriteString(" of ")
					b.WriteString(strconv.Itoa(page.VersionCount))
					b.WriteString(" previous versions — older versions omitted):")
				} else {
					b.WriteString("\n\nHistory (")
					b.WriteString(strconv.Itoa(len(versions)))
					b.WriteString(" previous version")
					if len(versions) != 1 {
						b.WriteString("s")
					}
					b.WriteString("):")
				}
				for _, v := range versions {
					fmt.Fprintf(&b, "\n\n--- Version %d (%s) ---\n%s\n%s",
						v.Version,
						timeutil.FormatLocal(v.CreatedAt),
						v.Title,
						v.Content,
					)
				}
				result += b.String()
			}
			extra["history"] = versions
			if page.HistoryTruncated {
				extra["history_truncated"] = true
				extra["history_from_version"] = page.HistoryFromVersion
				extra["history_cursor"] = page.HistoryCursor
			}
		}

		if detErr != nil {
			return readProjectErrorResult(activity, detRes, detErr), nil
		}
		return respondWithProject(detRes, result, extra), nil
	}
}

// handleSessionSummary returns a tool handler function that saves a comprehensive
// end-of-session summary memory. It supports explicit project override matching
// the precedence of mem_save.
func handleSessionSummary(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		content, contentErr := sessionSummaryContent(req.GetArguments())
		if contentErr != nil {
			return mcp.NewToolResultError(contentErr.Error()), nil
		}
		sessionID, _ := req.GetArguments()["session_id"].(string)
		projectChoice, _ := req.GetArguments()["project"].(string)

		// Reject empty/whitespace-only content before any project resolution (#393).
		if strings.TrimSpace(content) == "" {
			return mcp.NewToolResultError("content is required for mem_session_summary"), nil
		}

		detRes, project, _, projectError := prepareWriteProject(s, cfg, activity, req)
		if projectError != nil {
			return projectError, nil
		}

		if sessionID == "" {
			var err error
			sessionID, err = resolveFallbackSessionID(s, project, captureProjectEvidence(s, detRes, sessionID, projectChoice, cfg.DefaultProject))
			if err != nil {
				return mcp.NewToolResultError("Failed to save session summary: " + err.Error()), nil
			}
		}

		// Preserve evidence atomically when the implicit session is first created.
		_ = ensureImplicitSessionWithCWD(s, sessionID, project, captureProjectEvidence(s, detRes, sessionID, projectChoice, cfg.DefaultProject))

		// org inherits from the nearest .engram/config.json org field for cwd,
		// the same as handleSave (#776) — mem_session_summary has no explicit
		// org argument, so config inheritance is the only source.
		var org string
		if cwd, cwdErr := os.Getwd(); cwdErr == nil {
			// InspectProject: the lookup only wants the org label and must
			// not publish an implicit identity binding (#1596).
			if cfgResult := s.InspectProject(cwd); cfgResult.Org != "" {
				org = cfgResult.Org
			}
		}

		savedID, err := s.AddObservation(store.AddObservationParams{
			ProjectProvenance: captureProjectEvidence(s, detRes, sessionID, projectChoice, cfg.DefaultProject),
			SessionID:         sessionID,
			Type:              "session_summary",
			Title:             fmt.Sprintf("Session summary: %s", project),
			Content:           content,
			Project:           project,
			Org:               org,
		})
		if err != nil {
			return mcp.NewToolResultError("Failed to save session summary: " + err.Error()), nil
		}
		activity.RecordProjectSave(project)

		msg := fmt.Sprintf("Session summary saved for project %q", project)
		if score := activity.ActivityScore(defaultSessionID(project)); score != "" {
			msg += "\n" + score
		}
		detRes.Project = project
		extra := map[string]any{"judgment_required": false}
		if obs, obsErr := s.GetObservation(savedID); obsErr == nil {
			extra["id"] = savedID
			extra["sync_id"] = obs.SyncID
			extra["state"] = obs.State()
			if obs.ReviewAfter != nil {
				extra["review_after"] = *obs.ReviewAfter
			}
		}
		addImplicitGitProjectAdvisory(s, &detRes)
		return respondWithProject(detRes, msg, extra), nil
	}
}

func handleSessionStart(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, _ := req.GetArguments()["id"].(string)
		directory, _ := req.GetArguments()["directory"].(string)
		resolvedDirectory := strings.TrimSpace(directory)
		// project field intentionally not read — auto-detect only (REQ-308)

		detRes, err := resolveSessionStartProject(s, resolvedDirectory, cfg.DefaultProject)
		if err != nil {
			return writeProjectErrorResult(nil, "", detRes, err), nil
		}
		project, _ := store.NormalizeProject(detRes.Project)

		activity.RecordToolCall(defaultSessionID(project))
		resolvedDirectory = runtimeSessionDirectory(resolvedDirectory)

		var newImplicitSession bool
		if detRes.HasImplicitGitProject() {
			_, err := s.GetSession(id)
			newImplicitSession = errors.Is(err, sql.ErrNoRows)
		}
		if _, err := s.RegisterSessionWithProjectProvenance(id, project, resolvedDirectory, store.SessionOwnershipShared, false, false, captureProjectEvidence(s, detRes, id, "", cfg.DefaultProject), nil); err != nil {
			if errors.Is(err, store.ErrSessionAlreadyEnded) {
				result := errorWithMeta(
					"session_already_ended",
					fmt.Sprintf("Session %q has already ended. Choose a new session ID and retry mem_session_start.", id),
					nil,
				)
				addErrorMetadata(result, map[string]any{"session_id": id})
				return result, nil
			}
			return mcp.NewToolResultError("Failed to start session: " + err.Error()), nil
		}

		detRes.Project = project
		if newImplicitSession {
			addImplicitGitProjectAdvisory(s, &detRes)
		}
		return respondWithProject(detRes, fmt.Sprintf("Session %q started for project %q", id, project), nil), nil
	}
}

func resolveSessionStartProject(s *store.Store, explicitDirectory, defaultProject string) (projectpkg.DetectionResult, error) {
	if explicitDirectory == "" {
		return resolveWriteProjectWithProcessOverride(s, defaultProject, false)
	}
	res := captureProjectDetector(s)(explicitDirectory)
	if res.Error != nil {
		return res, res.Error
	}
	return res, nil
}

func handleSessionEnd(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, _ := req.GetArguments()["id"].(string)
		summary, _ := req.GetArguments()["summary"].(string)
		// project field intentionally not read — auto-detect only (REQ-308)

		detRes, err := resolveWriteProjectWithProcessOverride(s, cfg.DefaultProject, false)
		if err != nil {
			if !errors.Is(err, projectpkg.ErrAmbiguousProject) {
				return writeProjectErrorResult(nil, "", detRes, err), nil
			}
			// Retain legacy ambiguity completion, but never recover HOME designation
			// or failed membership/history checks through a guessed basename.
			cwd, _ := os.Getwd()
			detRes = projectpkg.DetectionResult{
				Project: projectpkg.CanonicalizeProjectName(filepath.Base(cwd)),
				Source:  "dir_basename",
				Path:    cwd,
			}
		}
		project, _ := store.NormalizeProject(detRes.Project)

		if err := s.EndSession(id, summary); err != nil {
			return mcp.NewToolResultError("Failed to end session: " + err.Error()), nil
		}

		activity.ClearSession(defaultSessionID(project))

		detRes.Project = project
		return respondWithProject(detRes, fmt.Sprintf("Session %q completed", id), nil), nil
	}
}

func handleCapturePassive(s *store.Store, cfg MCPConfig, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		content, contentErr := capturePassiveContent(req.GetArguments())
		if contentErr != nil {
			return mcp.NewToolResultError(contentErr.Error()), nil
		}
		sessionID, _ := req.GetArguments()["session_id"].(string)
		source, _ := req.GetArguments()["source"].(string)
		// project field intentionally not read — auto-detect only (REQ-308)

		detRes, err := resolveSaveWriteProjectWithProcessOverride(s, "", false, "", sessionID, nil, cfg.DefaultProject)
		if err != nil {
			return writeProjectErrorResult(activity, sessionID, detRes, err), nil
		}
		project, _ := store.NormalizeProject(detRes.Project)

		activity.RecordToolCall(defaultSessionID(project))

		if content == "" {
			return mcp.NewToolResultError("content is required — include text with a '## Key Learnings:' section"), nil
		}

		if sessionID == "" {
			sessionID, err = resolveFallbackSessionID(s, project, captureProjectEvidence(s, detRes, sessionID, "", cfg.DefaultProject))
			if err != nil {
				return mcp.NewToolResultError("Passive capture failed: " + err.Error()), nil
			}
			_ = ensureImplicitSessionWithCWD(s, sessionID, project, captureProjectEvidence(s, detRes, sessionID, "", cfg.DefaultProject))
		}

		if source == "" {
			source = "mcp-passive"
		}

		result, err := s.PassiveCapture(store.PassiveCaptureParams{
			ProjectProvenance: captureProjectEvidence(s, detRes, sessionID, "", cfg.DefaultProject),
			SessionID:         sessionID,
			Content:           content,
			Project:           project,
			Source:            source,
		})
		if err != nil {
			return mcp.NewToolResultError("Passive capture failed: " + err.Error()), nil
		}

		detRes.Project = project
		if result.Saved > 0 {
			addImplicitGitProjectAdvisory(s, &detRes)
		}
		return respondWithProject(detRes, fmt.Sprintf(
			"Passive capture complete: extracted=%d saved=%d duplicates=%d",
			result.Extracted, result.Saved, result.Duplicates,
		), nil), nil
	}
}

// handleJudge implements mem_judge. It validates params, calls JudgeRelation,
// and returns the updated relation row as JSON.
//
// Tool description contract (Design §6.1):
// "Record a verdict on a pending memory conflict surfaced by mem_save.
// When mem_save returns judgment_required=true, call mem_judge once per
// candidate (judgment_id is in candidates[]). Use to mark SUPERSEDES,
// CONFLICTS_WITH, NOT_CONFLICT, RELATED, COMPATIBLE, or SCOPED.
// Ask the user when ambiguous."
// handleJudgeMany runs inside one queued task; each JudgeRelation retains its own transaction.
func handleJudgeMany(s *store.Store, activity *SessionActivity) server.ToolHandlerFunc {
	judge := handleJudge(s, activity)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		batchArgs, batchErr := judgmentBatchArgs(req.GetArguments())
		if batchErr != nil {
			return mcp.NewToolResultError(batchErr.Error()), nil
		}
		items, session, batchErr := agentops.JudgmentBatch(batchArgs)
		if batchErr != nil {
			return mcp.NewToolResultError(batchErr.Error()), nil
		}
		outcomes := make([]map[string]any, 0, len(items))
		for index, raw := range items {
			out := map[string]any{"index": index, "judgment_id": nil, "status": "error"}
			args, valid := raw.(map[string]any)
			message := agentops.JudgmentItemError(raw)
			if valid && message == "" {
				normalized, normErr := normalizeJudgeArgs(args)
				if normErr != nil {
					message = normErr.Error()
				} else {
					args = normalized
					message = agentops.JudgmentItemError(args)
				}
			}
			if valid {
				if id, ok := args["judgment_id"].(string); ok {
					out["judgment_id"] = id
				}
			}
			if message == "" {
				itemArgs := make(map[string]any, len(args)+1)
				for key, value := range args {
					itemArgs[key] = value
				}
				itemArgs["session_id"] = session
				itemReq := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: itemArgs}}
				result, err := judge(ctx, itemReq)
				if err != nil {
					message = err.Error()
				} else if result == nil || len(result.Content) != 1 {
					message = "unexpected judgment response"
				} else if text, ok := result.Content[0].(mcp.TextContent); !ok {
					message = "unexpected judgment response content"
				} else if result.IsError {
					message = text.Text
				} else {
					var envelope map[string]any
					if err := json.Unmarshal([]byte(text.Text), &envelope); err != nil {
						message = err.Error()
					} else {
						// Preserve all existing response fields, including future warnings.
						for key, value := range envelope {
							out[key] = value
						}
						if relation, ok := envelope["relation"].(map[string]any); ok {
							out["judgment_status"] = relation["judgment_status"]
						}
						out["status"] = "success"
					}
				}
			}
			if message != "" {
				out["error"] = message
			}
			outcomes = append(outcomes, out)
		}
		encoded, _ := jsonMarshal(map[string]any{"outcomes": outcomes})
		return mcp.NewToolResultText(string(encoded)), nil
	}
}

func handleJudge(s *store.Store, activity *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		normalized, normErr := normalizeJudgeArgs(req.GetArguments())
		if normErr != nil {
			return mcp.NewToolResultError(normErr.Error()), nil
		}
		params, err := agentops.JudgeParams(normalized)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		result, err := s.JudgeRelation(params)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		envelope := map[string]any{
			"relation": result,
		}
		out, _ := jsonMarshal(envelope)
		return mcp.NewToolResultText(string(out)), nil
	}
}

// handleCompare implements mem_compare. The agent has already judged two
// observations externally; this handler persists the verdict via JudgeBySemantic.
//
// Tool description contract (REQ-011, Design §9):
// "Persist a semantic verdict you have already judged externally into Engram.
// Accepts int IDs for both observations, resolves them to sync_ids, then
// calls JudgeBySemantic. Returns the persisted relation's sync_id."
func handleCompare(s *store.Store, _ *SessionActivity) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// --- required numeric IDs ---
		if _, ok := req.GetArguments()["memory_id_a"]; !ok {
			return mcp.NewToolResultError("memory_id_a is required (integer observation id)"), nil
		}
		if _, ok := req.GetArguments()["memory_id_b"]; !ok {
			return mcp.NewToolResultError("memory_id_b is required (integer observation id)"), nil
		}
		idA, errA := int64Arg(req, "memory_id_a", 0)
		if errA != nil {
			return mcp.NewToolResultError(errA.Error()), nil
		}
		if idA == 0 {
			return mcp.NewToolResultError("memory_id_a is required (integer observation id)"), nil
		}
		idB, errB := int64Arg(req, "memory_id_b", 0)
		if errB != nil {
			return mcp.NewToolResultError(errB.Error()), nil
		}
		if idB == 0 {
			return mcp.NewToolResultError("memory_id_b is required (integer observation id)"), nil
		}

		// --- required string fields ---
		relation, _ := req.GetArguments()["relation"].(string)
		if relation == "" {
			return mcp.NewToolResultError("relation is required"), nil
		}
		reasoning, _ := req.GetArguments()["reasoning"].(string)
		if reasoning == "" {
			return mcp.NewToolResultError("reasoning is required"), nil
		}

		// --- required confidence ---
		rawConf, okConf := req.GetArguments()["confidence"].(float64)
		if !okConf {
			return mcp.NewToolResultError("confidence is required (float 0.0..1.0)"), nil
		}
		if rawConf < 0 || rawConf > 1 {
			return mcp.NewToolResultError("confidence must be between 0.0 and 1.0"), nil
		}

		// --- optional model ---
		model, _ := req.GetArguments()["model"].(string)

		// Resolve integer IDs to sync_ids.
		obsA, err := s.GetObservation(idA)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("observation id=%d not found: %s", idA, err)), nil
		}
		obsB, err := s.GetObservation(idB)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("observation id=%d not found: %s", idB, err)), nil
		}

		syncID, err := s.JudgeBySemantic(store.JudgeBySemanticParams{
			SourceID:   obsA.SyncID,
			TargetID:   obsB.SyncID,
			Relation:   relation,
			Confidence: rawConf,
			Reasoning:  reasoning,
			Model:      model,
		})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		envelope := map[string]any{
			"sync_id": syncID,
		}
		out, _ := jsonMarshal(envelope)
		return mcp.NewToolResultText(string(out)), nil
	}
}

func handleMergeProjects(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fromStr, _ := req.GetArguments()["from"].(string)
		to, _ := req.GetArguments()["to"].(string)

		if fromStr == "" || to == "" {
			return mcp.NewToolResultError("both 'from' and 'to' are required"), nil
		}

		var sources []string
		for _, src := range strings.Split(fromStr, ",") {
			src = strings.TrimSpace(src)
			if src != "" {
				sources = append(sources, src)
			}
		}

		if len(sources) == 0 {
			return mcp.NewToolResultError("at least one source project name is required in 'from'"), nil
		}

		result, err := s.MergeExplicitProjectVariants(sources, to)
		if err != nil {
			return mcp.NewToolResultError("Merge failed: " + err.Error()), nil
		}

		msg := fmt.Sprintf("Merged %d source(s) into %q:\n", len(result.SourcesMerged), result.Canonical)
		if len(result.SourcesMerged) == 0 {
			msg = fmt.Sprintf("No records moved into %q.\n", result.Canonical)
		}
		msg += fmt.Sprintf("  Observations moved: %d\n", result.ObservationsUpdated)
		msg += fmt.Sprintf("  Sessions moved:     %d\n", result.SessionsUpdated)
		msg += fmt.Sprintf("  Prompts moved:      %d\n", result.PromptsUpdated)

		return mcp.NewToolResultText(msg), nil
	}
}

// ─── Project Resolution Helpers ──────────────────────────────────────────────

// unknownProjectError is returned when a read tool receives a project override
// that does not exist in the store.
type unknownProjectError struct {
	Name              string
	AvailableProjects []string
}

func (e *unknownProjectError) Error() string {
	return "unknown project: " + e.Name
}

type invalidProjectChoiceError struct {
	Name              string
	AvailableProjects []string
}

func (e *invalidProjectChoiceError) Error() string {
	return "invalid project choice: " + e.Name
}

type missingRecoveryTokenError struct {
	Name              string
	AvailableProjects []string
}

func (e *missingRecoveryTokenError) Error() string {
	return "missing ambiguous project recovery token for project choice: " + e.Name
}

type invalidRecoveryTokenError struct {
	Name              string
	AvailableProjects []string
}

func (e *invalidRecoveryTokenError) Error() string {
	return "invalid ambiguous project recovery token for project choice: " + e.Name
}

type invalidExplicitProjectError struct {
	Name   string
	Reason string
}

func (e *invalidExplicitProjectError) Error() string {
	if e.Reason == "" {
		return "invalid project: " + e.Name
	}
	return "invalid project: " + e.Name + " (" + e.Reason + ")"
}

type normalizedProjectCollisionError struct {
	Name              string
	Normalized        string
	CollidingProjects []string
}

func (e *normalizedProjectCollisionError) Error() string {
	return fmt.Sprintf("project %q collides after normalization to %q", e.Name, e.Normalized)
}

type unknownSessionError struct {
	SessionID string
}

func (e *unknownSessionError) Error() string {
	return "unknown session: " + e.SessionID
}

type sessionProjectMismatchError struct {
	SessionID       string
	SessionProject  string
	ExplicitProject string
}

func (e *sessionProjectMismatchError) Error() string {
	return fmt.Sprintf("session %q belongs to project %q, not %q", e.SessionID, e.SessionProject, e.ExplicitProject)
}

func sessionProjectResolutionError(sessionID, sessionProject, sessionMode, requestedProject string) error {
	if sessionProject == "" || sessionProject == requestedProject || sessionMode == store.SessionOwnershipShared {
		return nil
	}
	if sessionMode == store.SessionOwnershipProjectOwned {
		return &sessionProjectMismatchError{
			SessionID:       sessionID,
			SessionProject:  sessionProject,
			ExplicitProject: requestedProject,
		}
	}
	return fmt.Errorf("%w: session %q has unclassified ownership for %q and cannot accept %q", store.ErrProjectOwnershipAmbiguous, sessionID, sessionProject, requestedProject)
}

// captureProjectDetector is strict only at capture and adapter-context boundaries.
// Ordinary read resolution and existing explicit/session authority remain unchanged.
func captureProjectDetector(s *store.Store) func(string) projectpkg.DetectionResult {
	return func(directory string) projectpkg.DetectionResult {
		return projectpkg.DetectProjectFullWithOptions(directory, projectpkg.DetectionOptions{
			HistoryLookup: s.ProjectHistory, RequireExplicitHomeProject: true,
		})
	}
}

// resolveWriteProject detects the current project from the process working
// directory, requiring explicit designation for untracked HOME repository children.
func resolveWriteProject(s *store.Store) (projectpkg.DetectionResult, error) {
	return resolveWriteProjectAtDirectory(s, "")
}

func resolveWriteProjectAtDirectory(s *store.Store, directory string) (projectpkg.DetectionResult, error) {
	if directory == "" {
		var err error
		directory, err = os.Getwd()
		if err != nil {
			directory = "."
		}
	}
	res := captureProjectDetector(s)(directory)
	if res.Error != nil {
		return res, res.Error
	}
	return res, nil
}

// processProjectResult applies the single process-level override rule
// (projectpkg.ProcessOverride): the trusted MCPConfig.DefaultProject first, then
// ENGRAM_PROJECT, and only then cwd detection by the caller.
func processProjectResult(defaultProject string) (projectpkg.DetectionResult, bool, error) {
	_, ok := projectpkg.ProcessOverride(defaultProject)
	if !ok {
		return projectpkg.DetectionResult{}, false, nil
	}
	result, err := projectpkg.Resolve(projectpkg.ResolutionOptions{
		Mode:            projectpkg.ResolutionCurrent,
		ProcessOverride: defaultProject,
	})
	return result, true, err
}

func resolveWriteProjectWithProcessOverride(s *store.Store, defaultProject string, requireKnownProcess bool) (projectpkg.DetectionResult, error) {
	return resolveMCPProjectWithDetector(s, "", defaultProject, requireKnownProcess, captureProjectDetector(s))
}

// storedProjectFallback anchors resolution on the observation's own project
// when cwd resolution fails only because the current directory is ambiguous
// (ErrAmbiguousProject). Only the read-only mem_get_observation uses this
// fallback; mutations must preserve independent caller context and ownership
// assertions. Non-ambiguous errors and
// observations without a stored project keep the caller's original error path.
func storedProjectFallback(obs *store.Observation, detRes projectpkg.DetectionResult, detErr error) (projectpkg.DetectionResult, error) {
	if !errors.Is(detErr, projectpkg.ErrAmbiguousProject) || obs == nil || obs.Project == nil {
		return detRes, detErr
	}
	if strings.TrimSpace(*obs.Project) == "" {
		return detRes, detErr
	}
	detRes.Project = *obs.Project
	detRes.Source = projectpkg.SourceStoredProject
	detRes.Path = ""
	detRes.Error = nil
	return detRes, nil
}

type ambiguousRecoveryTokenValidator func(projectpkg.DetectionResult, string) (provided bool, valid bool)

func resolveWriteProjectWithChoiceAndProcessOverride(s *store.Store, projectChoice, reason string, validateToken ambiguousRecoveryTokenValidator, defaultProject string) (projectpkg.DetectionResult, error) {
	if strings.TrimSpace(projectChoice) == "" {
		return resolveWriteProjectWithProcessOverride(s, defaultProject, false)
	}
	return resolveWriteProjectWithChoice(s, projectChoice, reason, validateToken)
}

// resolveWriteProjectWithChoice preserves normal write resolution authority and
// only uses an explicit project choice as a recovery path from ErrAmbiguousProject.
func resolveWriteProjectWithChoice(s *store.Store, projectChoice, reason string, validateToken ambiguousRecoveryTokenValidator) (projectpkg.DetectionResult, error) {
	return resolveWriteProjectWithChoiceAtDirectory(s, projectChoice, reason, validateToken, "")
}

func resolveWriteProjectWithChoiceAtDirectory(s *store.Store, projectChoice, reason string, validateToken ambiguousRecoveryTokenValidator, directory string) (projectpkg.DetectionResult, error) {
	res, err := resolveWriteProjectAtDirectory(s, directory)
	if err == nil {
		// Non-ambiguous config/git/autodetect remains authoritative. Ignore any
		// supplied project choice so agents cannot drift writes to arbitrary buckets.
		return res, nil
	}
	if !errors.Is(err, projectpkg.ErrAmbiguousProject) {
		return res, err
	}

	if strings.TrimSpace(reason) != projectpkg.SourceUserSelectedAfterAmbiguousProject {
		return res, err
	}

	choice := strings.TrimSpace(projectChoice)
	if choice == "" || !containsProjectChoice(res.AvailableProjects, choice) {
		return res, &invalidProjectChoiceError{
			Name:              choice,
			AvailableProjects: res.AvailableProjects,
		}
	}
	if err := ambiguousProjectChoiceCollision(res, choice); err != nil {
		return res, err
	}
	provided, valid := false, false
	if validateToken != nil {
		provided, valid = validateToken(res, choice)
	}
	if !provided {
		return res, &missingRecoveryTokenError{
			Name:              choice,
			AvailableProjects: res.AvailableProjects,
		}
	}
	if !valid {
		return res, &invalidRecoveryTokenError{
			Name:              choice,
			AvailableProjects: res.AvailableProjects,
		}
	}

	res.Project = choice
	res.Source = projectpkg.SourceUserSelectedAfterAmbiguousProject
	res.Path = resolveAmbiguousChoicePath(res.Path, choice)
	res.Warning = "project selected by user after ambiguous_project recovery"
	return res, nil
}

// resolveSaveWriteProjectWithProcessOverride resolves the write project target
// by applying the process-level project override before falling back to full precedence resolution.
func resolveSaveWriteProjectWithProcessOverride(s *store.Store, projectChoice string, explicitProjectProvided bool, reason, sessionID string, validateToken ambiguousRecoveryTokenValidator, defaultProject string) (projectpkg.DetectionResult, error) {
	if !explicitProjectProvided && strings.TrimSpace(projectChoice) == "" && strings.TrimSpace(sessionID) == "" && strings.TrimSpace(reason) == "" {
		if _, ok, err := processProjectResult(defaultProject); ok {
			if err != nil {
				return projectpkg.DetectionResult{}, err
			}
			return resolveWriteProjectWithProcessOverride(s, defaultProject, false)
		}
	}
	return resolveSaveWriteProject(s, projectChoice, explicitProjectProvided, reason, sessionID, validateToken)
}

// resolveSaveWriteProject resolves the write project target using the full MCP precedence:
// explicit request parameter, existing session association, or nearest configuration/directory detection.
func resolveSaveWriteProject(s *store.Store, projectChoice string, explicitProjectProvided bool, reason, sessionID string, validateToken ambiguousRecoveryTokenValidator) (projectpkg.DetectionResult, error) {
	return resolveSaveWriteProjectForSession(s, projectChoice, explicitProjectProvided, reason, strings.TrimSpace(sessionID), validateToken, true)
}

// resolveSaveWriteProjectForSession receives the identity selected by its caller.
// Legacy saves trim IDs and permit explicit ambiguity recovery; finalization
// preserves the exact stored ID and must never create a missing session.
func resolveSaveWriteProjectForSession(s *store.Store, projectChoice string, explicitProjectProvided bool, reason, sessionID string, validateToken ambiguousRecoveryTokenValidator, allowUnknownSessionRecovery bool) (projectpkg.DetectionResult, error) {
	trimmedSessionID := sessionID
	trimmedProjectChoice := strings.TrimSpace(projectChoice)
	trimmedReason := strings.TrimSpace(reason)
	var sessionProject string
	var sessionMode string
	var sessionPath string
	if trimmedSessionID != "" {
		sess, err := s.GetSession(trimmedSessionID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return projectpkg.DetectionResult{}, err
			}
			if !allowUnknownSessionRecovery {
				return projectpkg.DetectionResult{}, &unknownSessionError{SessionID: sessionID}
			}
			// Only genuine detector ambiguity admits an unregistered runtime ID.
			// A bare explicit project (even an existing bucket) cannot bootstrap it.
			res, detErr := resolveWriteProject(s)
			if !errors.Is(detErr, projectpkg.ErrAmbiguousProject) {
				return projectpkg.DetectionResult{}, &unknownSessionError{SessionID: trimmedSessionID}
			}
			if trimmedReason != projectpkg.SourceUserSelectedAfterAmbiguousProject || trimmedProjectChoice == "" {
				return res, detErr
			}
			res, detErr = resolveWriteProjectWithChoice(s, projectChoice, reason, validateToken)
			if detErr != nil {
				return res, detErr
			}
			project, normalizeErr := normalizeExplicitWriteProject(res.Project)
			if normalizeErr != nil {
				return res, normalizeErr
			}
			if _, err := s.RegisterSessionWithProjectProvenance(trimmedSessionID, project, res.Path, store.SessionOwnershipProjectOwned, false, false, captureProjectEvidence(s, res, trimmedSessionID, projectChoice, ""), nil); err != nil {
				return res, err
			}
			return res, nil
		}
		sessionProject, err = normalizeExplicitWriteProject(sess.Project)
		if err != nil {
			return projectpkg.DetectionResult{}, err
		}
		sessionMode = strings.TrimSpace(sess.OwnershipMode)
		sessionPath = strings.TrimSpace(sess.Directory)
	}

	if explicitProjectProvided && trimmedProjectChoice == "" {
		return projectpkg.DetectionResult{}, &invalidExplicitProjectError{Name: projectChoice, Reason: "project is required"}
	}

	if trimmedProjectChoice != "" {
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			return projectpkg.DetectionResult{}, cwdErr
		}
		cwdRes := projectpkg.DetectProjectFullWithOptions(cwd, projectpkg.DetectionOptions{InspectOnly: true})
		cwdErr = cwdRes.Error
		if cwdErr != nil {
			if errors.Is(cwdErr, projectpkg.ErrInvalidConfig) {
				return cwdRes, cwdErr
			}
			if errors.Is(cwdErr, projectpkg.ErrAmbiguousProject) {
				if err := ambiguousProjectChoiceCollision(cwdRes, trimmedProjectChoice); err != nil {
					return cwdRes, err
				}
			} else {
				return cwdRes, cwdErr
			}
		}

		project, err := normalizeExplicitWriteProject(projectChoice)
		if err != nil {
			return projectpkg.DetectionResult{}, err
		}
		if collisionErr := explicitWriteProjectCollision(trimmedProjectChoice, project, sessionProject, cwdRes); collisionErr != nil {
			return cwdRes, collisionErr
		}
		if err := sessionProjectResolutionError(trimmedSessionID, sessionProject, sessionMode, project); err != nil {
			return projectpkg.DetectionResult{}, err
		}

		if errors.Is(cwdErr, projectpkg.ErrAmbiguousProject) && trimmedReason == projectpkg.SourceUserSelectedAfterAmbiguousProject {
			return resolveWriteProjectWithChoice(s, projectChoice, reason, validateToken)
		}
		exists, err := s.ProjectExists(project)
		if err != nil {
			return projectpkg.DetectionResult{}, err
		}
		if exists {
			if explicitProjectHasSeparatorCollapse(trimmedProjectChoice, project) {
				return cwdRes, &normalizedProjectCollisionError{
					Name:              trimmedProjectChoice,
					Normalized:        project,
					CollidingProjects: []string{trimmedProjectChoice, project},
				}
			}
			return projectpkg.DetectionResult{
				Project: project,
				Source:  projectpkg.SourceExplicitOverride,
				Path:    "",
			}, nil
		}

		if sessionProject != "" {
			return projectpkg.DetectionResult{
				Project: project,
				Source:  projectpkg.SourceExplicitOverride,
				Path:    sessionPath,
			}, nil
		}

		if cwdErr != nil {
			if errors.Is(cwdErr, projectpkg.ErrInvalidConfig) {
				return cwdRes, cwdErr
			}
			if errors.Is(cwdErr, projectpkg.ErrAmbiguousProject) {
				if trimmedReason == projectpkg.SourceUserSelectedAfterAmbiguousProject {
					return resolveWriteProjectWithChoice(s, projectChoice, reason, validateToken)
				}
				return cwdRes, cwdErr
			}
			return cwdRes, cwdErr
		}

		if cwdRes.Source == projectpkg.SourceConfig {
			resolvedProject, err := normalizeExplicitWriteProject(cwdRes.Project)
			if err != nil {
				return projectpkg.DetectionResult{}, err
			}
			if resolvedProject == project {
				return projectpkg.DetectionResult{
					Project: project,
					Source:  projectpkg.SourceExplicitOverride,
					Path:    cwdRes.Path,
				}, nil
			}
		}

		if !explicitProjectHasSeparatorCollapse(trimmedProjectChoice, project) {
			if detected, ok := explicitDetectedProject(s, project, cwd, captureProjectDetector(s)); ok {
				return detected, nil
			}
		}

		return projectpkg.DetectionResult{AvailableProjects: knownWriteProjects(s, cwdRes)}, &unknownProjectError{
			Name:              project,
			AvailableProjects: knownWriteProjects(s, cwdRes),
		}
	}

	if trimmedReason == projectpkg.SourceUserSelectedAfterAmbiguousProject && trimmedProjectChoice != "" {
		res, err := resolveWriteProjectWithChoice(s, projectChoice, reason, validateToken)
		if err != nil {
			return res, err
		}
		if sessionProject != "" {
			resolvedProject, err := normalizeExplicitWriteProject(res.Project)
			if err != nil {
				return projectpkg.DetectionResult{}, err
			}
			if err := sessionProjectResolutionError(trimmedSessionID, sessionProject, sessionMode, resolvedProject); err != nil {
				return projectpkg.DetectionResult{}, err
			}
		}
		return res, nil
	}

	if sessionProject != "" {
		return projectpkg.DetectionResult{
			Project: sessionProject,
			Source:  projectpkg.SourceSessionProject,
			Path:    sessionPath,
		}, nil
	}

	return resolveWriteProject(s)
}

func explicitWriteProjectCollision(trimmedRawProject, normalizedProject, sessionProject string, cwdRes projectpkg.DetectionResult) *normalizedProjectCollisionError {
	trimmedRawProject = strings.TrimSpace(trimmedRawProject)
	if trimmedRawProject == "" || normalizedProject == "" || !explicitProjectHasSeparatorCollapse(trimmedRawProject, normalizedProject) {
		return nil
	}

	if sessionProject != "" && sessionProject == normalizedProject {
		return &normalizedProjectCollisionError{
			Name:              trimmedRawProject,
			Normalized:        normalizedProject,
			CollidingProjects: []string{trimmedRawProject, normalizedProject},
		}
	}

	if cwdRes.Source == projectpkg.SourceConfig {
		canonical := strings.TrimSpace(cwdRes.Project)
		if canonical == trimmedRawProject {
			return nil
		}
		canonicalNormalized, _ := store.NormalizeProject(canonical)
		if canonicalNormalized == normalizedProject {
			return &normalizedProjectCollisionError{
				Name:              trimmedRawProject,
				Normalized:        normalizedProject,
				CollidingProjects: uniqueTrimmedProjects(trimmedRawProject, canonical, normalizedProject),
			}
		}
	}

	return nil
}

func explicitProjectHasSeparatorCollapse(trimmedRawProject, normalizedProject string) bool {
	lowerTrimmed := strings.TrimSpace(strings.ToLower(trimmedRawProject))
	return lowerTrimmed != "" && lowerTrimmed != normalizedProject
}

func uniqueTrimmedProjects(names ...string) []string {
	seen := make(map[string]struct{}, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		result = append(result, trimmed)
	}
	return result
}

func knownWriteProjects(s *store.Store, context projectpkg.DetectionResult) []string {
	seen := make(map[string]struct{})
	projects := make([]string, 0)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		projects = append(projects, name)
	}

	stats, err := s.Stats()
	if err == nil {
		for _, project := range stats.Projects {
			add(project)
		}
	}
	add(context.Project)
	for _, project := range context.AvailableProjects {
		add(project)
	}

	return projects
}

func normalizeExplicitWriteProject(projectName string) (string, error) {
	trimmed := strings.TrimSpace(projectName)
	if trimmed == "" {
		return "", &invalidExplicitProjectError{Name: projectName, Reason: "project is required"}
	}
	if strings.ContainsAny(trimmed, `/\\`) {
		return "", &invalidExplicitProjectError{Name: projectName, Reason: "project must be a name, not a path"}
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", &invalidExplicitProjectError{Name: projectName, Reason: "project contains control characters"}
		}
	}
	project, _ := store.NormalizeProject(trimmed)
	if project == "" {
		return "", &invalidExplicitProjectError{Name: projectName, Reason: "project is required"}
	}
	return project, nil
}

func containsProjectChoice(available []string, choice string) bool {
	choice = strings.TrimSpace(choice)
	for _, candidate := range available {
		if strings.TrimSpace(candidate) == choice {
			return true
		}
	}
	return false
}

func ambiguousProjectChoiceCollision(res projectpkg.DetectionResult, choice string) error {
	normalized, colliding := normalizedProjectCollisions(res.AvailableProjects, choice)
	if normalized == "" {
		return nil
	}
	if len(colliding) < 2 {
		var err error
		colliding, err = projectpkg.AmbiguousGitChildProjectCollisions(res.Path, normalized)
		if err != nil {
			return fmt.Errorf("%w: could not verify colliding Git checkout names", projectpkg.ErrAmbiguousProject)
		}
	}
	if len(colliding) > 1 {
		return &normalizedProjectCollisionError{
			Name:              choice,
			Normalized:        normalized,
			CollidingProjects: colliding,
		}
	}
	return nil
}

func normalizedProjectCollisions(candidates []string, choice string) (string, []string) {
	normalized, _ := store.NormalizeProject(strings.TrimSpace(choice))
	if normalized == "" {
		return "", nil
	}

	// The detector reports one choice per repository. Identical display
	// choices can name different checkouts and still collide in storage.
	colliding := make([]string, 0, 2)
	for _, candidate := range candidates {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		candidateNormalized, _ := store.NormalizeProject(trimmed)
		if candidateNormalized != normalized {
			continue
		}
		colliding = append(colliding, trimmed)
	}
	if len(colliding) < 2 {
		return normalized, nil
	}
	return normalized, colliding
}

func resolveAmbiguousChoicePath(ambiguousParent, choice string) string {
	parent := strings.TrimSpace(ambiguousParent)
	if parent == "" || strings.TrimSpace(choice) == "" {
		return ""
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		return ""
	}
	matchedPath := ""
	for _, entry := range entries {
		if !projectpkg.IsProjectChildDirectory(entry) {
			continue
		}
		// Match the same name shape used by project.DetectProjectFull for
		// available_projects: trim + lowercase only. Do not use store.NormalizeProject
		// here because it collapses repeated '-'/'_' and can create collisions.
		if strings.TrimSpace(strings.ToLower(entry.Name())) != choice {
			continue
		}
		childPath := filepath.Join(parent, entry.Name())
		if _, err := os.Stat(filepath.Join(childPath, ".git")); err != nil {
			continue
		}
		absChild, err := filepath.EvalSymlinks(childPath)
		if err != nil {
			return ""
		}
		absChild, err = filepath.Abs(absChild)
		if err != nil || matchedPath != "" {
			return ""
		}
		matchedPath = absChild
	}
	return matchedPath
}

// resolveReadProject validates an optional project override against the store.
// If override is empty, falls back to auto-detection from cwd.
// JW2: normalizes the override (lowercase+trim) before ProjectExists lookup so
// that e.g. "MyApp" and "  myapp  " both resolve to the stored "myapp".
func resolveReadProjectWithProcessOverride(s *store.Store, override, defaultProject string) (projectpkg.DetectionResult, error) {
	return resolveMCPProject(s, override, defaultProject)
}

func resolveReadProject(s *store.Store, override string) (projectpkg.DetectionResult, error) {
	return resolveMCPProject(s, override, "")
}

// resolveMCPProject is the MCP adapter around the shared mode-aware resolver.
// Cwd detection remains allowed to identify an empty/new repository. A process
// override must name an existing bucket; an explicit request must name an
// existing bucket or the project detected for cwd.
func resolveMCPProject(s *store.Store, explicit, defaultProject string) (projectpkg.DetectionResult, error) {
	return resolveMCPProjectWithPolicy(s, explicit, defaultProject, true)
}

func resolveMCPProjectWithPolicy(s *store.Store, explicit, defaultProject string, requireKnownProcess bool) (projectpkg.DetectionResult, error) {
	return resolveMCPProjectWithDetector(s, explicit, defaultProject, requireKnownProcess, s.DetectProject)
}

func resolveMCPProjectWithDetector(s *store.Store, explicit, defaultProject string, requireKnownProcess bool, detect func(string) projectpkg.DetectionResult) (projectpkg.DetectionResult, error) {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	result, err := projectpkg.Resolve(projectpkg.ResolutionOptions{
		Mode:                 projectpkg.ResolutionCurrent,
		Explicit:             explicit,
		ProcessOverride:      defaultProject,
		Directory:            cwd,
		ProjectExists:        s.ProjectExists,
		Detect:               detect,
		RequireKnownExplicit: strings.TrimSpace(explicit) != "",
		RequireKnownProcess:  requireKnownProcess,
	})
	if err == nil {
		return result, nil
	}
	var unknown *projectpkg.UnknownProjectError
	if errors.As(err, &unknown) {
		if strings.TrimSpace(explicit) != "" {
			if detected, ok := explicitDetectedProject(s, unknown.Name, cwd, detect); ok {
				return detected, nil
			}
		}
		stats, err := loadMCPStats(s)
		if err != nil {
			return result, err
		}
		return result, &unknownProjectError{Name: unknown.Name, AvailableProjects: stats.Projects}
	}
	if errors.Is(err, projectpkg.ErrInvalidProjectName) {
		return result, &invalidExplicitProjectError{Name: firstProjectValue(explicit, defaultProject), Reason: err.Error()}
	}
	return result, err
}

// explicitDetectedProject accepts an explicit name without stored data when it
// is the project omission would resolve for directory. Inspection runs first so
// a mismatched name never establishes a Git binding.
func explicitDetectedProject(s *store.Store, project, directory string, detect func(string) projectpkg.DetectionResult) (projectpkg.DetectionResult, bool) {
	var res projectpkg.DetectionResult
	for _, resolve := range []func(string) projectpkg.DetectionResult{s.InspectProject, detect} {
		res = resolve(directory)
		if res.Error != nil {
			return projectpkg.DetectionResult{}, false
		}
		if detected, _ := store.NormalizeProject(res.Project); detected != project {
			return projectpkg.DetectionResult{}, false
		}
	}
	return projectpkg.DetectionResult{Project: project, Source: projectpkg.SourceExplicitOverride, Path: res.Path}, true
}

func firstProjectValue(explicit, defaultProject string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if value, ok := projectpkg.ProcessOverride(defaultProject); ok {
		return value
	}
	return ""
}

// addImplicitGitProjectAdvisory preserves other resolver warnings and runs only
// after a capture or new session succeeds, so a failure cannot consume it.
func addImplicitGitProjectAdvisory(s *store.Store, res *projectpkg.DetectionResult) {
	advisory := res.ImplicitGitProjectCollisionWarning(s.DataDir())
	if advisory == "" {
		return
	}
	if res.Warning != "" {
		res.Warning += "\n"
	}
	res.Warning += advisory
}

// respondWithProject wraps a tool result by prepending the project envelope
// fields (project, project_source, project_path) to the text output.
// extra is an optional map of additional fields to include.
func respondWithProject(res projectpkg.DetectionResult, text string, extra map[string]any) *mcp.CallToolResult {
	envelope := map[string]any{
		"project":        res.Project,
		"project_source": res.Source,
		"project_path":   res.Path,
		"result":         text,
	}
	if res.Warning != "" {
		envelope["warning"] = res.Warning
	}
	for k, v := range extra {
		envelope[k] = v
	}
	out, _ := jsonMarshal(envelope)
	return mcp.NewToolResultText(string(out))
}

// writeProjectErrorResult formats and returns a structured error result when project
// resolution fails. It handles ambiguous project errors and invalid configs.
func writeProjectErrorResult(activity *SessionActivity, sessionID string, res projectpkg.DetectionResult, err error) *mcp.CallToolResult {
	code := "project_resolution_failed"
	if errors.Is(err, projectpkg.ErrAmbiguousProject) {
		code = "ambiguous_project"
	}
	if errors.Is(err, projectpkg.ErrExplicitProjectRequired) {
		return errorWithMeta("explicit_project_required", err.Error(), nil)
	}
	var transition *projectpkg.ProjectTransitionError
	if errors.As(err, &transition) {
		return errorWithMeta("project_transition_conflict", err.Error(), res.AvailableProjects)
	}
	if errors.Is(err, projectpkg.ErrProjectHistoryUnavailable) {
		return errorWithMeta("project_history_unavailable", err.Error(), nil)
	}
	if errors.Is(err, store.ErrDatabaseGenerationChanged) {
		return errorWithMeta("database_generation_changed", err.Error(), res.AvailableProjects)
	}
	if errors.Is(err, store.ErrProjectOwnershipAmbiguous) {
		return errorWithMeta("session_project_ownership_ambiguous", err.Error(), res.AvailableProjects)
	}
	if errors.Is(err, projectpkg.ErrRepositoryBinding) {
		return errorWithMeta(
			"repository_binding_unavailable",
			fmt.Sprintf("Cannot determine project: %s. Configure the repository's .engram/config.json with the intended canonical project.", err),
			nil,
		)
	}
	if errors.Is(err, projectpkg.ErrInvalidConfig) {
		code = "invalid_project_config"
	}
	var choiceErr *invalidProjectChoiceError
	if errors.As(err, &choiceErr) {
		if choiceErr.Name == "" {
			return errorWithMeta("invalid_project_choice",
				"Project choice is empty; choose exactly one value from available_projects and retry with project_choice_reason=user_selected_after_ambiguous_project",
				choiceErr.AvailableProjects,
			)
		}
		return errorWithMeta("invalid_project_choice",
			fmt.Sprintf("Project choice %q is not one of available_projects", choiceErr.Name),
			choiceErr.AvailableProjects,
		)
	}
	var missingTokenErr *missingRecoveryTokenError
	if errors.As(err, &missingTokenErr) {
		return errorWithMeta("missing_recovery_token",
			fmt.Sprintf("project_choice_reason=user_selected_after_ambiguous_project for %q requires the recovery_token from the ambiguous_project error", missingTokenErr.Name),
			missingTokenErr.AvailableProjects,
		)
	}
	var invalidTokenErr *invalidRecoveryTokenError
	if errors.As(err, &invalidTokenErr) {
		return errorWithMeta("invalid_recovery_token",
			fmt.Sprintf("recovery_token is invalid, stale, or not valid for selected project %q", invalidTokenErr.Name),
			invalidTokenErr.AvailableProjects,
		)
	}
	var explicitErr *invalidExplicitProjectError
	if errors.As(err, &explicitErr) {
		return errorWithMeta("invalid_project",
			fmt.Sprintf("Project %q is invalid: %s", explicitErr.Name, explicitErr.Reason),
			res.AvailableProjects,
		)
	}
	var collisionErr *normalizedProjectCollisionError
	if errors.As(err, &collisionErr) {
		message := fmt.Sprintf(
			"Project %q collapses to stored bucket %q, but multiple exact candidates would share that bucket: %s. Refuse write until the colliding project names are disambiguated.",
			collisionErr.Name,
			collisionErr.Normalized,
			strings.Join(collisionErr.CollidingProjects, ", "),
		)
		return errorWithMeta("project_name_collision", message, res.AvailableProjects)
	}
	var unknownSessionErr *unknownSessionError
	if errors.As(err, &unknownSessionErr) {
		result := errorWithMeta("unknown_session",
			fmt.Sprintf("Session %q was provided but does not exist", unknownSessionErr.SessionID),
			res.AvailableProjects,
		)
		// Structured recovery fields let a caller retry deterministically
		// instead of re-parsing the hint string: drop session_id and retry
		// the same call unchanged (#683). Never auto-retry on the caller's
		// behalf here — that would hide typos and fragment session history.
		addErrorMetadata(result, map[string]any{
			"invalid_session_id":       unknownSessionErr.SessionID,
			"retry_without_session_id": true,
		})
		return result
	}
	var unknownProjectErr *unknownProjectError
	if errors.As(err, &unknownProjectErr) {
		return errorWithMeta("unknown_project",
			fmt.Sprintf("Project %q is not backed by known context. Use an existing project, a matching session, repo .engram/config.json, the project detected for the current directory, or ambiguous-project recovery.", unknownProjectErr.Name),
			unknownProjectErr.AvailableProjects,
		)
	}
	var mismatchErr *sessionProjectMismatchError
	if errors.As(err, &mismatchErr) {
		return errorWithMeta("session_project_mismatch",
			fmt.Sprintf("Session %q belongs to project %q, but request targeted %q", mismatchErr.SessionID, mismatchErr.SessionProject, mismatchErr.ExplicitProject),
			res.AvailableProjects,
		)
	}
	result := errorWithMeta(code, fmt.Sprintf("Cannot determine project: %s", err), res.AvailableProjects)
	if code == "ambiguous_project" && activity != nil {
		if strings.TrimSpace(sessionID) == "" {
			sessionID = defaultSessionID("")
		}
		addErrorMetadata(result, map[string]any{
			"recovery_token":    activity.IssueAmbiguousProjectRecoveryToken(sessionID, res.AvailableProjects, res.Path),
			"token_ttl_seconds": int(ambiguousProjectRecoveryTTL.Seconds()),
		})
	}
	return result
}

// readProjectErrorResult keeps read-tool ambiguity actionable just like writes.
// In particular, callers need the detected candidates and short-lived recovery
// context rather than an opaque tool error that discards the resolver result.
func readProjectErrorResult(activity *SessionActivity, res projectpkg.DetectionResult, err error) *mcp.CallToolResult {
	var result *mcp.CallToolResult
	var unknownProjectErr *unknownProjectError
	if errors.As(err, &unknownProjectErr) {
		result = errorWithMeta("unknown_project",
			fmt.Sprintf("Project %q not found in store", unknownProjectErr.Name),
			unknownProjectErr.AvailableProjects,
		)
	} else {
		result = writeProjectErrorResult(activity, defaultSessionID(""), res, err)
	}
	if errors.Is(err, projectpkg.ErrAmbiguousProject) {
		addErrorMetadata(result, map[string]any{"hint": "Ask the user to choose a project, then retry the same read tool with its project filter; alternatively cd into the target repo or configure repo .engram/config.json. Do not retry a write tool to recover this read."})
	}
	addErrorMetadata(result, map[string]any{
		"project":        res.Project,
		"project_source": res.Source,
		"project_path":   res.Path,
	})
	return result
}

func recoveryActivity(activities []*SessionActivity) *SessionActivity {
	if len(activities) > 0 && activities[0] != nil {
		return activities[0]
	}
	return NewSessionActivity(10 * time.Minute)
}

func addErrorMetadata(result *mcp.CallToolResult, metadata map[string]any) {
	if result == nil || len(result.Content) == 0 || len(metadata) == 0 {
		return
	}
	text, ok := mcp.AsTextContent(result.Content[0])
	if !ok {
		return
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(text.Text), &envelope); err != nil {
		return
	}
	for k, v := range metadata {
		envelope[k] = v
	}
	out, err := jsonMarshal(envelope)
	if err != nil {
		return
	}
	result.Content[0] = mcp.NewTextContent(string(out))
}

// errorWithMeta returns a structured tool error result with error_code,
// message, available_projects, and a hint for resolution.
func errorWithMeta(code, msg string, availableProjects []string) *mcp.CallToolResult {
	envelope := map[string]any{
		"error_code":         code,
		"message":            msg,
		"available_projects": availableProjects,
	}
	switch code {
	case "explicit_project_required":
		envelope["hint"] = "Set ENGRAM_PROJECT or .engram/config.json project_name, or supply a supported explicit project; do not guess a folder name."
	case "ambiguous_project":
		envelope["hint"] = "Ask the user to choose one of available_projects, then retry the same write tool with project and project_choice_reason=user_selected_after_ambiguous_project; alternatively cd into the target repo or add repo .engram/config.json."
	case "database_generation_changed":
		envelope["hint"] = "Restart Engram and retry."
	case "invalid_project_choice":
		envelope["hint"] = "Use exactly one of available_projects after asking the user, or cd into the target repo, or add repo .engram/config.json."
	case "missing_recovery_token":
		envelope["hint"] = "Retry with the recovery_token returned by the ambiguous_project error after the user selects one available_projects value."
	case "invalid_recovery_token":
		envelope["hint"] = "Request a fresh ambiguous_project recovery_token and retry with the same session, cwd context, and selected available_projects value before it expires."
	case "unknown_project":
		envelope["hint"] = "Use one of the available_projects values, or omit project to auto-detect."
	case "invalid_project_config":
		envelope["hint"] = "Fix .engram/config.json so project_name is a non-empty project name."
	case "repository_binding_unavailable":
		envelope["hint"] = "Configure the repository's .engram/config.json with the intended canonical project."
	case "invalid_project":
		envelope["hint"] = "Use a non-empty project name, not a path."
	case "unknown_session":
		envelope["hint"] = "Start the session first, omit session_id, or retry with an existing session_id."
	case "session_already_ended":
		envelope["hint"] = "Resume through the host or start with a new session ID. Ended sessions cannot be reopened."
	case "session_project_mismatch":
		envelope["hint"] = "Use a project that matches the existing session, or omit session_id and write to a different project."
	case "session_project_ownership_ambiguous":
		envelope["hint"] = "Use ownership rescue to classify the historical session before writing to a different project."
	case "project_required":
		envelope["hint"] = "Use ownership rescue before updating this historical record, then retry the field update."
	case "project_mismatch":
		envelope["hint"] = "Switch to the observation's owning project, then retry the field update."
	}
	out, _ := jsonMarshal(envelope)
	result := mcp.NewToolResultText(string(out))
	result.IsError = true
	return result
}

// jsonMarshal marshals v to JSON. Named to allow test injection if needed.
func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// defaultSessionID returns a project-scoped default session ID.
// If project is non-empty: "manual-save-{project}"
// If project is empty: "manual-save"
func defaultSessionID(project string) string {
	if project == "" {
		return "manual-save"
	}
	return "manual-save-" + project
}

// hostParentPID is the host agent process that launched this MCP server. It is
// a variable so tests can simulate the host.
var hostParentPID = os.Getppid

var (
	errAmbiguousRuntimeSessions       = errors.New("ambiguous runtime sessions")
	errUnresolvableHostSessionBinding = errors.New("unresolvable host session binding")
)

type sessionResolutionError struct {
	cause   error
	message string
}

func (e *sessionResolutionError) Error() string { return e.message }

func (e *sessionResolutionError) Is(target error) bool { return target == e.cause }

func newSessionResolutionError(cause error, message string) error {
	return &sessionResolutionError{cause: cause, message: message}
}

// resolveHostBoundSession resolves an omitted session_id through the host
// process that launched this MCP server (#1693). The host's hooks publish which
// session the host currently serves; reading that through our own parent keeps
// writes bound across /clear, resume and fork, and does not depend on a
// PreToolUse hook finishing before the host cancels it. Empty ID and nil error
// mean no verified process binding; an unresolvable verified binding must reject
// the write rather than fall back to a different session.
func resolveHostBoundSession(s *store.Store, project string) (string, error) {
	if s == nil {
		return "", nil
	}
	root, ok := hostbind.Lookup(s.DataDir(), hostParentPID())
	if !ok {
		return "", nil
	}
	bindingError := newSessionResolutionError(errUnresolvableHostSessionBinding, "host session binding cannot resolve a live session for the requested project; provide session_id explicitly or restart the host session to refresh its binding")
	bound, err := s.GetSession(root)
	if err != nil {
		return "", bindingError
	}
	wanted, _ := store.NormalizeProject(project)
	owner, _ := store.NormalizeProject(bound.Project)
	if wanted == "" || owner != wanted {
		return "", bindingError
	}
	id, err := s.ResolveRuntimeSessionWithOwnershipMode(bound.ID, bound.Project, bound.Directory, bound.OwnershipMode)
	if err != nil || id == "" {
		return "", bindingError
	}
	return id, nil
}

// resolveFallbackSessionID resolves an omitted session_id without guessing
// between concurrent runtime sessions. The working directory only narrows
// candidates; a persisted session ID remains the sole identity.
func resolveFallbackSessionID(s *store.Store, project string, evidence ...*store.ProjectProvenance) (string, error) {
	return resolveFallbackSessionIDAtDirectory(s, project, "", evidence...)
}

func resolveFallbackSessionIDAtDirectory(s *store.Store, project, directory string, evidence ...*store.ProjectProvenance) (string, error) {
	if id, err := resolveHostBoundSession(s, project); err != nil || id != "" {
		return id, err
	}
	if directory == "" {
		directory = currentWorkingDirectory()
	}
	if s != nil {
		ids, err := s.ActiveRuntimeSessions(project, runtimeSessionDirectory(directory))
		if err == nil {
			switch len(ids) {
			case 0:
				return s.ResolveManualSession(project, directory, evidence...)
			case 1:
				return ids[0], nil
			default:
				return "", newSessionResolutionError(errAmbiguousRuntimeSessions, fmt.Sprintf("multiple active runtime sessions match the current project and directory; provide session_id, end other active matching sessions, or save independently with engram save. The resolved project is %q; pass that exact name as the --project value and never invent another. This writes to an independent project manual-save session and does not bind it to this MCP session", project))
			}
		}
	}
	if s != nil {
		return s.ResolveManualSession(project, directory, evidence...)
	}
	return defaultSessionID(project), nil
}

func intArg(req mcp.CallToolRequest, key string, defaultVal int) int {
	v, ok := req.GetArguments()[key].(float64)
	if !ok {
		return defaultVal
	}
	return int(v)
}

// historyCursorArg reads the optional history_cursor argument as a
// non-negative integer, defaulting to 0 (the most recent page) when omitted.
// Invalid values return an error that the handler surfaces as a tool error, so
// a malformed cursor can never be silently misread.
func historyCursorArg(req mcp.CallToolRequest) (int64, error) {
	raw, ok := req.GetArguments()["history_cursor"]
	if !ok {
		return 0, nil
	}
	return agentops.HistoryCursor(raw)
}

// int64Arg reads a numeric observation ID (or relation ID) argument,
// rejecting fractional, NaN and out-of-range values instead of silently
// truncating them: int(2.9) would otherwise address observation #2, so a
// malformed id could update or delete a different memory than the caller
// named. It mirrors historyCursorArg's contract.
func int64Arg(req mcp.CallToolRequest, key string, defaultVal int64) (int64, error) {
	raw, ok := req.GetArguments()[key]
	if !ok || raw == nil {
		return defaultVal, nil
	}
	f, ok := raw.(float64)
	if !ok || math.Trunc(f) != f || f >= 0x1p63 || f < -0x1p63 {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	return int64(f), nil
}

// idProperty publishes an observation-id argument accepted as a number or a
// string (numeric text, with or without a leading #, or a sync id). The
// property is optional in the schema because the observation_id alias may
// carry the value instead; handlers require exactly one resolved spelling.
func idProperty(name, description string) mcp.ToolOption {
	return mcp.WithAny(name,
		mcp.Description(description),
		func(schema map[string]any) { schema["type"] = []string{"number", "string"} },
	)
}

// resolveObservationIDValue reads one id spelling: a JSON number (whole,
// in int64 range, exactly as int64Arg requires), numeric text with or
// without a leading #, or a sync id resolved through the store. Live-only
// unless includeDeleted is set for an explicit destructive path.
func resolveObservationIDValue(s *store.Store, key string, raw any, includeDeleted bool) (int64, error) {
	switch v := raw.(type) {
	case float64:
		if math.Trunc(v) != v || v >= 0x1p63 || v < -0x1p63 {
			return 0, fmt.Errorf("%s must be an integer", key)
		}
		return int64(v), nil
	case string:
		text := strings.TrimSpace(v)
		if numeric, err := strconv.ParseInt(strings.TrimPrefix(text, "#"), 10, 64); err == nil {
			return numeric, nil
		}
		if s != nil && text != "" {
			var obs *store.Observation
			var err error
			if includeDeleted {
				obs, err = s.GetObservationBySyncIDIncludingDeleted(text)
			} else {
				obs, err = s.GetObservationBySyncID(text)
			}
			if err == nil {
				if includeDeleted {
					// A sync id shared by several rows does not name one
					// destructive target: reads pick the newest live row
					// while this lookup picks the newest row overall, so
					// the two can select different observations. Require
					// the numeric row id when the sync id is not unique.
					count, countErr := s.CountObservationsBySyncID(text)
					if countErr != nil {
						return 0, fmt.Errorf("%s %q could not be resolved unambiguously: %v", key, v, countErr)
					}
					if count > 1 {
						return 0, fmt.Errorf("%s %q is ambiguous: %d observations share this sync id; use the numeric id", key, v, count)
					}
				}
				return obs.ID, nil
			}
		}
		return 0, fmt.Errorf("%s %q does not name an observation", key, v)
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}
}

// observationAddressedBySyncID reports whether any id spelling carries a
// sync id rather than a numeric row id. Numeric text (with or without a
// leading #) is a numeric address, exactly as resolveObservationIDValue
// parses it.
func observationAddressedBySyncID(args map[string]any) bool {
	for _, key := range []string{"id", "observation_id"} {
		raw, ok := args[key]
		if !ok || raw == nil {
			continue
		}
		text, ok := raw.(string)
		if !ok {
			continue
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if _, err := strconv.ParseInt(strings.TrimPrefix(text, "#"), 10, 64); err != nil {
			return true
		}
	}
	return false
}

// expectedIDArg parses the expected_id instance precondition: a whole
// JSON number or numeric text (with or without a leading #), exactly as
// the numeric id forms resolve. Sync ids are never accepted here: the
// precondition must name the numeric instance itself.
func expectedIDArg(raw any) (int64, error) {
	switch v := raw.(type) {
	case float64:
		if math.Trunc(v) != v || v >= 0x1p63 || v < -0x1p63 {
			return 0, fmt.Errorf("expected_id must be an integer")
		}
		return int64(v), nil
	case string:
		if numeric, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(v), "#"), 10, 64); err == nil {
			return numeric, nil
		}
		return 0, fmt.Errorf("expected_id must be an integer")
	default:
		return 0, fmt.Errorf("expected_id must be an integer")
	}
}

// observationIDArg resolves the id and observation_id spellings of an
// observation address. When both are present they must resolve to the same
// observation; conflicting spellings are an error, never a guess (#2524).
func observationIDArg(s *store.Store, args map[string]any) (int64, bool, error) {
	return observationIDArgIncludingDeleted(s, args, false)
}

// observationIDArgIncludingDeleted resolves an observation address with
// soft-deleted rows included only when includeDeleted is set for an explicit
// destructive path (hard deletion); other tools stay live-only.
func observationIDArgIncludingDeleted(s *store.Store, args map[string]any, includeDeleted bool) (int64, bool, error) {
	var resolved int64
	present := false
	for _, key := range []string{"id", "observation_id"} {
		raw, ok := args[key]
		if !ok || raw == nil {
			continue
		}
		value, err := resolveObservationIDValue(s, key, raw, includeDeleted)
		if err != nil {
			return 0, false, err
		}
		if present && value != resolved {
			return 0, false, fmt.Errorf("conflicting id arguments: id and observation_id name different observations; send only one")
		}
		resolved, present = value, true
	}
	return resolved, present, nil
}

// normalizeJudgeArgs folds the verdict spellings (relation, verdict,
// judgment) and reason spellings (reason, rationale, reasoning, note) into
// the canonical keys JudgeParams reads. Two spellings carrying different
// values are an error, never a guess (#2524).
func normalizeJudgeArgs(args map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(args))
	for key, value := range args {
		out[key] = value
	}
	fold := func(canonical string, aliases ...string) error {
		keys := append([]string{canonical}, aliases...)
		var value string
		seen := false
		for _, key := range keys {
			raw, ok := out[key]
			if !ok || raw == nil {
				continue
			}
			text, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%s must be a string", canonical)
			}
			if seen && text != value {
				return fmt.Errorf("conflicting %s arguments: %s and its aliases name different values; send only one", canonical, canonical)
			}
			value, seen = text, true
		}
		if seen {
			out[canonical] = value
		}
		for _, alias := range aliases {
			delete(out, alias)
		}
		return nil
	}
	if err := fold("relation", "verdict", "judgment"); err != nil {
		return nil, err
	}
	if err := fold("reason", "rationale", "reasoning", "note"); err != nil {
		return nil, err
	}
	return out, nil
}

// judgmentBatchArgs resolves the judgments/candidates list spellings (and a
// single judgment sent at the top level) into the canonical judgments key
// JudgmentBatch reads. Conflicting list spellings are an error (#2524).
func judgmentBatchArgs(args map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(args))
	for key, value := range args {
		out[key] = value
	}
	judgments, hasJudgments := args["judgments"]
	candidates, hasCandidates := args["candidates"]
	if hasJudgments && hasCandidates && judgments != nil && candidates != nil && !reflect.DeepEqual(judgments, candidates) {
		return nil, fmt.Errorf("conflicting judgments and candidates arguments: send the list under one key")
	}
	// A list envelope plus a single top-level judgment are competing forms:
	// the list would win and the top-level judgment would be silently
	// dropped without an outcome. Reject the combination by presence,
	// before any item is processed (#2524).
	singleKeys := []string{"judgment_id", "relation", "verdict", "judgment"}
	listPresent := (hasJudgments && judgments != nil) || (hasCandidates && candidates != nil)
	if listPresent {
		for _, key := range singleKeys {
			if _, present := args[key]; present {
				return nil, fmt.Errorf("conflicting mem_judge_many arguments: send the judgments list or a single top-level judgment, not both")
			}
		}
	}
	if hasCandidates && candidates != nil && (!hasJudgments || judgments == nil) {
		out["judgments"] = candidates
	}
	delete(out, "candidates")
	if _, ok := out["judgments"]; !ok {
		for _, key := range singleKeys {
			if _, present := args[key]; present {
				item := make(map[string]any, len(args))
				for key, value := range args {
					if key != "session_id" {
						item[key] = value
					}
				}
				out["judgments"] = []any{item}
				break
			}
		}
	}
	return out, nil
}

var sessionSummarySectionKeys = []string{"Goal", "Instructions", "Discoveries", "Accomplished", "Next Steps", "Relevant Files"}

// sessionSummaryContent reads mem_session_summary content either from the
// canonical content key or assembled from the six section keys. Sending
// both is a conflict, never a guess (#2524): presence of the content key
// conflicts even when its text is blank (same presence idiom as
// capturePassiveContent).
func sessionSummaryContent(args map[string]any) (string, error) {
	content, _ := args["content"].(string)
	_, hasContent := args["content"]
	var sections []string
	for _, key := range sessionSummarySectionKeys {
		if value, ok := args[key].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				sections = append(sections, "## "+key+"\n"+trimmed)
			}
		}
	}
	if len(sections) > 0 {
		if hasContent {
			return "", fmt.Errorf("conflicting mem_session_summary arguments: send content or the six section keys (Goal, Instructions, Discoveries, Accomplished, Next Steps, Relevant Files), not both")
		}
		return strings.Join(sections, "\n\n"), nil
	}
	return content, nil
}

// capturePassiveContent reads mem_capture_passive content from content or
// its input alias. Sending both is a conflict, never a guess (#2524):
// presence of the content key conflicts whenever input is populated,
// even when the content text is blank or identical (same presence idiom
// as sessionSummaryContent).
func capturePassiveContent(args map[string]any) (string, error) {
	content, hasContent := args["content"]
	input, hasInput := args["input"]
	contentText, contentIsString := content.(string)
	inputText, inputIsString := input.(string)
	if hasContent && hasInput && inputIsString && strings.TrimSpace(inputText) != "" {
		return "", fmt.Errorf("conflicting content and input arguments: send the text under one key")
	}
	if hasContent && hasInput && contentIsString && inputIsString && contentText != inputText {
		return "", fmt.Errorf("conflicting content and input arguments: send the text under one key")
	}
	if contentIsString && contentText != "" {
		return contentText, nil
	}
	if inputIsString {
		return inputText, nil
	}
	return contentText, nil
}

func boolArg(req mcp.CallToolRequest, key string, defaultVal bool) bool {
	v, ok := req.GetArguments()[key].(bool)
	if !ok {
		return defaultVal
	}
	return v
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}
