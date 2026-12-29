package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	projectpkg "github.com/Gentleman-Programming/engram/v3/internal/project"
)

// All prompt work shares this deadline; Codex kills hooks at 2s.
const codexUserPromptDeadline = 1500 * time.Millisecond

// The compact hook has 10s, including project lookup (up to 2s), prior context
// (up to 3s), and process startup and output.
const codexCompactionResolveDeadline = 3 * time.Second

const corePromptBootstrap = "Engram core is active. Use mem_context only when prior context is missing or insufficient. Discover individual tools as needed."
const codexToolSearchMessage = "CRITICAL FIRST ACTION — Execute this ToolSearch NOW before responding to the user:\nselect:mcp__engram__mem_save,mcp__engram__mem_search,mcp__engram__mem_context,mcp__engram__mem_session_summary,mcp__engram__mem_session_start,mcp__engram__mem_session_end,mcp__engram__mem_get_observation,mcp__engram__mem_suggest_topic_key,mcp__engram__mem_capture_passive,mcp__engram__mem_save_prompt,mcp__engram__mem_update,mcp__engram__mem_current_project,mcp__engram__mem_judge\n\nAfter loading tools, call mem_context to check for prior session history before responding."

type codexPromptInput struct {
	CWD       string          `json:"cwd"`
	SessionID string          `json:"session_id"`
	Prompt    string          `json:"prompt"`
	Event     string          `json:"hook_event_name"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// mayRegister names the only events allowed to register a host session that
// SessionStart missed. Adapters forward every payload to the same resolve
// action, so SubagentStop, compaction and unnamed events stay read-only.
func (in codexPromptInput) mayRegister() bool {
	switch in.Event {
	case "UserPromptSubmit":
		return strings.TrimSpace(in.Prompt) != ""
	case "PreToolUse":
		var arguments map[string]json.RawMessage
		return json.Unmarshal(in.ToolInput, &arguments) == nil && arguments != nil
	}
	return false
}

func cmdCodexUserPromptSubmit() {
	_ = runCodexUserPromptSubmitIO(os.Stdin, os.Stdout, codexHookURL(), os.TempDir(), time.Now)
}

func runCodexUserPromptSubmitIO(input io.Reader, output io.Writer, baseURL, stateDir string, now func() time.Time) error {
	data, err := io.ReadAll(input)
	if err != nil {
		return err
	}
	response := runCodexUserPromptSubmit(data, baseURL, stateDir, now)
	if !json.Valid(response) {
		response = []byte("{}")
	}
	written, err := output.Write(response)
	if err != nil {
		return err
	}
	if written != len(response) {
		return io.ErrShortWrite
	}
	return nil
}

func runCodexUserPromptSubmit(input []byte, baseURL, stateDir string, now func() time.Time) []byte {
	var in codexPromptInput
	valid := json.Unmarshal(input, &in) == nil
	key := in.SessionID
	if key == "" {
		key = "unknown-" + strconv.Itoa(os.Getpid())
	}
	loaded, nudge := codexPromptStatePaths(stateDir, key)
	first := codexFirstPrompt(loaded)
	fallback := []byte("{}")
	if first {
		if os.Getenv("ENGRAM_PROFILE") == "core" {
			fallback = codexMessage(corePromptBootstrap)
		} else {
			fallback = codexMessage(codexToolSearchMessage)
		}
	}
	if !valid || strings.TrimSpace(in.CWD) == "" || baseURL == "" {
		return fallback
	}

	ctx, cancel := context.WithTimeout(context.Background(), codexUserPromptDeadline)
	defer cancel()
	_, client := hookEndpointClient(baseURL)
	selection, authorized := codexHookProject(ctx, client, baseURL, in.SessionID, in.CWD)
	if !authorized {
		return fallback
	}
	project := selection.name
	effective, _ := codexResolveOrRegister(ctx, client, baseURL, in, selection)
	if effective == "" {
		return fallback
	}
	if in.Prompt != "" && in.SessionID != "" {
		body, _ := json.Marshal(map[string]string{"session_id": effective, "project": project, "content": in.Prompt})
		// Do not retry: a timeout cannot prove a dispatched persistence write failed.
		_ = codexJSON(ctx, client, http.MethodPost, baseURL+"/prompts", body, nil)
	}
	if first {
		return fallback
	}
	age, knownAge := codexSessionAge(ctx, client, baseURL, effective, now())
	if knownAge && age < 5*time.Minute {
		return []byte("{}")
	}
	last, hasLast, observationsOK := codexLastSave(ctx, client, baseURL, project)
	if !observationsOK {
		return []byte("{}")
	}
	elapsed := age
	if hasLast {
		elapsed = now().Sub(last)
	}
	if (!hasLast && !knownAge) || elapsed < 15*time.Minute || !codexNudgeAllowed(nudge, now()) {
		return []byte("{}")
	}
	return codexMessage("MEMORY REMINDER: It's been at least 15 minutes since your last save. If you've made decisions, discoveries, or completed significant work, call mem_save now.")
}

// codexAcknowledgedID accepts only the server's exact host binding or a numeric
// continuation of that host. Neither model arguments nor unrelated IDs qualify.
func codexAcknowledgedID(fields map[string]json.RawMessage, host string, resume bool) string {
	for _, key := range []string{"error", "error_code", "code"} {
		if _, present := fields[key]; present {
			return ""
		}
	}
	var id, status, from string
	if json.Unmarshal(fields["id"], &id) != nil || json.Unmarshal(fields["status"], &status) != nil || status != "created" || strings.TrimSpace(host) == "" {
		return ""
	}
	if raw, present := fields["resumed_from"]; present {
		if json.Unmarshal(raw, &from) != nil || from != host {
			return ""
		}
	}
	if id == host {
		return id
	}
	if !resume || from != host || !codexContinuation(id, host) {
		return ""
	}
	return id
}

func codexContinuation(id, host string) bool {
	prefix := host + ":resume:"
	if !strings.HasPrefix(id, prefix) {
		return false
	}
	n := strings.TrimPrefix(id, prefix)
	return n != "" && strings.IndexFunc(n, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func codexRegisterAt(ctx context.Context, client *http.Client, base, host, cwd string, selection hookProjectSelection) string {
	if strings.TrimSpace(host) == "" {
		return ""
	}
	registration := selection.registrationFields(host, cwd)
	registration["resume"] = true
	body, _ := json.Marshal(registration)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/sessions", strings.NewReader(string(body)))
	if err != nil {
		return ""
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	var fields map[string]json.RawMessage
	if response.StatusCode != http.StatusCreated || json.NewDecoder(response.Body).Decode(&fields) != nil {
		return ""
	}
	return codexAcknowledgedID(fields, host, true)
}

const codexCoreUpgradeReason = "Engram core lacks runtime session resolution. Upgrade the core to match the CLI, then manually restart the running Engram server and start a new Codex session."
const codexSessionNotRegisteredReason = "Codex host session is not registered; start a new Codex session to register it"

func codexRuntimeAt(ctx context.Context, client *http.Client, base, host, cwd, project, operation string) string {
	id, _ := codexRuntimeResult(ctx, client, base, host, cwd, project, operation)
	return id
}

func codexRuntimeResult(ctx context.Context, client *http.Client, base, host, cwd, project, operation string) (string, string) {
	const failure = "Codex host session resolution could not be confirmed"
	if operation == "resolve" {
		var health struct {
			Status       string          `json:"status"`
			Service      string          `json:"service"`
			Capabilities map[string]bool `json:"capabilities"`
		}
		if !codexJSON(ctx, client, http.MethodGet, base+"/health", nil, &health) || health.Status != "ok" || health.Service != "engram" {
			return "", "Cannot confirm Engram core health response; check the server endpoint and connection"
		}
		if !health.Capabilities["runtime_session_resolution"] {
			return "", codexCoreUpgradeReason
		}
	}
	scope := map[string]string{"id": host, "directory": cwd, "project": project}
	id, reason, conflict := codexRuntimeRequest(ctx, client, base, host, scope, operation)
	if !conflict {
		return id, reason
	}
	// Only a received scope-conflict rejection permits rebinding. Normal paths,
	// transport uncertainty and unrelated errors never add a lookup or replay.
	root, known, lookupErr := hookSessionOwnerProject(ctx, client, base, host)
	mode := strings.TrimSpace(root.OwnershipMode)
	if lookupErr != nil || !known || root.EndedAt == nil || strings.TrimSpace(root.Directory) == "" || (mode != "shared" && mode != "project_owned") {
		return "", failure
	}
	// Keep the caller's project: project-owned foreign requests remain rejected,
	// while shared roots retain their existing cross-project permissions.
	scope["directory"], scope["ownership_mode"] = root.Directory, mode
	id, reason, _ = codexRuntimeRequest(ctx, client, base, host, scope, operation)
	return id, reason
}

// codexResolveOrRegister recovers a host whose SessionStart never reached the
// server (#2600). The core gives the same "not registered" answer for an ended
// session, so an ended row is refused here, and registration never asks for
// resume: if the session ends meanwhile, the core refuses it too. A row that
// appeared since the first answer came from a concurrent hook; the second
// resolution applies the core's own ownership checks to it.
func codexResolveOrRegister(ctx context.Context, client *http.Client, base string, in codexPromptInput, selection hookProjectSelection) (string, string) {
	id, reason := codexRuntimeResult(ctx, client, base, in.SessionID, in.CWD, selection.name, "resolve")
	if reason != codexSessionNotRegisteredReason || !in.mayRegister() {
		return id, reason
	}
	root, known, err := hookSessionOwnerProject(ctx, client, base, in.SessionID)
	if err != nil || (known && root.EndedAt != nil) {
		return "", reason
	}
	if !known && hookRegisterSession(ctx, client, base, in.SessionID, selection, in.CWD, false) != nil {
		return "", reason
	}
	return codexRuntimeResult(ctx, client, base, in.SessionID, in.CWD, selection.name, "resolve")
}

func codexRuntimeRequest(ctx context.Context, client *http.Client, base, host string, scope map[string]string, operation string) (string, string, bool) {
	const failure = "Codex host session resolution could not be confirmed"
	body, _ := json.Marshal(scope)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/runtime-sessions/"+operation, strings.NewReader(string(body)))
	if err != nil {
		return "", failure, false
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return "", failure, false
	}
	defer func() { _ = response.Body.Close() }()
	var fields map[string]json.RawMessage
	data, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
	decodeErr := json.Unmarshal(data, &fields)
	if readErr != nil || len(data) > 65536 {
		return "", failure, false
	}
	if response.StatusCode == http.StatusNotFound && operation == "resolve" {
		var message string
		if decodeErr == nil && json.Unmarshal(fields["error"], &message) == nil && message == "sql: no rows in result set" {
			return "", codexSessionNotRegisteredReason, false
		}
		// A plain HTTP 404 is an absent route, not a missing identity.
		if decodeErr != nil && strings.TrimSpace(string(data)) == "404 page not found" {
			return "", codexCoreUpgradeReason, false
		}
	}
	if response.StatusCode == http.StatusConflict && decodeErr == nil {
		var message string
		if json.Unmarshal(fields["error"], &message) == nil && message == "runtime session scope conflict" {
			return "", failure, true
		}
	}
	if response.StatusCode != http.StatusOK || decodeErr != nil {
		return "", failure, false
	}
	var status string
	if json.Unmarshal(fields["status"], &status) != nil || (operation == "resolve" && status != "resolved") || (operation == "end" && status != "ended") {
		return "", failure, false
	}
	fields["status"] = json.RawMessage(`"created"`)
	id := codexAcknowledgedID(fields, host, true)
	if id == "" {
		return "", failure, false
	}
	return id, "", false
}

type codexLifecycleResult struct {
	SessionID             string `json:"session_id,omitempty"`
	Project               string `json:"project,omitempty"`
	ProjectLookupComplete bool   `json:"project_lookup_complete,omitempty"`
	ErrorCode             string `json:"error_code,omitempty"`
	reason                string
}

func cmdCodexLifecycle(action string, localCompaction bool) {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return
	}
	result := runCodexLifecycle(action, data, codexHookURL(), localCompaction)
	if os.Getenv("ENGRAM_HOOK_OUTPUT") == "json" {
		if result.SessionID != "" || result.Project != "" || result.ProjectLookupComplete || result.ErrorCode != "" {
			_ = json.NewEncoder(os.Stdout).Encode(result)
		}
	} else if result.SessionID != "" {
		_, _ = fmt.Fprintln(os.Stdout, result.SessionID)
	}
}

// Runtime identity belongs to the core, not a second platform-specific cache.
func runCodexLifecycle(action string, data []byte, base string, localCompaction bool) codexLifecycleResult {
	// A process-scoped flag from the adapter allows older cores to continue
	// handling codex-resolve with their existing budget.
	compaction := action == "codex-resolve" && (localCompaction || os.Getenv("ENGRAM_HOOK_CODEX_COMPACTION") == "1")
	budget := codexUserPromptDeadline
	if compaction {
		budget = codexCompactionResolveDeadline
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	result := runCodexLifecycleResult(ctx, action, data, base, localCompaction)
	if !localCompaction {
		result.Project = ""
		result.ProjectLookupComplete = false
	}
	if compaction && result.SessionID == "" {
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			result.ErrorCode = "runtime_resolve_deadline"
		case result.reason == codexSessionNotRegisteredReason:
			result.ErrorCode = "runtime_session_not_registered"
		}
	}
	return result
}

func runCodexLifecycleResult(ctx context.Context, action string, data []byte, base string, localCompaction bool) codexLifecycleResult {
	const failure = "Codex host session resolution could not be confirmed"
	var in codexPromptInput
	if json.Unmarshal(data, &in) != nil || strings.TrimSpace(in.SessionID) == "" || strings.TrimSpace(in.CWD) == "" || base == "" {
		return codexLifecycleResult{reason: failure}
	}
	_, client := hookEndpointClient(base)
	projectClient := client
	if localCompaction {
		// The old adapter required a project response from the configured origin.
		// A redirect must not select the authority on this standalone path.
		direct := *client
		direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		projectClient = &direct
	}
	selection, ok := codexHookProject(ctx, projectClient, base, in.SessionID, in.CWD)
	if !ok {
		// The adapter can skip a repeated presentation lookup after this attempt.
		return codexLifecycleResult{reason: failure, ProjectLookupComplete: localCompaction}
	}
	switch action {
	case "codex-register":
		return codexLifecycleResult{SessionID: codexRegisterAt(ctx, client, base, in.SessionID, in.CWD, selection)}
	case "codex-resolve":
		id, reason := codexResolveOrRegister(ctx, client, base, in, selection)
		return codexLifecycleResult{SessionID: id, Project: selection.name, reason: reason}
	case "codex-session-end":
		_ = codexRuntimeAt(ctx, client, base, in.SessionID, in.CWD, selection.name, "end")
	}
	return codexLifecycleResult{reason: failure}
}

// codexHookProject selects identity without changing runtime scope semantics.
// A known project-owned session keeps its owner even after cwd changes. Shared
// sessions retain caller-project permissions, requiring usable client evidence;
// a failed inspection never falls back to the persisted owner. Runtime conflict
// handling still performs its own authoritative lookup before its one retry.
func codexHookProject(ctx context.Context, client *http.Client, base, host, cwd string) (hookProjectSelection, bool) {
	if hookUsesClientProject() {
		owner, known, err := hookSessionOwnerProject(ctx, client, base, host)
		if err != nil {
			return hookProjectSelection{}, false
		}
		if known && owner.OwnershipMode == "project_owned" {
			return hookProjectSelection{name: owner.Project}, true
		}
		project, err := hookResolveCwdProject(ctx, client, base, cwd)
		return project, err == nil
	}
	var authority json.RawMessage
	if !codexJSON(ctx, client, http.MethodGet, base+"/project/current?cwd="+url.QueryEscape(cwd), nil, &authority) {
		return hookProjectSelection{}, false
	}
	return codexProjectAuthority(authority)
}

// hookEndpointClient shares endpoint selection across native hooks. Explicit TCP
// callers retain their endpoint even when the environment selects a socket.
func hookEndpointClient(base string) (string, *http.Client) {
	client := &http.Client{}
	configured := codexHookURL()
	if base == "" {
		base = configured
	}
	if strings.TrimSpace(os.Getenv("ENGRAM_URL")) == "" && base == "http://localhost" && base == configured {
		if socket := strings.TrimSpace(os.Getenv("ENGRAM_SOCKET")); socket != "" {
			client.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			}}
		}
	}
	return base, client
}

func codexHookURL() string {
	if base := strings.TrimSpace(os.Getenv("ENGRAM_URL")); base != "" {
		return strings.TrimRight(base, "/")
	}
	if strings.TrimSpace(os.Getenv("ENGRAM_SOCKET")) != "" {
		return "http://localhost"
	}
	port := strings.TrimSpace(os.Getenv("ENGRAM_PORT"))
	if port == "" {
		port = "7437"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return ""
	}
	return "http://127.0.0.1:" + port
}
func codexPromptStatePaths(dir, key string) (string, string) {
	sum := sha256.Sum256([]byte(key))
	name := "engram-codex-" + hex.EncodeToString(sum[:])
	return filepath.Join(dir, name+"-tools-loaded"), filepath.Join(dir, name+"-last-nudge")
}
func codexFirstPrompt(path string) bool {
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return true
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_ = file.Close()
		return true
	}
	return !os.IsExist(err)
}
func codexProjectAuthority(raw json.RawMessage) (hookProjectSelection, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return hookProjectSelection{}, false
	}
	if _, hasErrorHint := fields["error_hint"]; hasErrorHint {
		return hookProjectSelection{}, false
	}
	var project, source string
	if json.Unmarshal(fields["project"], &project) != nil || strings.TrimSpace(project) == "" ||
		json.Unmarshal(fields["project_source"], &source) != nil || !projectpkg.IsCanonicalProjectSource(source) {
		return hookProjectSelection{}, false
	}
	return hookProjectSelection{name: project, source: source}, true
}
func codexSessionAge(ctx context.Context, c *http.Client, baseURL, sessionID string, now time.Time) (time.Duration, bool) {
	if sessionID == "" {
		return 0, false
	}
	var response struct {
		StartedAt string `json:"started_at"`
	}
	if !codexJSON(ctx, c, http.MethodGet, baseURL+"/sessions/"+url.PathEscape(sessionID), nil, &response) {
		return 0, false
	}
	started, ok := codexHookTime(response.StartedAt)
	return now.Sub(started), ok
}
func codexLastSave(ctx context.Context, c *http.Client, baseURL, project string) (time.Time, bool, bool) {
	var response []struct {
		CreatedAt string `json:"created_at"`
	}
	path := baseURL + "/observations?project=" + url.QueryEscape(project) + "&limit=1&sort=created_at:desc"
	if !codexJSON(ctx, c, http.MethodGet, path, nil, &response) {
		return time.Time{}, false, false
	}
	if len(response) == 0 {
		return time.Time{}, false, true
	}
	last, ok := codexHookTime(response[0].CreatedAt)
	return last, ok, ok
}
func codexHookTime(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		parsed, err := time.Parse(layout, strings.TrimSpace(value))
		if err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}
func codexJSON(ctx context.Context, c *http.Client, method, endpoint string, body []byte, target any) bool {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return false
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.Do(request)
	if err != nil || response == nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return false
	}
	if target == nil {
		return true
	}
	decoder := json.NewDecoder(response.Body)
	return decoder.Decode(target) == nil && decoder.Decode(new(any)) == io.EOF
}
func codexNudgeAllowed(path string, now time.Time) bool {
	cooldown := 15 * time.Minute
	if seconds, err := strconv.Atoi(os.Getenv("ENGRAM_NUDGE_COOLDOWN_SECS")); err == nil && seconds >= 0 {
		cooldown = time.Duration(seconds) * time.Second
	}
	if last, err := os.ReadFile(path); err == nil {
		if epoch, err := strconv.ParseInt(strings.TrimSpace(string(last)), 10, 64); err == nil && now.Sub(time.Unix(epoch, 0)) < cooldown {
			return false
		}
	}
	return os.WriteFile(path, []byte(strconv.FormatInt(now.Unix(), 10)), 0o600) == nil
}

// A Codex UserPromptSubmit reply reaches the model only through
// hookSpecificOutput.additionalContext - the field the Claude Code plugin has
// used since #653. A top-level systemMessage renders to the terminal as a
// user-facing warning and never reaches the model (issue #2526).
func codexMessage(message string) []byte {
	output, _ := json.Marshal(map[string]map[string]string{
		"hookSpecificOutput": {
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": message,
		},
	})
	return output
}
