// Engram — Persistent memory for AI coding agents.
//
// Usage:
//
//	engram serve          Start HTTP + MCP server
//	engram mcp            Start MCP server only (stdio transport)
//	engram search <query> Search memories from CLI
//	engram save           Save a memory from CLI
//	engram context        Show recent context
//	engram stats          Show memory stats
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/autosync"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/constants"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/remote"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/syncguidance"
	"github.com/Gentleman-Programming/engram/v3/internal/cloudconfig"
	"github.com/Gentleman-Programming/engram/v3/internal/diagnostic"
	"github.com/Gentleman-Programming/engram/v3/internal/mcp"
	"github.com/Gentleman-Programming/engram/v3/internal/obsidian"
	"github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/setup"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
	"github.com/Gentleman-Programming/engram/v3/internal/timeutil"
	"github.com/Gentleman-Programming/engram/v3/internal/tui"
	versioncheck "github.com/Gentleman-Programming/engram/v3/internal/version"

	tea "github.com/charmbracelet/bubbletea"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// version is set via ldflags at build time by goreleaser.
// Falls back to "dev" for local builds; init() tries Go module info first.
var version = "dev"

func init() {
	if version != "dev" {
		return
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = strings.TrimPrefix(info.Main.Version, "v")
	}
}

var (
	storeNew                   = store.New
	storeNewForLocalStartup    = store.NewWithStartupContext
	storeDefaultConfig         = store.DefaultConfig
	newHTTPServer              = server.New
	listenLocalStartup         = server.ListenLocalStartup
	startHTTP                  = (*server.Server).Start
	serveGenerationInvalidated = (*server.Server).GenerationInvalidated
	serveGenerationError       = (*store.Store).GenerationError

	newMCPServer           = mcp.NewServer
	newMCPServerWithTools  = mcp.NewServerWithTools
	newMCPServerWithConfig = mcp.NewServerWithConfig
	resolveMCPTools        = mcp.ResolveTools
	serveMCP               = runMCPStdio

	// mcpStdioInput is the raw stdin source for the MCP stdio transport. It is
	// injectable for testing so tests can drive EOF-driven shutdown with an
	// os.Pipe instead of the real stdin. runMCPStdio wraps it in exactly one
	// eofShutdownReader; nothing else may read from it.
	mcpStdioInput io.Reader = os.Stdin

	// mcpStdioStopAutosync publishes cmdMCP's once-guarded autosync stop to
	// runMCPStdio so the graceful shutdown sequence releases the sync lease
	// when the parent closes the stdio pipe or SIGINT/SIGTERM arrives.
	// It is read once when runMCPStdio starts serving. The fixed serveMCP
	// signature leaves no other way to hand the stop closure over.
	mcpStdioStopAutosync = func() {}

	mcpStdioEOFCancelAfter = 5 * time.Second

	// listenMCPStdio runs the mcp-go stdio transport on the given streams.
	// Injectable for testing: mcp-go's StdioServer.Listen registers a
	// package-singleton stdio session, so tests keep it to a single real
	// invocation per test process.
	listenMCPStdio = func(ctx context.Context, server *mcpserver.MCPServer, stdin io.Reader, stdout io.Writer) error {
		return mcpserver.NewStdioServer(server).Listen(ctx, stdin, stdout)
	}

	// Sync-status inspection must not establish a project identity.
	detectProject = func(dir string) string {
		res := project.DetectProjectFullWithOptions(dir, project.DetectionOptions{InspectOnly: true})
		if res.Error != nil || res.Source == project.SourceUnboundGit {
			return ""
		}
		return res.Project
	}
	// detectProjectFull is injectable for commands that require unambiguous identity.
	detectProjectFull = project.DetectProjectFullWithOptions

	newTUIModel   = func(s *store.Store) tui.Model { return tui.New(s, version) }
	newTeaProgram = tea.NewProgram
	runTeaProgram = (*tea.Program).Run

	checkForUpdates         = versioncheck.CheckLatest
	migrateOrphanedDatabase = migrateOrphanedDB

	setupSupportedAgents                   = setup.SupportedAgents
	setupInstallAgent                      = setup.Install
	setupAddClaudeCodeAllowlist            = setup.AddClaudeCodeAllowlist
	setupAddClaudeCodeMemoryWriteAllowlist = setup.AddClaudeCodeMemoryWriteAllowlist
	setupEnsureMCPOnly                     = setup.EnsureMCPOnly
	setupSetClaudeWindowsNativePrompt      = setup.SetClaudeWindowsNativePrompt
	setupSetClaudeWindowsExtendedGuard     = setup.SetClaudeWindowsNativePromptWithExtendedGuard
	setupVerifyClaudeCodeSlim              = setup.VerifyClaudeCodeSlimCapability
	scanInputLine                          = fmt.Scanln

	storeSearch = func(s *store.Store, query string, opts store.SearchOptions) ([]store.SearchResult, error) {
		return s.Search(query, opts)
	}
	storeAddObservation    = func(s *store.Store, p store.AddObservationParams) (int64, error) { return s.AddObservation(p) }
	storeDeleteObservation = func(s *store.Store, id int64, hard bool) error { return s.DeleteObservation(id, hard) }
	storeDeleteSession     = func(s *store.Store, id string) error { return s.DeleteSession(id) }
	storeDeletePrompt      = func(s *store.Store, id int64) error { return s.DeletePrompt(id) }
	storeDeleteProject     = func(s *store.Store, name string, hard bool) (*store.DeleteProjectResult, error) {
		return s.DeleteProject(name, hard)
	}
	storePruneProject = func(s *store.Store, name string) (*store.PruneResult, error) { return s.PruneProject(name) }
	storeTimeline     = func(s *store.Store, observationID int64, before, after int) (*store.TimelineResult, error) {
		return s.Timeline(observationID, before, after)
	}
	storeFormatContext = func(s *store.Store, project, scope string) (string, error) { return s.FormatContext(project, scope) }
	storeStats         = func(s *store.Store) (*store.Stats, error) { return s.Stats() }
	storeStatsProject  = func(s *store.Store, project string) (*store.Stats, error) { return s.StatsProject(project) }
	storeExport        = func(s *store.Store) (*store.ExportData, error) { return s.Export() }
	storeExportProject = func(s *store.Store, project string) (*store.ExportData, error) { return s.ExportProject(project) }
	jsonMarshalIndent  = json.MarshalIndent
	runDiagnostics     = func(ctx context.Context, s *store.Store, project, check string) (diagnostic.Report, error) {
		runner := diagnostic.NewRunner()
		scope := diagnostic.Scope{Store: s, Project: project, Now: time.Now()}
		if strings.TrimSpace(check) != "" {
			return runner.RunOne(ctx, scope, check)
		}
		return runner.RunAll(ctx, scope)
	}
	buildRepairPlan = diagnostic.BuildRepairPlan

	syncStatus = func(sy *engramsync.Syncer) (localChunks int, remoteChunks int, pendingImport int, err error) {
		return sy.Status()
	}
	syncImport             = func(sy *engramsync.Syncer) (*engramsync.ImportResult, error) { return sy.Import() }
	syncImportWithProgress = func(sy *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
		return sy.ImportWithProgress(report)
	}
	syncExport = func(sy *engramsync.Syncer, createdBy, project string) (*engramsync.SyncResult, error) {
		return sy.Export(createdBy, project)
	}
	syncExportWithPrompts = func(sy *engramsync.Syncer, createdBy, project string) (*engramsync.SyncResult, error) {
		return sy.ExportWithOptions(createdBy, project, engramsync.GitExportOptions{IncludePrompts: true})
	}
	newCloudAutosyncManager = func(s *store.Store, _ any) cloudAutosyncManager {
		mgr := autosync.New(s, nil, autosync.DefaultConfig())
		return autosyncManagerAdapter{manager: mgr}
	}

	// newAutosyncManager is the injectable factory used by tryStartAutosync.
	// BR2-3: Returns startableAutosyncManager (not *autosync.Manager) so tests can
	// inject a deterministic fake — preventing racy wg.Add/wg.Wait interleaving.
	newAutosyncManager = func(s *store.Store, transport autosync.CloudTransport, cfg autosync.Config) startableAutosyncManager {
		return autosync.New(s, transport, cfg)
	}

	exitFunc = os.Exit

	notifySignals = signal.Notify
	stopSignals   = signal.Stop

	stdinScanner = func() *bufio.Scanner { return bufio.NewScanner(os.Stdin) }
	userHomeDir  = os.UserHomeDir

	// newObsidianExporter is injectable for testing.
	newObsidianExporter = obsidian.NewExporter

	// newObsidianWatcher is injectable for testing.
	newObsidianWatcher = obsidian.NewWatcher

	// agentRunnerFactory is injectable for testing. In production it delegates to
	// llm.NewRunner; tests substitute a fake to avoid real CLI invocations.
	agentRunnerFactory = defaultAgentRunnerFactory
)

// resolveCLIProject adapts the shared resolver for project-scoped CLI reads.
// Explicit and process-level values must already exist; cwd detection remains
// valid before a repository has written its first memory.
func resolveCLIProject(s *store.Store, explicit string, requireKnownOverrides bool) (string, error) {
	return resolveCLIProjectWithDetector(s, explicit, requireKnownOverrides, func(dir string) project.DetectionResult {
		return detectProjectFull(dir, project.DetectionOptions{HistoryLookup: s.ProjectHistory})
	})
}

func resolveCLIProjectScope(s *store.Store, explicit string, all, requireKnownOverrides bool) (string, error) {
	if all {
		if strings.TrimSpace(explicit) != "" {
			return "", fmt.Errorf("--all and --project cannot be used together")
		}
		resolved, err := project.Resolve(project.ResolutionOptions{Mode: project.ResolutionAll})
		return resolved.Project, err
	}
	return resolveCLIProject(s, explicit, requireKnownOverrides)
}

// parseNonNegativeIntFlag parses the value following a non-negative integer
// CLI flag. It writes a flag-naming error to stderr and exits 1 when the value
// is missing or malformed, reporting false so the caller returns before any
// store side effect.
func parseNonNegativeIntFlag(args []string, index int, flag string) (int, bool) {
	if index+1 >= len(args) {
		fmt.Fprintf(os.Stderr, "error: %s requires a value\n", flag)
		exitFunc(1)
		return 0, false
	}
	value, err := strconv.Atoi(args[index+1])
	if err != nil || value < 0 {
		fmt.Fprintf(os.Stderr, "error: %s must be a non-negative integer\n", flag)
		exitFunc(1)
		return 0, false
	}
	return value, true
}

func requiredProjectValue(args []string, index int) (string, error) {
	if index+1 >= len(args) {
		return "", fmt.Errorf("--project requires a non-empty value")
	}
	value := strings.TrimSpace(args[index+1])
	if value == "" || strings.HasPrefix(value, "-") {
		return "", fmt.Errorf("--project requires a non-empty value")
	}
	return value, nil
}

func resolveCLIProjectWithDetector(s *store.Store, explicit string, requireKnownOverrides bool, detect func(string) project.DetectionResult) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	result, err := project.Resolve(project.ResolutionOptions{
		Mode:                 project.ResolutionCurrent,
		Explicit:             explicit,
		Directory:            cwd,
		Detect:               detect,
		ProjectExists:        s.ProjectExists,
		RequireKnownExplicit: requireKnownOverrides && strings.TrimSpace(explicit) != "",
		RequireKnownProcess:  requireKnownOverrides,
	})
	if err != nil {
		return "", err
	}
	return result.Project, nil
}

type cloudSyncStatus struct {
	Phase               string
	LastError           string
	ConsecutiveFailures int
	BackoffUntil        *time.Time
	LastSyncAt          *time.Time
	ReasonCode          string
	ReasonMessage       string
}

type cloudAutosyncManager interface {
	Run(context.Context)
	NotifyDirty()
	Status() cloudSyncStatus
}

// startableAutosyncManager is the interface implemented by *autosync.Manager and used
// by tryStartAutosync. It combines autosyncStatusProvider with Run and Stop so that
// the factory variable newAutosyncManager can be stubbed in tests without spawning
// real goroutines — eliminating the racy wg.Add/wg.Wait interleaving.
// BR2-3: Using an interface return type (not *autosync.Manager) makes the factory
// injectable with deterministic fakes.
type startableAutosyncManager interface {
	autosyncStatusProvider // Status() autosync.Status
	Run(context.Context)
	Stop()
}

// autosyncStartHandshake is the optional capability that starts the autosync
// run loop through a startup handshake: Start launches Run in a goroutine and
// guarantees the manager signals readiness only once the run loop registered
// with its wait group, so a subsequent Stop cannot race the not-yet-scheduled
// goroutine when the stdio pipe closes immediately after startup (CodeRabbit
// PR #1189).
type autosyncStartHandshake interface {
	Start(context.Context)
}

type autosyncManagerAdapter struct {
	manager *autosync.Manager
}

func (a autosyncManagerAdapter) Run(ctx context.Context) {
	a.manager.Run(ctx)
}

// Start forwards to the wrapped manager's handshake start, satisfying the
// optional autosyncStartHandshake capability used by tryStartAutosync.
func (a autosyncManagerAdapter) Start(ctx context.Context) {
	a.manager.Start(ctx)
}

func (a autosyncManagerAdapter) NotifyDirty() {
	a.manager.NotifyDirty()
}

func (a autosyncManagerAdapter) Status() cloudSyncStatus {
	status := a.manager.Status()
	return cloudSyncStatus{
		Phase:               status.Phase,
		LastError:           status.LastError,
		ConsecutiveFailures: status.ConsecutiveFailures,
		BackoffUntil:        status.BackoffUntil,
		LastSyncAt:          status.LastSyncAt,
		ReasonCode:          status.ReasonCode,
		ReasonMessage:       status.ReasonMessage,
	}
}

// mutationTransportAdapter adapts remote.MutationTransport to autosync.CloudTransport.
// This bridges the type gap between packages without creating a circular import.
type mutationTransportAdapter struct {
	remote *remote.MutationTransport
}

func (a *mutationTransportAdapter) RegisterSessionAuthority(sessionID, ownerProject string) error {
	return a.remote.RegisterSessionAuthority(sessionID, ownerProject)
}

func (a *mutationTransportAdapter) ClaimPromptPair(sessionID, inboxID, syncID, ownerProject, promptProject string) error {
	return a.remote.ClaimPromptPair(sessionID, inboxID, syncID, ownerProject, promptProject)
}

func (a *mutationTransportAdapter) PushMutations(entries []autosync.MutationEntry) (*autosync.PushMutationsResult, error) {
	remoteEntries := make([]remote.MutationEntry, len(entries))
	for i, e := range entries {
		remoteEntries[i] = remote.MutationEntry{
			Project:   e.Project,
			Entity:    e.Entity,
			EntityKey: e.EntityKey,
			Op:        e.Op,
			Payload:   e.Payload,
		}
	}
	seqs, err := a.remote.PushMutations(remoteEntries)
	if err != nil {
		return nil, err
	}
	return &autosync.PushMutationsResult{AcceptedSeqs: seqs}, nil
}

func (a *mutationTransportAdapter) PullMutations(sinceSeq int64, limit int) (*autosync.PullMutationsResponse, error) {
	resp, err := a.remote.PullMutations(sinceSeq, limit)
	if err != nil {
		return nil, err
	}
	mutations := make([]autosync.PulledMutation, len(resp.Mutations))
	for i, m := range resp.Mutations {
		mutations[i] = autosync.PulledMutation{
			Seq:        m.Seq,
			Project:    m.Project,
			Entity:     m.Entity,
			EntityKey:  m.EntityKey,
			Op:         m.Op,
			Payload:    m.Payload,
			OccurredAt: m.OccurredAt,
		}
	}
	return &autosync.PullMutationsResponse{
		Mutations: mutations,
		HasMore:   resp.HasMore,
		LatestSeq: resp.LatestSeq,
	}, nil
}

type storeSyncStatusProvider struct {
	store          *store.Store
	defaultProject string
	cfg            store.Config
}

func (p storeSyncStatusProvider) Status(project string) server.SyncStatus {
	resolvedProject, _ := store.NormalizeProject(project)
	resolvedProject = strings.TrimSpace(resolvedProject)
	if resolvedProject == "" {
		resolvedProject, _ = store.NormalizeProject(p.defaultProject)
		resolvedProject = strings.TrimSpace(resolvedProject)
	}
	upgradeStage, upgradeCode, upgradeMessage := p.upgradeStatus(resolvedProject)
	enabled, disabledCode, disabledMessage := p.cloudSyncEnabled(resolvedProject)
	targetKey := cloudTargetKeyForProject(resolvedProject)
	if !enabled {
		if disabledCode == "cloud_not_configured" && resolvedProject != "" {
			enrolled, err := p.store.IsProjectEnrolled(resolvedProject)
			if err != nil {
				return server.SyncStatus{
					Enabled:              false,
					Phase:                store.SyncLifecycleIdle,
					ReasonCode:           "status_unavailable",
					ReasonMessage:        fmt.Sprintf("cloud enrollment status is unavailable: %v", err),
					UpgradeStage:         upgradeStage,
					UpgradeReasonCode:    upgradeCode,
					UpgradeReasonMessage: upgradeMessage,
				}
			}
			if !enrolled {
				return server.SyncStatus{
					Enabled:              false,
					Phase:                store.SyncLifecycleIdle,
					ReasonCode:           constants.ReasonBlockedUnenrolled,
					ReasonMessage:        fmt.Sprintf("project %q is not enrolled for cloud sync", resolvedProject),
					UpgradeStage:         upgradeStage,
					UpgradeReasonCode:    upgradeCode,
					UpgradeReasonMessage: upgradeMessage,
				}
			}
			state, err := p.store.GetSyncState(targetKey)
			if err == nil && hasMeaningfulSyncState(state) {
				status := syncStatusFromState(state)
				status.Enabled = true
				status.UpgradeStage = upgradeStage
				status.UpgradeReasonCode = upgradeCode
				status.UpgradeReasonMessage = upgradeMessage
				return status
			}
		}
		return server.SyncStatus{
			Enabled:              false,
			Phase:                store.SyncLifecycleIdle,
			ReasonCode:           disabledCode,
			ReasonMessage:        disabledMessage,
			UpgradeStage:         upgradeStage,
			UpgradeReasonCode:    upgradeCode,
			UpgradeReasonMessage: upgradeMessage,
		}
	}
	state, err := p.store.GetSyncState(targetKey)
	if err != nil {
		reason := "sync state is unavailable"
		lastErr := fmt.Sprintf("read sync state: %v", err)
		return server.SyncStatus{
			Enabled:              true,
			Phase:                store.SyncLifecycleDegraded,
			ReasonCode:           "status_unavailable",
			ReasonMessage:        reason,
			LastError:            lastErr,
			UpgradeStage:         upgradeStage,
			UpgradeReasonCode:    upgradeCode,
			UpgradeReasonMessage: upgradeMessage,
		}
	}
	status := syncStatusFromState(state)
	status.Enabled = true
	status.UpgradeStage = upgradeStage
	status.UpgradeReasonCode = upgradeCode
	status.UpgradeReasonMessage = upgradeMessage
	return status
}

func (p storeSyncStatusProvider) upgradeStatus(project string) (string, string, string) {
	project = strings.TrimSpace(project)
	if project == "" {
		return "", "", ""
	}
	state, err := p.store.GetCloudUpgradeState(project)
	if err != nil {
		return "", "upgrade_status_unavailable", fmt.Sprintf("cloud upgrade status is unavailable: %v", err)
	}
	if state == nil {
		return "", "", ""
	}
	return state.Stage, strings.TrimSpace(state.LastErrorCode), strings.TrimSpace(state.LastErrorMessage)
}

func (p storeSyncStatusProvider) cloudSyncEnabled(project string) (bool, string, string) {
	cc, err := resolveCloudRuntimeConfig(p.cfg)
	if err != nil {
		return false, "cloud_config_error", fmt.Sprintf("cloud config error: %v", err)
	}
	if cc == nil || strings.TrimSpace(cc.ServerURL) == "" {
		return false, "cloud_not_configured", "cloud sync is not configured"
	}
	if _, err := cloudconfig.ValidateServerURL(cc.ServerURL); err != nil {
		return false, "cloud_config_error", fmt.Sprintf("cloud config error: invalid cloud runtime server URL: %v", err)
	}
	if strings.TrimSpace(project) == "" {
		return false, "project_required", "cloud sync status requires an explicit project scope"
	}
	enrolled, err := p.store.IsProjectEnrolled(project)
	if err != nil {
		return false, "status_unavailable", fmt.Sprintf("cloud enrollment status is unavailable: %v", err)
	}
	if !enrolled {
		return false, constants.ReasonBlockedUnenrolled, fmt.Sprintf("project %q is not enrolled for cloud sync", project)
	}
	return true, "", ""
}

func syncStatusFromState(state *store.SyncState) server.SyncStatus {
	var lastSyncAt *time.Time
	if state != nil {
		lastSyncAt = parseSyncStateTimestamp(derefString(state.LastSuccessAt))
	}
	return server.SyncStatus{
		Phase:               state.Lifecycle,
		LastError:           derefString(state.LastError),
		ConsecutiveFailures: state.ConsecutiveFailures,
		BackoffUntil:        parseRFC3339Ptr(state.BackoffUntil),
		LastSyncAt:          lastSyncAt,
		ReasonCode:          derefString(state.ReasonCode),
		ReasonMessage:       derefString(state.ReasonMessage),
	}
}

func hasMeaningfulSyncState(state *store.SyncState) bool {
	if state == nil {
		return false
	}
	if state.Lifecycle != "" && state.Lifecycle != store.SyncLifecycleIdle {
		return true
	}
	if state.LastEnqueuedSeq > 0 || state.LastAckedSeq > 0 || state.LastPulledSeq > 0 {
		return true
	}
	if state.ConsecutiveFailures > 0 {
		return true
	}
	if state.BackoffUntil != nil || state.LeaseOwner != nil || state.LeaseUntil != nil {
		return true
	}
	if state.ReasonCode != nil || state.ReasonMessage != nil || state.LastError != nil {
		return true
	}
	return false
}

func parseSyncStateTimestamp(value string) *time.Time {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return &parsed
	}
	if parsed, err := time.ParseInLocation("2006-01-02 15:04:05", trimmed, time.UTC); err == nil {
		return &parsed
	}
	return nil
}

func parseRFC3339Ptr(value *string) *time.Time {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, *value)
	if err != nil {
		return nil
	}
	return &parsed
}

func derefString(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

func envBool(key string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func resolveCloudRuntimeConfig(cfg store.Config) (*cloudconfig.Config, error) {
	cc, err := cloudconfig.Load(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("read cloud config: %w", err)
	}
	cc = cloudconfig.ApplyServerOverride(cc)
	cc.Token, _ = cloudconfig.EffectiveToken(cfg.DataDir)
	return cc, nil
}

func preflightCloudSync(s *store.Store, cfg store.Config, project string, mutateState bool) (*cloudconfig.Config, error) {
	project = strings.TrimSpace(project)
	if project != "" {
		project, _ = store.NormalizeProject(project)
	}
	targetKey := cloudTargetKeyForProject(project)

	cc, err := resolveCloudRuntimeConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("cloud sync config error: %w", err)
	}
	hasServer := strings.TrimSpace(cc.ServerURL) != ""
	if !hasServer {
		message := "cloud server is missing: configure server URL with `engram cloud config --server <url>`"
		if mutateState {
			_ = s.MarkSyncBlocked(targetKey, constants.ReasonCloudConfigError, message)
		}
		return nil, fmt.Errorf("cloud sync %s: %s", constants.ReasonCloudConfigError, message)
	}
	if _, err := cloudconfig.ValidateServerURL(cc.ServerURL); err != nil {
		message := fmt.Sprintf("invalid cloud runtime server URL: %v", err)
		if mutateState {
			_ = s.MarkSyncBlocked(targetKey, constants.ReasonCloudConfigError, message)
		}
		return nil, fmt.Errorf("cloud sync %s: %s", constants.ReasonCloudConfigError, message)
	}
	if project != "" {
		enrolled, err := s.IsProjectEnrolled(project)
		if err != nil {
			return nil, fmt.Errorf("cloud sync enrollment check: %w", err)
		}
		if !enrolled {
			message := fmt.Sprintf("project %q is not enrolled for cloud sync", project)
			if mutateState {
				_ = s.MarkSyncBlocked(targetKey, constants.ReasonBlockedUnenrolled, message)
			}
			return nil, fmt.Errorf("cloud sync blocked_unenrolled: %s", message)
		}
		if err := preflightCloudSyncLegacyMutations(s, project, targetKey, mutateState); err != nil {
			return nil, err
		}
	}
	return cc, nil
}

func preflightCloudSyncLegacyMutations(s *store.Store, project, targetKey string, mutateState bool) error {
	report, err := s.DiagnoseCloudUpgradeLegacyMutations(project)
	if err != nil {
		return fmt.Errorf("cloud sync legacy mutation preflight: %w", err)
	}
	if report.BlockedCount == 0 && report.RepairableCount == 0 {
		return nil
	}

	reasonCode := store.UpgradeReasonRepairableLegacyMutationPayload
	message := fmt.Sprintf(
		"legacy mutation payloads require repair before cloud sync for project %q: run `engram cloud upgrade doctor --project %s` then `engram cloud upgrade repair --project %s --apply`",
		project, project, project,
	)
	if report.BlockedCount > 0 {
		reasonCode = store.UpgradeReasonBlockedLegacyMutationManual
		first := firstBlockedLegacyMutationFinding(report)
		message = fmt.Sprintf(
			"legacy mutation payloads require manual action before cloud sync for project %q (seq=%d entity=%s op=%s): %s; inspect with `engram cloud upgrade doctor --project %s` and run `engram cloud upgrade repair --project %s --apply` for deterministic repairs",
			project, first.Seq, first.Entity, first.Op, first.Message, project, project,
		)
	}
	if mutateState {
		_ = s.MarkSyncBlocked(targetKey, reasonCode, message)
	}
	return fmt.Errorf("cloud sync %s: %s", reasonCode, message)
}

func firstBlockedLegacyMutationFinding(report store.CloudUpgradeLegacyMutationReport) store.CloudUpgradeLegacyMutationFinding {
	for _, finding := range report.Findings {
		if !finding.Repairable {
			return finding
		}
	}
	if len(report.Findings) > 0 {
		return report.Findings[0]
	}
	return store.CloudUpgradeLegacyMutationFinding{}
}

func cloudTargetKeyForProject(project string) string {
	project = strings.TrimSpace(project)
	if project == "" {
		return constants.TargetKeyCloud
	}
	project, _ = store.NormalizeProject(project)
	if strings.TrimSpace(project) == "" {
		return constants.TargetKeyCloud
	}
	return fmt.Sprintf("%s:%s", constants.TargetKeyCloud, project)
}

func markCloudSyncFailure(s *store.Store, targetKey string, syncErr error) {
	if syncErr == nil {
		return
	}
	message := cloudSyncFailureMessage(syncguidance.ProjectFromTargetKey(targetKey), syncErr)
	var statusErr *remote.HTTPStatusError
	if errors.As(syncErr, &statusErr) {
		switch {
		case statusErr.IsAuthFailure():
			_ = s.MarkSyncAuthRequired(targetKey, message)
			return
		case statusErr.IsPolicyFailure():
			_ = s.MarkSyncBlocked(targetKey, constants.ReasonPolicyForbidden, message)
			return
		}
	}
	_ = s.MarkSyncFailure(targetKey, message, time.Now().UTC().Add(30*time.Second))
}

func cloudSyncFailureMessage(project string, syncErr error) string {
	if syncErr == nil {
		return ""
	}
	return syncguidance.AppendGuidance(syncErr.Error(), project, syncErr)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-copy" {
		if code := runMigrateCopy(os.Args[2:], os.Stdout, os.Stderr); code != 0 {
			exitFunc(code)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "compatibility" {
		if code := runCompatibility(os.Args[2:], os.Stdout, os.Stderr); code != 0 {
			exitFunc(code)
		}
		return
	}
	if len(os.Args) < 2 {
		printUsage()
		exitFunc(1)
	}
	// Self-tests must run before update checks, configuration resolution, orphan
	// migration, and autosync setup so released binaries cannot touch user data.
	if strings.EqualFold(strings.TrimSpace(os.Args[1]), "test") {
		if code := cmdTest(os.Args[2:]); code != testExitSuccess {
			exitFunc(code)
		}
		return
	}

	// Help for backup commands must not resolve configuration or open a store.
	if os.Args[1] == "export" || os.Args[1] == "import" {
		for _, arg := range os.Args[2:] {
			if arg != "--help" {
				continue
			}
			if os.Args[1] == "export" {
				fmt.Println("Usage: engram export [file.json] [--project NAME | --all]\n\nOptions:\n  --project NAME  Export one project (default: current project)\n  --all           Export every project\n  --help          Show this help")
			} else {
				fmt.Println("Usage: engram import <file.json>\n\nOptions:\n  --help          Show this help")
			}
			return
		}
	}

	if os.Args[1] == "serve-background" {
		if err := cmdServeBackground(os.Args[2:]); err != nil {
			fatal(err)
		}
		return
	}

	// Reject Git-only prompt options before startup can touch local or remote state.
	if os.Args[1] == "sync" {
		if err := validateSyncPromptPrivacy(os.Args[2:], envBool("ENGRAM_CLOUD_SYNC")); err != nil {
			fatal(err)
			return
		}
	}

	// Reject unsupported export limits before any startup side effects.
	if os.Args[1] == "obsidian-export" {
		if err := validateObsidianExportLimit(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %s\n", err)
			exitFunc(1)
			return
		}
	}

	// MCP-only setup does not need database configuration or startup maintenance.
	if os.Args[1] == "setup" && slices.Contains(os.Args[2:], "--mcp-only") {
		cmdSetup(store.Config{})
		return
	}

	if shouldCheckForUpdates(os.Args[1:]) {
		printUpdateCheckResult(checkForUpdates(version))
	}
	if handleConfigFreeCommand(os.Args[1:]) {
		return
	}

	if os.Args[1] == "serve" {
		if _, err := validateSessionOwned(os.Args[2:]); err != nil {
			fatal(err)
			return
		}
	}
	cfg, cfgErr := storeDefaultConfig()
	if cfgErr != nil {
		// Fallback: try to resolve home directory from environment variables
		// that os.UserHomeDir() might have missed (e.g. MCP subprocesses on
		// Windows where %USERPROFILE% is not propagated).
		if home := resolveHomeFallback(); home != "" {
			log.Printf("[engram] UserHomeDir failed, using fallback: %s", home)
			cfg = store.FallbackConfig(filepath.Join(home, ".engram"))
		} else {
			fatal(cfgErr)
		}
	}

	// Allow overriding data dir via env. Blank values retain the resolved default.
	if dir := os.Getenv("ENGRAM_DATA_DIR"); strings.TrimSpace(dir) != "" {
		cfg.DataDir = dir
	}

	if os.Args[1] == "instance-id" {
		id, err := store.EnsureInstanceID(cfg.DataDir)
		if err != nil {
			fatal(err)
			return
		}
		fmt.Println(id)
		return
	}

	if os.Args[1] == "doctor" && len(os.Args) > 2 && os.Args[2] == "host-session" {
		cmdDoctorHostSession(cfg, os.Args[3:])
		return
	}

	if usesLocalSQLite(os.Args[1:]) {
		release, err := prepareSQLiteTemp(cfg.DataDir)
		if err != nil {
			fatal(err)
			return
		}
		defer release()
	}

	// Migrate orphaned databases that ended up in wrong locations
	// (e.g. drive root on Windows due to previous bug).
	owned, _ := validateSessionOwned(os.Args[2:])
	if os.Args[1] != "serve" || !owned {
		migrateOrphanedDatabase(cfg.DataDir)
	}

	if len(os.Args) > 2 && (os.Args[2] == "--help" || os.Args[2] == "-h") {
		if help := commandHelp(os.Args[1]); help != "" {
			fmt.Print(help)
			return
		}
	}

	switch os.Args[1] {
	case "serve":
		if err := cmdServe(cfg); err != nil {
			fatal(err)
		}
	case "run":
		if err := cmdRun(cfg, os.Args[2:]); err != nil {
			fatal(err)
		}
	case "ps":
		if err := cmdPs(cfg, os.Args[2:]); err != nil {
			fatal(err)
		}
	case "stop":
		if err := cmdStop(cfg, os.Args[2:]); err != nil {
			fatal(err)
		}
	case "logs":
		if err := cmdLogs(cfg, os.Args[2:]); err != nil {
			fatal(err)
		}
	case "restart":
		if err := cmdRestart(cfg, os.Args[2:]); err != nil {
			fatal(err)
		}
	case "mcp":
		cmdMCP(cfg)
	case "tui":
		cmdTUI(cfg)
	case "search":
		cmdSearch(cfg)
	case "save":
		cmdSave(cfg)
	case "delete":
		cmdDelete(cfg)
	case "timeline":
		cmdTimeline(cfg)
	case "get":
		cmdGet(cfg)
	case "update":
		cmdUpdate(cfg)
	case "list":
		cmdList(cfg)
	case "pin":
		cmdPin(cfg)
	case "unpin":
		cmdUnpin(cfg)
	case "review":
		cmdReview(cfg)
	case "conflicts":
		cmdConflicts(cfg)
	case "doctor":
		cmdDoctor(cfg)
	case "context":
		cmdContext(cfg)
	case "stats":
		cmdStats(cfg)
	case "export":
		if _, err := cmdExport(cfg); err != nil {
			fatal(err)
		}
	case "import":
		cmdImport(cfg)
	case "sync":
		cmdSync(cfg)
	case "cloud":
		cmdCloud(cfg)
	case "obsidian-export":
		cmdObsidianExport(cfg)
	case "projects":
		cmdProjects(cfg)
	case "setup":
		cmdSetup(cfg)
	case "protocol-mode":
		cmdProtocolMode(cfg)
	case "version", "--version", "-v":
		fmt.Printf("engram %s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		printUsage()
		exitFunc(1)
	}
}

func shouldCheckForUpdates(args []string) bool {
	if len(args) == 0 {
		return false
	}
	command := strings.ToLower(strings.TrimSpace(args[0]))
	switch command {
	case "mcp", "serve", "run", "ps", "stop", "logs", "restart", "protocol-mode", "tui", "doctor", "version", "--version", "-v", "help", "--help", "-h", "init", "hook":
		return false
	case "cloud":
		return len(args) < 2 || strings.ToLower(strings.TrimSpace(args[1])) != "serve"
	}
	return true
}

func handleConfigFreeCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "version", "--version", "-v":
		fmt.Printf("engram %s\n", version)
		return true
	case "help", "--help", "-h":
		printUsage()
		return true
	case "cloud":
		if len(args) >= 2 {
			subcommand := strings.ToLower(strings.TrimSpace(args[1]))
			if subcommand == "--help" || subcommand == "-h" || subcommand == "help" {
				cmdCloud(store.Config{})
				return true
			}
		}
	case "init":
		cmdInit()
		return true
	case "hook":
		cmdHook(args[1:])
		return true
	}
	return false
}

func printUpdateCheckResult(result versioncheck.CheckResult) {
	if result.Status != versioncheck.StatusUpToDate && result.Message != "" {
		fmt.Fprintln(os.Stderr, result.Message)
		fmt.Fprintln(os.Stderr)
	}
}

// ─── Commands ────────────────────────────────────────────────────────────────

func cmdServe(cfg store.Config) error {
	options, err := resolveServeOptions(os.Args[2:])
	if err != nil {
		return err
	}
	return serveWith(cfg, options)
}

var localServeTraceEpoch = time.Now()

// serveWith is the shared serving body behind `engram serve` and `engram run`
// (foreground mode). It owns the store, server, autosync, and signal loop.
func serveWith(cfg store.Config, options serveOptions) error {
	var err error
	var ownedListener net.Listener
	if options.sessionOwned {
		ownedListener, err = inheritedOwnedListener()
		if err != nil {
			return err
		}
		if ownedListener != nil {
			defer func() { _ = ownedListener.Close() }()
		}
	}
	readyFile, readyToken := os.Getenv("ENGRAM_RUN_READY_FILE"), os.Getenv("ENGRAM_RUN_READY_TOKEN")
	detachedDaemon := readyFile != "" && readyToken != ""
	var startup *server.LocalStartup
	var trace *store.StartupTrace
	if !options.sessionOwned && options.socketPath == "" && options.port > 0 && !detachedDaemon {
		if os.Getenv("ENGRAM_STARTUP_PHASES") == "1" {
			trace = store.NewStartupTrace(os.Stderr, localServeTraceEpoch)
		}
		// An already occupied port still takes the normal bind path, which
		// uses the validated store identity to classify its current owner.
		trace.Mark("early-bind")
		startup, _ = listenLocalStartup(options.port)
		trace.Mark("early-bind-attempted")
		if startup != nil {
			defer startup.Close()
		} else {
			trace.Mark("early-bind-unavailable")
		}
	}

	// Owned EOF cancels startup lock waits as well as serving. Construction
	// stays synchronous so cleanup cannot race abandoned live store work.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var parentEOF <-chan struct{}
	var s *store.Store
	if options.sessionOwned {
		parentEOF = watchOwnedParent(os.Stdin, cancel)
		if ownedListener != nil {
			cfg.DataDir = filepath.Clean(cfg.DataDir)
			if err := store.ValidateDataDirectory(cfg.DataDir); err != nil {
				return err
			}
			if err := retainOwnedStoreLease(ctx, cfg.DataDir); err != nil {
				if errors.Is(err, context.Canceled) {
					return nil
				}
				return err
			}
		}
		s, err = store.NewWithContext(ctx, cfg)
	} else if startup != nil {
		trace.Mark("store-open")
		s, err = storeNewForLocalStartup(trace.Context(startup.Context()), cfg)
		if cause := context.Cause(startup.Context()); cause != nil {
			if s != nil {
				_ = s.Close()
			}
			return fmt.Errorf("engram server stopped during initialization: %w", cause)
		}
	} else {
		s, err = storeNew(cfg)
	}
	if err != nil {
		if options.sessionOwned && errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	defer s.Close()
	if options.sessionOwned && ctx.Err() != nil {
		return nil
	}

	srv := newHTTPServer(s, options.port)
	if startup != nil {
		srv.UseLocalStartup(startup)
	}
	if options.sessionOwned {
		srv.SetSessionOwnedToken(os.Getenv("ENGRAM_TOKEN"))
		if ownedListener != nil {
			srv.UseSessionOwnedListener(ownedListener)
		}
		srv.SetOnReady(func(addr net.Addr) error {
			select {
			case <-parentEOF:
				return fmt.Errorf("session-owned parent closed before readiness")
			default:
			}
			return emitOwnedReadiness(addr, s.InstanceID(), ownedListener != nil)
		})
	}
	// Daemon child mode (`engram run -d`): publish the pidfile and the parent
	// handshake record once the listener is bound; errors abort serving so a
	// half-started daemon never reports success. The start token is also
	// reported on /health so pidfile owners can confirm this daemon's
	// identity before signaling its pid.
	if detachedDaemon && !options.sessionOwned {
		dataDir := cfg.DataDir
		srv.SetDaemonToken(readyToken)
		srv.SetOnReady(func(addr net.Addr) error {
			return writeRunReadiness(dataDir, readyFile, readyToken, addr)
		})
	}
	srv.SetSocketPath(options.socketPath)
	srv.SetVersion(version)

	// Wire the semantic runner factory and prompt builder for POST /conflicts/scan.
	// Both live in cmd/engram so internal/server avoids a direct dependency on internal/llm.
	srv.SetRunnerFactory(agentRunnerFactory)
	srv.SetPromptBuilder(func(a, b store.ObservationSnippet) string {
		return llmBuildPrompt(a, b)
	})

	// Try to start autosync (opt-in via ENGRAM_CLOUD_AUTOSYNC=1).
	// BW7: tryStartAutosync returns (status provider, stop func) so the signal
	// handler can call mgrStop() before os.Exit, giving the manager time to
	// release its sync lease.
	fallback := storeSyncStatusProvider{store: s, defaultProject: resolveServeSyncStatusProject(), cfg: cfg}
	mgr, mgrStop := tryStartAutosync(ctx, s, cfg)
	if mgr != nil {
		srv.SetSyncStatus(&autosyncStatusAdapter{mgr: mgr, fallback: fallback})
	} else {
		srv.SetSyncStatus(fallback)
	}

	// The process owner handles notification, never the request goroutine.
	// All exit paths stop background work before closing the store.
	stopBackground := func() {
		cancel()
		if mgrStop != nil {
			mgrStop()
			mgrStop = nil
		}
	}
	defer func() {
		stopBackground()
		_ = srv.Close()
	}()
	sigCh := make(chan os.Signal, 1)
	notifySignals(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals(sigCh)
	serveResult := make(chan error, 1)
	trace.Mark("http-dispatch")
	go func() { serveResult <- startHTTP(srv) }()
	var terminal, serveErr error
	select {
	case <-serveGenerationInvalidated(srv):
		terminal = store.ErrDatabaseGenerationChanged
	case <-parentEOF:
		log.Println("[engram] session owner disconnected; shutting down...")
	case <-sigCh:
		log.Println("[engram] shutting down...")
	case serveErr = <-serveResult:
		// Preserve the serving result while sharing cleanup and the late generation check.
	}
	stopBackground()
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()
	_ = srv.Shutdown(drainCtx) // expiry forces active connections closed
	// Forced connection closure does not join handlers: the store may already be
	// sticky-invalidated before middleware can notify us. Read only that observed
	// state, without probing the filesystem or waiting for a handler to return.
	if errors.Is(serveGenerationError(s), store.ErrDatabaseGenerationChanged) {
		terminal = store.ErrDatabaseGenerationChanged
	}
	// Also preserve notifications that arrived during background cleanup or draining.
	if terminal == nil {
		select {
		case <-serveGenerationInvalidated(srv):
			terminal = store.ErrDatabaseGenerationChanged
		default:
		}
	}
	if terminal != nil {
		log.Println("[engram] database generation changed; stopping server; restart Engram")
	}
	if terminal != nil {
		return terminal
	}
	return serveErr
}

type serveOptions struct {
	sessionOwned bool
	port         int
	socketPath   string
}

func resolveServeOptions(args []string) (serveOptions, error) {
	owned, err := validateSessionOwned(args)
	if err != nil {
		return serveOptions{}, err
	}
	if owned {
		return serveOptions{sessionOwned: true, port: 0}, nil
	}
	options := serveOptions{port: 7437, socketPath: strings.TrimSpace(os.Getenv("ENGRAM_SOCKET"))}
	portExplicit := false
	if p := strings.TrimSpace(os.Getenv("ENGRAM_PORT")); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err == nil && n > 0 {
			options.port = int(n)
			portExplicit = true
		}
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--socket":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return serveOptions{}, fmt.Errorf("--socket requires a path")
			}
			i++
			options.socketPath = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--socket="):
			options.socketPath = strings.TrimSpace(strings.TrimPrefix(arg, "--socket="))
			if options.socketPath == "" {
				return serveOptions{}, fmt.Errorf("--socket requires a path")
			}
		default:
			if n, err := strconv.Atoi(arg); err == nil {
				options.port = n
				portExplicit = true
			} else {
				return serveOptions{}, fmt.Errorf("unknown serve argument: %s", arg)
			}
		}
	}

	if options.socketPath != "" && portExplicit {
		return serveOptions{}, fmt.Errorf("socket transport cannot be combined with an explicit TCP port")
	}
	return options, nil
}

func resolveServeSyncStatusProject() string {
	projectName, ok := project.ProcessOverride("")
	if !ok {
		if cwd, err := os.Getwd(); err == nil {
			projectName = detectProject(cwd)
		}
	}
	projectName, _ = store.NormalizeProject(projectName)
	return strings.TrimSpace(projectName)
}

// tryStartAutosync starts the autosync Manager if ENGRAM_CLOUD_AUTOSYNC=1 and
// both ENGRAM_CLOUD_TOKEN and ENGRAM_CLOUD_SERVER are present.
// REQ-210: only exact "1" is accepted. REQ-211: missing token/server → log+skip.
// Never fatal — autosync is optional.
// BW7: Returns (status provider, stop func) so the caller can invoke stop
// before os.Exit to ensure the Manager releases its sync lease.
func tryStartAutosync(ctx context.Context, s *store.Store, cfg store.Config) (autosyncStatusProvider, func()) {
	// REQ-210: opt-in requires exact "1".
	if strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_AUTOSYNC")) != "1" {
		return nil, nil
	}

	cc, err := resolveCloudRuntimeConfig(cfg)
	if err != nil {
		log.Printf("[autosync] ERROR: cannot read cloud config: %v", err)
		return nil, nil
	}

	token := strings.TrimSpace(cc.Token)
	serverURL := strings.TrimSpace(cc.ServerURL)

	// REQ-211: token required. The token is resolved from cloud.json first and
	// overridden by ENGRAM_CLOUD_TOKEN when set, so both sources are tried.
	// On Windows (Task Scheduler), the env var is often absent — the file path
	// is the expected source (issue #421).
	if token == "" {
		log.Printf("[autosync] ERROR: cloud token is not configured (set ENGRAM_CLOUD_TOKEN or store token in cloud.json via `engram cloud config`); autosync disabled")
		return nil, nil
	}
	// REQ-211: server URL required. Resolved from cloud.json or ENGRAM_CLOUD_SERVER.
	if serverURL == "" {
		log.Printf("[autosync] ERROR: cloud server URL is not configured (set ENGRAM_CLOUD_SERVER or run `engram cloud config --server <url>`); autosync disabled")
		return nil, nil
	}

	remoteMT, err := remote.NewMutationTransport(serverURL, token)
	if err != nil {
		log.Printf("[autosync] ERROR: invalid server URL %q: %v; autosync disabled", serverURL, err)
		return nil, nil
	}
	transport := &mutationTransportAdapter{remote: remoteMT}
	mgrCfg := autosync.DefaultConfig()
	// BR2-3: Call newAutosyncManager (injectable) instead of autosync.New directly,
	// so tests can stub the factory and avoid real goroutine/network side effects.
	mgr := newAutosyncManager(s, transport, mgrCfg)

	// Startup handshake (CodeRabbit PR #1189): when the manager supports the
	// Start handshake, launch through it so Stop always waits until the run
	// loop registered with its wait group — an immediate-EOF shutdown can
	// otherwise return before the goroutine is even scheduled. Deterministic
	// test fakes without Start keep the plain goroutine launch.
	if starter, ok := mgr.(autosyncStartHandshake); ok {
		starter.Start(ctx)
	} else {
		go mgr.Run(ctx)
	}
	log.Printf("[autosync] started (server=%s)", serverURL)
	return mgr, mgr.Stop
}

func cmdMCP(cfg store.Config) {
	// On Windows, arrange parent-owned process lifetime before opening any
	// resources. Setup is best-effort to preserve existing MCP startup behavior
	// when parent wrappers, nested jobs, or process permissions reject it.
	if err := retainMCPProcessUntilParentExit(); err != nil {
		log.Printf("[mcp] WARNING: parent-lifetime job setup unavailable: %v", err)
	}

	toolsFilter := ""
	// The --project flag below is the explicit process argument of the shared
	// override rule; project.ProcessOverride supplies the ENGRAM_PROJECT step.
	projectOverride, _ := project.ProcessOverride("")
	for i := 2; i < len(os.Args); i++ {
		if strings.HasPrefix(os.Args[i], "--tools=") {
			toolsFilter = strings.TrimPrefix(os.Args[i], "--tools=")
		} else if os.Args[i] == "--tools" && i+1 < len(os.Args) {
			toolsFilter = os.Args[i+1]
			i++
		} else if strings.HasPrefix(os.Args[i], "--project=") {
			projectOverride = strings.TrimSpace(strings.TrimPrefix(os.Args[i], "--project="))
			if projectOverride == "" {
				fatal(fmt.Errorf("--project requires a value"))
			}
		} else if os.Args[i] == "--project" {
			if i+1 >= len(os.Args) {
				fatal(fmt.Errorf("--project requires a value"))
			}
			projectOverride = strings.TrimSpace(os.Args[i+1])
			if projectOverride == "" {
				fatal(fmt.Errorf("--project requires a value"))
			}
			i++
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	// Match `engram serve` autosync startup semantics for stdio MCP agents.
	// Autosync remains opt-in via ENGRAM_CLOUD_AUTOSYNC=1 and never makes MCP
	// startup fatal when cloud config is missing or invalid.
	ctx, cancel := context.WithCancel(context.Background())
	_, mgrStop := tryStartAutosync(ctx, s, cfg)
	// stopAutosync is invoked concurrently: cmdMCP's deferred call runs on the
	// main goroutine while the stdio EOF unwind hook may call it from the
	// MCP reader goroutine. sync.Once provides the required synchronization.
	var stopAutosyncOnce sync.Once
	stopAutosync := func() {
		stopAutosyncOnce.Do(func() {
			cancel()
			if mgrStop != nil {
				mgrStop()
			}
		})
	}
	defer stopAutosync()

	mcpCfg := mcp.MCPConfig{DefaultProject: projectOverride, Version: version}
	// Setup uses agent. A host-wide core selection also covers its plugin hooks.
	if os.Getenv("ENGRAM_PROFILE") == "core" && (toolsFilter == "" || toolsFilter == "agent") {
		toolsFilter = "core"
	}
	allowlist := resolveMCPTools(toolsFilter)
	mcpSrv := newMCPServerWithConfig(s, mcpCfg, allowlist)

	// Publish the once-guarded autosync stop to the stdio transport so an
	// EOF- or signal-initiated unwind (issue #886) releases the sync lease
	// before Listen returns.
	mcpStdioStopAutosync = stopAutosync

	if err := serveMCP(mcpSrv); err != nil {
		stopAutosync()
		fatal(err)
	}
}

// runMCPStdio serves server over stdio with engram-owned lifecycle handling.
// It replaces mcp-go's ServeStdio (issue #886): when the parent closes its
// end of the stdio pipe, EOF surfaces through eofShutdownReader, which starts
// a bounded cancellation deadline while mcp-go drains queued tool calls. SIGINT and
// SIGTERM still cancel the transport context. A signal-initiated shutdown
// makes the transport return context.Canceled, which is translated to nil so
// cmdMCP exits cleanly via its own defers instead of fatal.
func runMCPStdio(server *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eofCancelTimer := time.AfterFunc(time.Hour, cancel)
	eofCancelTimer.Stop()
	var eofCancelOnce sync.Once
	scheduleEOFCancel := func() {
		eofCancelOnce.Do(func() { eofCancelTimer.Reset(mcpStdioEOFCancelAfter) })
	}
	defer eofCancelTimer.Stop()

	// shutdown is the graceful sequence shared by the signal watcher and the
	// return path; once-guarded so either trigger runs it exactly once.
	var stopAutosyncOnce sync.Once
	stopAutosync := func() {
		stopAutosyncOnce.Do(mcpStdioStopAutosync)
	}
	defer stopAutosync()

	// shutdownTransport is reserved for signal handling. EOF must reach
	// Listen with ctx still active so its worker queue drains normally.
	var shutdownTransportOnce sync.Once
	shutdownTransport := func() {
		shutdownTransportOnce.Do(func() {
			cancel()
			stopAutosync()
		})
	}

	// Graceful shutdown on SIGINT/SIGTERM (mirrors cmdServe).
	sigCh := make(chan os.Signal, 1)
	notifySignals(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals(sigCh)
	done := make(chan struct{})
	watcherDone := make(chan struct{})
	defer func() {
		close(done)
		// Closing done requests exit; join the watcher before returning so
		// neither shutdown nor test cleanup can outlive its lifecycle owner.
		<-watcherDone
	}()
	go func() {
		defer close(watcherDone)
		select {
		case <-sigCh:
			log.Println("[engram] shutting down...")
			shutdownTransport()
		case <-done:
		}
	}()

	err := listenMCPStdio(ctx, server, &eofShutdownReader{inner: mcpStdioInput, onUnwind: scheduleEOFCancel}, os.Stdout)
	if errors.Is(err, context.Canceled) {
		// Signal-initiated shutdown is graceful: exit cleanly instead of fatal.
		return nil
	}
	return err
}

// eofShutdownReader is the single reader between the MCP stdio transport and
// the process stdin: the SDK's bufio.Reader sits on top of it, so no second
// raw reader ever touches the stream. Bytes pass through untouched; when the
// underlying stream reports EOF or a read error — the parent closed its end
// of the pipe — it starts a bounded cancellation deadline while mcp-go drains
// queued tool calls before Listen unwinds. A read that returns data together
// with io.EOF is special: the EOF is retained (pendingEOF) and the graceful
// sequence runs only when that retained EOF is surfaced on a later zero-byte
// read, after bufio has served the final buffered request. onUnwind must be
// once-guarded because bufio may issue further reads after the stream has ended.
type eofShutdownReader struct {
	inner      io.Reader
	onUnwind   func()
	pendingEOF bool
}

func (r *eofShutdownReader) Read(p []byte) (int, error) {
	if r.pendingEOF {
		// The retained EOF is all that is left: the transport consumed the
		// buffered bytes, so it is safe to unwind and surface the real
		// end of stream. pendingEOF stays set — EOF is sticky, and onUnwind
		// is once-guarded by the caller.
		r.onUnwind()
		return 0, io.EOF
	}
	n, err := r.inner.Read(p)
	switch {
	case err == io.EOF && n > 0:
		// Data arrived together with EOF. Returning the EOF now would let a
		// cancelled context abandon the final buffered request inside mcp-go
		// (readNextLine/processMessage), and bufio would cache the EOF so
		// this wrapper would never be called again — the shutdown would race
		// the last request. Retaining the EOF and returning nil forces bufio
		// to call back once its buffer drains; that next call surfaces the
		// retained EOF and unwinds.
		r.pendingEOF = true
		return n, nil
	case err != nil:
		// Immediate EOF (n == 0) or a real read error: unwind before the
		// transport sees it.
		r.onUnwind()
		return n, err
	default:
		return n, err
	}
}

func cmdTUI(cfg store.Config) {
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	model := newTUIModel(s)
	p := newTeaProgram(model)
	if _, err := runTeaProgram(p); err != nil {
		fatal(err)
	}
}

func cmdSearch(cfg store.Config) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: engram search <query> [--type TYPE] [--project PROJECT|--all] [--scope SCOPE] [--org ORG] [--limit N] [--match all|any] [--full] [--json]")
		exitFunc(1)
	}

	// Collect the query (everything that's not a flag)
	var queryParts []string
	opts := store.SearchOptions{Limit: 10}
	allProjects, full, asJSON := false, false, false

	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--type":
			if i+1 < len(os.Args) {
				opts.Type = os.Args[i+1]
				i++
			}
		case "--project":
			if i+1 < len(os.Args) {
				opts.Project = os.Args[i+1]
				i++
			}
		case "--all":
			allProjects = true
		case "--limit":
			value, ok := parseNonNegativeIntFlag(os.Args, i, "--limit")
			if !ok {
				return
			}
			opts.Limit = value
			i++
		case "--scope":
			if i+1 < len(os.Args) {
				opts.Scope = os.Args[i+1]
				i++
			}
		case "--match":
			if i+1 < len(os.Args) {
				opts.MatchMode = os.Args[i+1]
				i++
			}
		case "--org":
			if i+1 >= len(os.Args) || strings.HasPrefix(os.Args[i+1], "-") {
				fmt.Fprintln(os.Stderr, "error: --org requires a value")
				exitFunc(1)
				return
			}
			opts.Org = strings.TrimSpace(os.Args[i+1])
			i++
		case "--full":
			full = true
		case "--json":
			asJSON = true
		default:
			if strings.HasPrefix(os.Args[i], "--") {
				fmt.Fprintf(os.Stderr, "error: unknown flag %s\n", os.Args[i])
				exitFunc(1)
				return
			}
			queryParts = append(queryParts, os.Args[i])
		}
	}

	query := strings.Join(queryParts, " ")
	if query == "" {
		fmt.Fprintln(os.Stderr, "error: search query is required")
		exitFunc(1)
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	resolved, resolveErr := resolveCLIProjectScope(s, opts.Project, allProjects, true)
	if resolveErr != nil {
		fatal(withProjectHint(s, resolveErr))
		return
	}
	opts.Project = resolved

	results, err := storeSearch(s, query, opts)
	if err != nil {
		fatal(err)
		return
	}

	if asJSON {
		if results == nil {
			results = []store.SearchResult{}
		}
		printJSON(results)
		return
	}
	if len(results) == 0 {
		fmt.Printf("No memories found for: %q\n", query)
		if resolved != "" {
			if hint := otherProjectMatches(s, query, opts); hint != "" {
				fmt.Println(hint)
			}
		}
		return
	}

	fmt.Printf("Found %d memories:\n\n", len(results))
	for i, r := range results {
		project := ""
		if r.Project != nil {
			project = fmt.Sprintf(" | project: %s", *r.Project)
		}
		org := ""
		if r.Org != nil {
			org = fmt.Sprintf(" | org: %s", *r.Org)
		}
		topic := ""
		if r.TopicKey != nil && *r.TopicKey != "" {
			topic = fmt.Sprintf(" | topic: %s", *r.TopicKey)
		}
		content := r.Content
		if !full {
			content = truncate(content, 300)
		}
		fmt.Printf("[%d] #%d (%s) — %s\n    %s\n    %s%s | scope: %s%s%s\n\n",
			i+1, r.ID, r.Type, r.Title,
			content,
			timeutil.FormatLocal(r.CreatedAt), project, r.Scope, org, topic)
	}
}

const saveUsage = "usage: engram save <title> <content|-> [--type TYPE] [--project PROJECT] [--scope SCOPE] [--topic TOPIC_KEY] [--org ORG]\nUntracked folders inside a HOME Git repository require --project, ENGRAM_PROJECT, or .engram/config.json project_name."

type saveArgs struct {
	title       string
	content     string
	typ         string
	projectName string
	scope       string
	topicKey    string
	org         string
}

// parseSaveArgs accepts save flags anywhere around the two required positionals.
// A conventional -- ends option parsing so titles and content may begin with --.
func parseSaveArgs(args []string) (saveArgs, error) {
	parsed := saveArgs{typ: "manual", scope: "project"}
	positionals := make([]string, 0, 2)
	endOfOptions := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfOptions && arg == "--" {
			endOfOptions = true
			continue
		}
		if !endOfOptions && strings.HasPrefix(arg, "-") && arg != "-" {
			if arg != "--type" && arg != "--project" && arg != "--scope" && arg != "--topic" && arg != "--org" {
				return saveArgs{}, fmt.Errorf("unknown save flag: %s", arg)
			}
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" || strings.HasPrefix(args[i+1], "-") {
				return saveArgs{}, fmt.Errorf("%s requires a value", arg)
			}
			i++
			switch arg {
			case "--type":
				parsed.typ = args[i]
			case "--project":
				parsed.projectName = args[i]
			case "--scope":
				parsed.scope = args[i]
			case "--topic":
				parsed.topicKey = args[i]
			case "--org":
				parsed.org = strings.TrimSpace(args[i])
			}
			continue
		}
		positionals = append(positionals, arg)
		if len(positionals) > 2 {
			return saveArgs{}, errors.New("save requires exactly two positional arguments")
		}
	}

	if len(positionals) != 2 {
		return saveArgs{}, errors.New("save requires exactly two positional arguments")
	}
	parsed.title = positionals[0]
	parsed.content = positionals[1]
	return parsed, nil
}

func cmdSave(cfg store.Config) {
	args, err := parseSaveArgs(os.Args[2:])
	if err != nil {
		fmt.Fprintln(os.Stderr, saveUsage)
		fatal(err)
		return
	}
	title := args.title
	content := args.content
	if content == "-" {
		raw, err := io.ReadAll(stdinReader())
		if err != nil {
			fatal(fmt.Errorf("read content from stdin: %w", err))
			return
		}
		content = string(raw)
	}
	typ := args.typ
	projectName := args.projectName
	scope := args.scope
	topicKey := args.topicKey
	org := args.org

	// Reject titleless saves before opening the store or creating a session
	// (#459). The store applies the same rule as a backstop.
	if err := store.ValidateObservationTitle(args.title); err != nil {
		fatal(err)
		return
	}

	cwd, err := os.Getwd()
	if err != nil {
		fatal(err)
		return
	}
	// Reject malformed overrides/config and repository ambiguity before opening
	// SQLite, without creating a Git identity during this preflight.
	_, preflightErr := project.Resolve(project.ResolutionOptions{
		Mode: project.ResolutionCurrent, Explicit: projectName, Directory: cwd,
		Detect: func(dir string) project.DetectionResult {
			return detectProjectFull(dir, project.DetectionOptions{InspectOnly: true, RequireExplicitHomeProject: true})
		},
	})
	if preflightErr != nil {
		fatal(fmt.Errorf("cannot save without an unambiguous project identity: %w; use --project <name>", preflightErr))
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = s.Close() }()
	// The shared resolver preserves save's legitimate creation contract for an
	// explicit name or a newly detected cwd, while rejecting malformed overrides.
	rawProjectName := projectName
	resolved, resolveErr := project.Resolve(project.ResolutionOptions{
		Mode:      project.ResolutionCurrent,
		Explicit:  projectName,
		Directory: cwd,
		Detect: func(dir string) project.DetectionResult {
			return detectProjectFull(dir, project.DetectionOptions{HistoryLookup: s.ProjectHistory, RequireExplicitHomeProject: true})
		},
	})
	if resolveErr != nil || strings.TrimSpace(resolved.Project) == "" {
		if resolveErr != nil {
			fatal(fmt.Errorf("cannot save without an unambiguous project identity: %w; use --project <name>", resolveErr))
		} else {
			fatal(errors.New("cannot save without an unambiguous project identity; use --project <name>"))
		}
		return
	}
	if rawProjectName == "" {
		if override, ok := project.ProcessOverride(""); ok {
			rawProjectName = override
		} else {
			rawProjectName = resolved.Project
		}
	}
	projectName = rawProjectName
	var warning string
	projectName, warning = store.NormalizeProject(projectName)
	if warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}
	if strings.TrimSpace(projectName) == "" {
		fatal(errors.New("cannot save without an unambiguous project identity; use --project <name>"))
		return
	}

	if advisory := resolved.ImplicitGitProjectCollisionWarning(s.DataDir()); advisory != "" {
		_, _ = fmt.Fprintln(os.Stderr, advisory)
	}

	// --org wins when given explicitly; otherwise inherit from the nearest
	// .engram/config.json org field for this cwd, independent of how the
	// project name itself was resolved (#776).
	if strings.TrimSpace(org) == "" {
		// InspectOnly: this lookup only wants the org label; it must not
		// publish a Git identity binding as a side effect (#1596).
		if cfgResult := detectProjectFull(cwd, project.DetectionOptions{InspectOnly: true}); cfgResult.Org != "" {
			org = cfgResult.Org
		}
	}

	provenance := &store.ProjectProvenance{Source: resolved.Source, Directory: cwd}
	if strings.TrimSpace(args.projectName) != "" {
		provenance.RawProject = args.projectName
	} else if override, ok := project.ProcessOverride(""); ok {
		provenance.RawProject = override
	}
	sessionID, err := s.ResolveManualSession(projectName, cwd, provenance)
	if err != nil {
		fatal(err)
		return
	}
	truncation := s.ContentTruncation(content)
	id, err := storeAddObservation(s, store.AddObservationParams{
		ProjectProvenance: provenance,
		SessionID:         sessionID,
		Type:              typ,
		Title:             title,
		Content:           content,
		Project:           projectName,
		Scope:             scope,
		TopicKey:          topicKey,
		Org:               org,
	})
	if err != nil {
		fatal(err)
	}

	revised := ""
	if saved, err := s.GetObservation(id); err == nil && saved.RevisionCount > 1 {
		revised = fmt.Sprintf(" — revised an existing memory (revision %d)", saved.RevisionCount)
	}
	fmt.Printf("Memory saved: #%d %q (%s)%s\n", id, title, typ, revised)
	if truncation.Truncated {
		fmt.Fprintf(os.Stderr, "⚠ WARNING: Content was truncated from %d to %d bytes. Consider splitting into smaller observations.\n", truncation.OriginalBytes, truncation.LimitBytes)
	}
}

func cmdDelete(cfg store.Config) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: engram delete <observation_id> [--hard]")
		fmt.Fprintln(os.Stderr, "       engram delete session  <id>")
		fmt.Fprintln(os.Stderr, "       engram delete prompt   <id>")
		fmt.Fprintln(os.Stderr, "       engram delete project  <name> [--hard]")
		exitFunc(1)
		return
	}

	sub := os.Args[2]
	switch sub {
	case "session":
		cmdDeleteSession(cfg)
	case "prompt":
		cmdDeletePrompt(cfg)
	case "project":
		cmdDeleteProject(cfg)
	default:
		// Backward-compat: treat the second arg as a numeric observation ID.
		cmdDeleteObservation(cfg)
	}
}

// parseDeleteTrailingArgs validates the tokens that follow a delete command's
// target and reports which supported flags were present. Delete paths mutate
// persistent data, so any token other than a documented flag must be rejected
// before the store is opened; silently ignoring an unsupported option such as
// --dry-run would let the deletion proceed anyway. On rejection it prints the
// offending token(s) and the usage line to stderr, calls exitFunc(1), and
// reports ok=false.
func parseDeleteTrailingArgs(args []string, usage string, supported ...string) (flags map[string]bool, ok bool) {
	flags = make(map[string]bool)
	var unexpected []string
	for _, arg := range args {
		known := false
		for _, s := range supported {
			if arg == s {
				known = true
				break
			}
		}
		if known {
			flags[arg] = true
			continue
		}
		unexpected = append(unexpected, fmt.Sprintf("%q", arg))
	}
	if len(unexpected) > 0 {
		fmt.Fprintf(os.Stderr, "error: unexpected argument(s): %s\n", strings.Join(unexpected, " "))
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return nil, false
	}
	return flags, true
}

// rejectDeleteHelpTarget rejects standard CLI help tokens before store access.
func rejectDeleteHelpTarget(target, usage string) bool {
	if target != "--help" && target != "-h" {
		return false
	}
	fmt.Fprintln(os.Stderr, "usage: "+usage)
	exitFunc(1)
	return true
}

func cmdDeleteObservation(cfg store.Config) {
	const usage = "engram delete <observation_id>... [--hard]"
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return
	}

	// Leading numeric arguments are ids; everything after them goes through the
	// strict trailing check, so an unsupported flag still aborts before any delete.
	var ids []int64
	rest := os.Args[2:]
	for len(rest) > 0 {
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			break
		}
		ids = append(ids, id)
		rest = rest[1:]
	}
	if len(ids) == 0 {
		fmt.Fprintf(os.Stderr, "error: invalid observation id %q\n", os.Args[2])
		exitFunc(1)
		return
	}

	flags, ok := parseDeleteTrailingArgs(rest, usage, "--hard")
	if !ok {
		return
	}
	hard := flags["--hard"]

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	kind := "soft-deleted"
	if hard {
		kind = "hard-deleted"
	}
	for i, id := range ids {
		if err := storeDeleteObservation(s, id, hard); err != nil {
			if i > 0 {
				fmt.Fprintf(os.Stderr, "%d of %d observations were deleted before this error\n", i, len(ids))
			}
			fatal(err)
			return
		}
		fmt.Printf("Observation #%d %s\n", id, kind)
	}
}

func cmdDeleteSession(cfg store.Config) {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: engram delete session <id>")
		exitFunc(1)
		return
	}

	id := os.Args[3]
	if rejectDeleteHelpTarget(id, "engram delete session <id>") {
		return
	}

	if _, ok := parseDeleteTrailingArgs(os.Args[4:], "engram delete session <id>"); !ok {
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	if err := storeDeleteSession(s, id); err != nil {
		fatal(err)
		return
	}
	fmt.Printf("Session %q deleted\n", id)
}

func cmdDeletePrompt(cfg store.Config) {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: engram delete prompt <id>")
		exitFunc(1)
		return
	}

	id, err := strconv.ParseInt(os.Args[3], 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid prompt id %q\n", os.Args[3])
		exitFunc(1)
		return
	}

	if _, ok := parseDeleteTrailingArgs(os.Args[4:], "engram delete prompt <id>"); !ok {
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	if err := storeDeletePrompt(s, id); err != nil {
		fatal(err)
		return
	}
	fmt.Printf("Prompt #%d deleted\n", id)
}

func cmdDeleteProject(cfg store.Config) {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: engram delete project <name> [--hard]")
		exitFunc(1)
		return
	}

	name := os.Args[3]
	if rejectDeleteHelpTarget(name, "engram delete project <name> [--hard]") {
		return
	}

	flags, ok := parseDeleteTrailingArgs(os.Args[4:], "engram delete project <name> [--hard]", "--hard")
	if !ok {
		return
	}
	hard := flags["--hard"]

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	result, err := storeDeleteProject(s, name, hard)
	if err != nil {
		fatal(err)
		return
	}

	kind := "soft-deleted"
	if hard {
		kind = "hard-deleted"
	}
	fmt.Printf("Project %q %s: %d observation(s), %d prompt(s), %d session(s)\n",
		result.Project, kind, result.ObservationsDeleted, result.PromptsDeleted, result.SessionsDeleted)
}

func cmdTimeline(cfg store.Config) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: engram timeline <observation_id> [--before N] [--after N] [--project PROJECT|--all]")
		exitFunc(1)
	}

	obsID, err := strconv.ParseInt(os.Args[2], 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid observation id %q\n", os.Args[2])
		exitFunc(1)
	}

	before, after := 5, 5
	projectName := ""
	allProjects := false
	for i := 3; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--before":
			value, ok := parseNonNegativeIntFlag(os.Args, i, "--before")
			if !ok {
				return
			}
			before = value
			i++
		case "--after":
			value, ok := parseNonNegativeIntFlag(os.Args, i, "--after")
			if !ok {
				return
			}
			after = value
			i++
		case "--project":
			value, err := requiredProjectValue(os.Args, i)
			if err != nil {
				fatal(err)
				return
			}
			projectName = value
			i++
		case "--all":
			allProjects = true
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()
	resolved, resolveErr := resolveCLIProjectScope(s, projectName, allProjects, true)
	if resolveErr != nil {
		fatal(resolveErr)
		return
	}
	if resolved != "" {
		focus, err := s.GetObservation(obsID)
		if err != nil {
			fatal(err)
			return
		}
		if focus.Project == nil || !strings.EqualFold(strings.TrimSpace(*focus.Project), resolved) {
			fatal(errors.New("observation not found in resolved project"))
			return
		}
	}

	result, err := storeTimeline(s, obsID, before, after)
	if err != nil {
		fatal(err)
	}

	// Session header
	if result.SessionInfo != nil {
		summary := ""
		if result.SessionInfo.Summary != nil {
			summary = fmt.Sprintf(" — %s", truncate(*result.SessionInfo.Summary, 100))
		}
		fmt.Printf("Session: %s (%s)%s\n", result.SessionInfo.Project, result.SessionInfo.StartedAt, summary)
		fmt.Printf("Total observations in session: %d\n\n", result.TotalInRange)
	}

	// Before
	if len(result.Before) > 0 {
		fmt.Println("─── Before ───")
		for _, e := range result.Before {
			fmt.Printf("  #%d [%s] %s — %s\n", e.ID, e.Type, e.Title, truncate(e.Content, 150))
		}
		fmt.Println()
	}

	// Focus
	fmt.Printf(">>> #%d [%s] %s <<<\n", result.Focus.ID, result.Focus.Type, result.Focus.Title)
	fmt.Printf("    %s\n", truncate(result.Focus.Content, 500))
	fmt.Printf("    %s\n\n", timeutil.FormatLocal(result.Focus.CreatedAt))

	// After
	if len(result.After) > 0 {
		fmt.Println("─── After ───")
		for _, e := range result.After {
			fmt.Printf("  #%d [%s] %s — %s\n", e.ID, e.Type, e.Title, truncate(e.Content, 150))
		}
	}
}

var storeFormatContextWithOptions = func(s *store.Store, project, scope string, opts store.ContextOptions) (string, error) {
	return s.FormatContextWithOptions(project, scope, opts)
}

func cmdContext(cfg store.Config) {
	olderHistory := false
	projectName := ""
	legacyProject := ""
	scope := ""
	projectFlagSeen := false
	allProjects := false

	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--older-history":
			olderHistory = true
		case "--project":
			if i+1 >= len(os.Args) || strings.TrimSpace(os.Args[i+1]) == "" {
				fatal(errors.New("context project selector requires a value"))
				return
			}
			if projectFlagSeen {
				fatal(errors.New("context project selector may only be specified once"))
				return
			}
			projectName = os.Args[i+1]
			projectFlagSeen = true
			i++
		case "--all":
			if allProjects {
				fatal(errors.New("context all-project selector may only be specified once"))
				return
			}
			allProjects = true
		case "--scope":
			if i+1 < len(os.Args) {
				scope = os.Args[i+1]
				i++
			}
		default:
			if strings.HasPrefix(os.Args[i], "-") {
				fatal(fmt.Errorf("unknown context flag: %s", os.Args[i]))
				return
			}
			if legacyProject != "" {
				fatal(errors.New("context project selector may only be specified once"))
				return
			}
			legacyProject = os.Args[i]
		}
	}
	if projectFlagSeen && legacyProject != "" {
		fatal(errors.New("context project selector cannot combine legacy positional project with --project"))
		return
	}
	if allProjects && (projectFlagSeen || legacyProject != "") {
		fatal(errors.New("context all-project selector cannot be combined with a project selector"))
		return
	}
	if legacyProject != "" {
		projectName = legacyProject
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = s.Close() }()
	resolved, resolveErr := resolveCLIProjectScope(s, projectName, allProjects, true)
	if resolveErr != nil {
		fatal(resolveErr)
		return
	}

	var ctx string
	if olderHistory {
		ctx, err = storeFormatContextWithOptions(s, resolved, scope, store.ContextOptions{OlderHistory: true})
	} else {
		ctx, err = storeFormatContext(s, resolved, scope)
	}
	if err != nil {
		fatal(err)
	}

	if ctx == "" {
		fmt.Println("No previous session memories found.")
		return
	}

	fmt.Print(ctx)
}

func cmdStats(cfg store.Config) {
	projectName := ""
	allProjects := false
	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--project":
			value, err := requiredProjectValue(os.Args, i)
			if err != nil {
				fatal(err)
				return
			}
			projectName = value
			i++
		case "--all":
			allProjects = true
		}
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	resolved, resolveErr := resolveCLIProjectScope(s, projectName, allProjects, true)
	if resolveErr != nil {
		fatal(resolveErr)
		return
	}
	var stats *store.Stats
	if resolved != "" {
		stats, err = storeStatsProject(s, resolved)
	} else {
		stats, err = storeStats(s)
	}
	if err != nil {
		fatal(err)
	}

	projects := "none yet"
	if len(stats.Projects) > 0 {
		projects = strings.Join(stats.Projects, ", ")
	}

	fmt.Printf("Engram Memory Stats\n")
	fmt.Printf("  Sessions:     %d\n", stats.TotalSessions)
	fmt.Printf("  Observations: %d\n", stats.TotalObservations)
	fmt.Printf("  Prompts:      %d\n", stats.TotalPrompts)
	fmt.Printf("  Projects:     %s\n", projects)
	fmt.Printf("  Database:     %s/engram.db\n", cfg.DataDir)
}

func cmdExport(cfg store.Config) (string, error) {
	outFile := "engram-export.json"
	projectName := ""
	allProjects := false
	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--project":
			value, err := requiredProjectValue(os.Args, i)
			if err != nil {
				return "", err
			}
			projectName = value
			i++
		case "--all":
			allProjects = true
		default:
			if !strings.HasPrefix(os.Args[i], "-") {
				outFile = os.Args[i]
			}
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		return "", err
	}
	defer s.Close()

	resolved, resolveErr := resolveCLIProjectScope(s, projectName, allProjects, true)
	if resolveErr != nil {
		return "", resolveErr
	}
	var data *store.ExportData
	if resolved != "" {
		data, err = storeExportProject(s, resolved)
	} else {
		data, err = storeExport(s)
	}
	if err != nil {
		return "", err
	}

	out, err := jsonMarshalIndent(data, "", "  ")
	if err != nil {
		return "", err
	}

	if err := os.WriteFile(outFile, out, 0644); err != nil {
		return "", fmt.Errorf("write %s: %w", outFile, err)
	}

	fmt.Printf("Exported to %s\n", outFile)
	fmt.Printf("  Sessions:     %d\n", len(data.Sessions))
	fmt.Printf("  Observations: %d\n", len(data.Observations))
	fmt.Printf("  Prompts:      %d\n", len(data.Prompts))
	return outFile, nil
}

func cmdImport(cfg store.Config) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: engram import <file.json>")
		exitFunc(1)
	}

	inFile := os.Args[2]
	raw, err := os.ReadFile(inFile)
	if err != nil {
		fatal(fmt.Errorf("read %s: %w", inFile, err))
	}

	var data store.ExportData
	if err := json.Unmarshal(raw, &data); err != nil {
		fatal(fmt.Errorf("parse %s: %w", inFile, err))
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	result, err := s.Import(&data)
	if err != nil {
		fatal(err)
	}

	fmt.Printf("Imported from %s\n", inFile)
	fmt.Printf("  Sessions:     %d\n", result.SessionsImported)
	fmt.Printf("  Observations: %d imported, %d updated, %d skipped stale\n", result.ObservationsImported, result.ObservationsUpdated, result.ObservationsSkippedStale)
	fmt.Printf("  Prompts:      %d\n", result.PromptsImported)
}

const maxCloudImportProgressUpdates = 10

type cloudImportProgressRenderer struct {
	initialPending int
	interval       int
}

func (r *cloudImportProgressRenderer) Render(progress engramsync.ImportProgress) {
	if r.initialPending == 0 && r.interval == 0 {
		r.initialPending = progress.PendingChunks
		r.interval = 1
		if r.initialPending > maxCloudImportProgressUpdates {
			r.interval = (r.initialPending + maxCloudImportProgressUpdates - 1) / maxCloudImportProgressUpdates
		}
		printCloudImportProgress(progress)
		return
	}
	if progress.PendingChunks == 0 {
		printCloudImportProgress(progress)
		return
	}
	completed := r.initialPending - progress.PendingChunks
	if completed > 0 && completed%r.interval == 0 {
		printCloudImportProgress(progress)
	}
}

func printCloudImportProgress(progress engramsync.ImportProgress) {
	fmt.Printf("Cloud import progress: local=%d remote=%d pending=%d progress=%d%%\n",
		progress.LocalChunks, progress.RemoteChunks, progress.PendingChunks, progress.Percentage)
}

// validateSyncPromptPrivacy is a read-only preflight shared by main and cmdSync.
// Leave help and existing project-parse errors to their established handlers.
func validateSyncPromptPrivacy(args []string, cloudEnabled bool) error {
	includePrompts, incompatible := false, cloudEnabled
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--help", "-h", "help":
			return nil
		case "--project":
			if _, err := requiredProjectValue(args, i); err != nil {
				return nil
			}
			i++ // A project value is not a mode or help flag.
		case "--include-prompts":
			includePrompts = true
		case "--import", "--status", "--cloud":
			incompatible = true
		}
	}
	if includePrompts && incompatible {
		return fmt.Errorf("--include-prompts is only supported for local Git sync export; cannot combine with --import, --status, or cloud sync")
	}
	return nil
}

func cmdSync(cfg store.Config) {
	if err := validateSyncPromptPrivacy(os.Args[2:], envBool("ENGRAM_CLOUD_SYNC")); err != nil {
		fatal(err)
		return
	}
	// Parse flags
	doImport := false
	doStatus := false
	doAll := false
	doCloud := false
	includePrompts := false
	literalProject := false
	project := ""
	projectProvided := false
	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--help", "-h", "help":
			printSyncUsage()
			return
		case "--import":
			doImport = true
		case "--status":
			doStatus = true
		case "--all":
			doAll = true
		case "--cloud":
			doCloud = true
		case "--include-prompts":
			includePrompts = true
		case "--literal-project":
			literalProject = true
		case "--project":
			value, err := requiredProjectValue(os.Args, i)
			if err != nil {
				fatal(err)
				return
			}
			project, projectProvided = value, true
			i++
		default:
			if strings.HasPrefix(os.Args[i], "--project=") {
				project = strings.TrimPrefix(os.Args[i], "--project=")
				if strings.TrimSpace(project) == "" {
					fatal(fmt.Errorf("--project requires a non-empty value"))
					return
				}
				projectProvided = true
			}
		}
	}
	if doAll && projectProvided {
		fatal(fmt.Errorf("--all and --project cannot be used together"))
		return
	}
	cloudEnabled := doCloud || envBool("ENGRAM_CLOUD_SYNC")
	if literalProject && (!cloudEnabled || doAll || !projectProvided || strings.TrimSpace(project) == "") {
		fatal(fmt.Errorf("--literal-project requires cloud sync with an explicit non-empty --project and cannot use --all"))
		return
	}
	if cloudEnabled && projectProvided {
		decodedProject, warning, decodeErr := normalizeCloudCLIProjectInput(project, literalProject)
		if decodeErr != nil {
			fatal(fmt.Errorf("cloud sync project: %w", decodeErr))
			return
		}
		project = decodedProject
		if warning != "" {
			fmt.Fprintln(os.Stderr, warning)
		}
	}

	syncDir := ".engram"

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()
	// Sync is project-scoped unless --all is explicit. Route its omitted project
	// through the same process-override-before-cwd resolver as other CLI paths.
	if !doAll {
		resolved, resolveErr := resolveCLIProject(s, project, false)
		if resolveErr != nil {
			fatal(resolveErr)
			return
		}
		project = resolved
	}

	if cloudEnabled {
		if doAll {
			fatal(fmt.Errorf("cloud sync requires a single explicit --project scope; --all is not supported"))
		}
		if !projectProvided || strings.TrimSpace(project) == "" {
			fatal(fmt.Errorf("cloud sync requires an explicit non-empty --project value"))
		}
	}
	cloudTargetKey := cloudTargetKeyForProject(project)
	var sy *engramsync.Syncer

	markCloudHealthy := func() {
		if !cloudEnabled {
			return
		}
		if err := s.MarkSyncHealthy(cloudTargetKey); err != nil {
			fatal(fmt.Errorf("cloud sync health update: %w", err))
		}
	}

	markCloudSyncOutcome := func() {
		if !cloudEnabled {
			return
		}
		hasPending, err := s.HasPendingSyncMutationsForProject(project)
		if err != nil {
			fatal(fmt.Errorf("cloud sync state update: %w", err))
		}
		pendingImports := 0
		remoteStatusVerified := false
		if _, _, pending, statusErr := syncStatus(sy); statusErr == nil {
			pendingImports = pending
			remoteStatusVerified = true
		}
		if hasPending || (remoteStatusVerified && pendingImports > 0) {
			if err := s.MarkSyncPending(cloudTargetKey); err != nil {
				fatal(fmt.Errorf("cloud sync pending-state update: %w", err))
			}
			return
		}
		if !remoteStatusVerified {
			return
		}
		markCloudHealthy()
	}

	sy = engramsync.NewLocalWithProject(s, syncDir, project)
	if cloudEnabled {
		cc, err := preflightCloudSync(s, cfg, project, !doStatus)
		if err != nil {
			fatal(err)
		}
		transport, err := remote.NewRemoteTransport(cc.ServerURL, cc.Token, project)
		if err != nil {
			if !doStatus {
				markCloudSyncFailure(s, cloudTargetKey, err)
			}
			fatal(errors.New(cloudSyncFailureMessage(project, err)))
		}
		sy = engramsync.NewCloudWithTransport(s, transport, project)
	}

	if doStatus {
		local, remote, pending, err := syncStatus(sy)
		if err != nil {
			if cloudEnabled {
				fatal(errors.New(cloudSyncFailureMessage(project, err)))
			}
			fatal(err)
		}
		if cloudEnabled {
			fmt.Printf("Cloud sync status (project=%q):\n", project)
			fmt.Printf("  Local chunks:    %d\n", local)
			fmt.Printf("  Remote chunks:   %d\n", remote)
			fmt.Printf("  Pending import:  %d\n", pending)
			return
		}
		fmt.Printf("Sync status:\n")
		fmt.Printf("  Local chunks:    %d\n", local)
		fmt.Printf("  Remote chunks:   %d\n", remote)
		fmt.Printf("  Pending import:  %d\n", pending)
		return
	}

	if doImport {
		var result *engramsync.ImportResult
		if cloudEnabled {
			renderer := &cloudImportProgressRenderer{}
			result, err = syncImportWithProgress(sy, renderer.Render)
		} else {
			result, err = syncImport(sy)
		}
		if err != nil {
			if cloudEnabled {
				markCloudSyncFailure(s, cloudTargetKey, err)
			}
			if cloudEnabled {
				fatal(errors.New(cloudSyncFailureMessage(project, err)))
			}
			fatal(err)
		}
		markCloudSyncOutcome()

		if result.ChunksImported == 0 {
			fmt.Println("No new chunks to import.")
			if result.ChunksSkipped > 0 {
				fmt.Printf("  (%d chunks already imported)\n", result.ChunksSkipped)
			}
			printImportRelationCounts(result)
			printSkippedRelationWarnings(result)
			return
		}

		if cloudEnabled {
			fmt.Printf("Imported %d new remote chunk(s) for project %q\n", result.ChunksImported, project)
		} else {
			fmt.Printf("Imported %d new chunk(s) from .engram/\n", result.ChunksImported)
		}
		fmt.Printf("  Sessions:     %d\n", result.SessionsImported)
		fmt.Printf("  Observations: %d\n", result.ObservationsImported)
		fmt.Printf("  Prompts:      %d\n", result.PromptsImported)
		if result.ChunksSkipped > 0 {
			fmt.Printf("  Skipped:      %d (already imported)\n", result.ChunksSkipped)
		}
		printImportRelationCounts(result)
		printSkippedRelationWarnings(result)
		return
	}

	// Export: DB → new chunk
	username := engramsync.GetUsername()
	if doAll {
		fmt.Println("Exporting ALL memories (all projects)...")
	} else {
		if cloudEnabled {
			fmt.Printf("Exporting memories for project %q to cloud...\n", project)
		} else {
			fmt.Printf("Exporting memories for project %q...\n", project)
		}
	}
	if !cloudEnabled && !includePrompts {
		fmt.Println("Prompts excluded from Git sync (use --include-prompts to intentionally share them).")
	}
	var result *engramsync.SyncResult
	if includePrompts {
		result, err = syncExportWithPrompts(sy, username, project)
	} else {
		result, err = syncExport(sy, username, project)
	}
	if err != nil {
		if cloudEnabled {
			markCloudSyncFailure(s, cloudTargetKey, err)
			fatal(errors.New(cloudSyncFailureMessage(project, err)))
		}
		fatal(err)
	}
	markCloudSyncOutcome()

	if result.IsEmpty {
		if doAll {
			fmt.Println("Nothing new to sync — all memories already exported.")
		} else {
			fmt.Printf("Nothing new to sync for project %q — all memories already exported.\n", project)
		}
		return
	}

	if result.ChunksExported > 1 {
		fmt.Printf("Created %d chunks (last %s)\n", result.ChunksExported, result.ChunkID)
	} else {
		fmt.Printf("Created chunk %s\n", result.ChunkID)
	}
	fmt.Printf("  Sessions:     %d\n", result.SessionsExported)
	fmt.Printf("  Observations: %d\n", result.ObservationsExported)
	fmt.Printf("  Prompts:      %d\n", result.PromptsExported)
	if result.MutationsExported > 0 {
		fmt.Printf("  Mutations:    %d\n", result.MutationsExported)
	}
	if cloudEnabled {
		fmt.Printf("Cloud sync complete for project %q.\n", project)
		return
	}
	fmt.Println()
	fmt.Println("Warning: sessions, observations, and any included prompts may contain sensitive content.")
	fmt.Println("Review .engram/ before sharing; committed content can remain permanently in Git history.")
	fmt.Println("Excluding prompts later does not erase existing chunks or Git history.")
	fmt.Println("Add to git:")
	fmt.Printf("  git add .engram/ && git commit -m \"sync engram memories\"\n")
}

func printImportRelationCounts(result *engramsync.ImportResult) {
	fmt.Printf("  Relations replayed: %d\n", result.RelationsReplayed)
	fmt.Printf("  Relations deferred: %d\n", result.RelationsDeferred)
	fmt.Printf("  Relations dead:     %d\n", result.RelationsDead)
}

// printSkippedRelationWarnings surfaces relation upserts that were skipped
// because their referenced observations are permanently missing (issue #1135),
// so a stale edge is visible instead of silently dying in the deferred queue.
func printSkippedRelationWarnings(result *engramsync.ImportResult) {
	for _, warning := range result.SkippedRelations {
		fmt.Printf("  WARNING skipped %s\n", warning)
	}
}

func printSyncUsage() {
	fmt.Println("usage: engram sync [--import | --status] [--all] [--include-prompts] [--cloud --project PROJECT [--literal-project]]")
	fmt.Println("--literal-project skips URL decoding of an explicit cloud project; normalization still applies.")
	fmt.Println("Local sync exports project-scoped chunks to .engram/; prompts are excluded by default, including with --all.")
	fmt.Println("--include-prompts intentionally shares prompts in local Git export only; incompatible with --import, --status, and cloud (including ENGRAM_CLOUD_SYNC).")
	fmt.Println("Cloud sync requires an explicit --project and never runs from --help.")
}

// storeAdapter wraps *store.Store to satisfy obsidian.StoreReader.
// The real store.Stats() returns (*store.Stats, error); the interface expects *store.Stats.
type storeAdapter struct {
	s       *store.Store
	project string
}

func (a *storeAdapter) Export() (*store.ExportData, error) {
	if a.project != "" {
		return a.s.ExportProject(a.project)
	}
	return a.s.Export()
}
func (a *storeAdapter) Stats() *store.Stats {
	st, _ := a.s.Stats()
	return st
}

// validateObsidianExportLimit follows the command's value consumption and stops
// at unknown flags so preflight does not reorder existing parser errors.
func validateObsidianExportLimit(args []string) error {
	for i := 0; i < len(args); i++ {
		if args[i] == "--limit" || strings.HasPrefix(args[i], "--limit=") {
			return errors.New("--limit is not supported by obsidian-export; omit it to export all matching observations")
		}
		switch args[i] {
		case "--vault", "--project", "--since", "--graph-config", "--interval":
			if i+1 < len(args) {
				i++
			}
		case "--all", "--force", "--watch":
		default:
			return nil
		}
	}
	return nil
}

func cmdObsidianExport(cfg store.Config) {
	if err := validateObsidianExportLimit(os.Args[2:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		exitFunc(1)
		return
	}
	// Parse flags
	var (
		vault       string
		project     string
		org         string
		since       string
		force       bool
		graphConfig string
		watch       bool
		interval    string
		allProjects bool
	)

	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--vault":
			if i+1 < len(os.Args) {
				vault = os.Args[i+1]
				i++
			}
		case "--project":
			if i+1 < len(os.Args) {
				project = os.Args[i+1]
				i++
			}
		case "--org":
			if i+1 >= len(os.Args) || strings.HasPrefix(os.Args[i+1], "-") {
				fmt.Fprintln(os.Stderr, "error: --org requires a value")
				exitFunc(1)
				return
			}
			org = strings.TrimSpace(os.Args[i+1])
			i++
		case "--all":
			allProjects = true
		case "--since":
			if i+1 < len(os.Args) {
				since = os.Args[i+1]
				i++
			}
		case "--force":
			force = true
		case "--graph-config":
			if i+1 < len(os.Args) {
				graphConfig = os.Args[i+1]
				i++
			}
		case "--watch":
			watch = true
		case "--interval":
			if i+1 < len(os.Args) {
				interval = os.Args[i+1]
				i++
			}
		default:
			fmt.Fprintf(os.Stderr, "engram: unknown flag: %s\n", os.Args[i])
			exitFunc(1)
		}
	}

	if vault == "" {
		fmt.Fprintln(os.Stderr, "error: flag --vault is required")
		exitFunc(1)
	}

	// Default --graph-config to "preserve"
	if graphConfig == "" {
		graphConfig = string(obsidian.GraphConfigPreserve)
	}

	graphMode, err := obsidian.ParseGraphConfigMode(graphConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid --graph-config value: %s (accepted: preserve, force, skip)\n", graphConfig)
		exitFunc(1)
	}

	// Validate --interval requires --watch
	if interval != "" && !watch {
		fmt.Fprintln(os.Stderr, "error: --interval requires --watch")
		exitFunc(1)
	}

	// Parse and validate --interval (default 10m when --watch is set)
	var watchInterval time.Duration
	if watch {
		intervalStr := interval
		if intervalStr == "" {
			intervalStr = "10m"
		}
		d, parseErr := time.ParseDuration(intervalStr)
		if parseErr != nil {
			fmt.Fprintf(os.Stderr, "error: invalid --interval value %q: %v\n", intervalStr, parseErr)
			exitFunc(1)
		}
		if d < time.Minute {
			fmt.Fprintf(os.Stderr, "error: --interval must be at least 1m (minimum), got %v\n", d)
			exitFunc(1)
		}
		watchInterval = d
	}

	exportCfg := obsidian.ExportConfig{
		VaultPath:   vault,
		Project:     project,
		Org:         org,
		Force:       force,
		GraphConfig: graphMode,
	}

	if since != "" {
		// Try common date formats: full RFC3339, date-only (YYYY-MM-DD)
		var sinceTime time.Time
		var parseErr error
		for _, layout := range []string{time.RFC3339, "2006-01-02"} {
			sinceTime, parseErr = time.Parse(layout, since)
			if parseErr == nil {
				break
			}
		}
		if parseErr != nil {
			fmt.Fprintf(os.Stderr, "error: invalid --since value %q (expected YYYY-MM-DD or RFC3339)\n", since)
			exitFunc(1)
		}
		exportCfg.Since = sinceTime
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()
	resolved, resolveErr := resolveCLIProjectScope(s, project, allProjects, true)
	if resolveErr != nil {
		fatal(resolveErr)
		return
	}
	if resolved != "" {
		exportCfg.Project = resolved
	}

	exp := newObsidianExporter(&storeAdapter{s: s, project: resolved}, exportCfg)

	if watch {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		w := newObsidianWatcher(obsidian.WatcherConfig{
			Exporter: exp,
			Interval: watchInterval,
			Logf:     log.Printf,
		})

		if w != nil {
			if runErr := w.Run(ctx); runErr != nil {
				log.Printf("[engram] shutting down watch mode: %v", runErr)
			} else {
				log.Printf("[engram] shutting down watch mode")
			}
		}
		exitFunc(0)
		return
	}

	result, err := exp.Export()
	if err != nil {
		fatal(err)
	}

	fmt.Printf("Obsidian export complete\n")
	fmt.Printf("  Created: %d\n", result.Created)
	fmt.Printf("  Updated: %d\n", result.Updated)
	fmt.Printf("  Deleted: %d\n", result.Deleted)
	fmt.Printf("  Skipped: %d\n", result.Skipped)
	fmt.Printf("  Hubs:    %d\n", result.HubsCreated)
	if len(result.Errors) > 0 {
		fmt.Fprintf(os.Stderr, "  Errors: %d\n", len(result.Errors))
		for _, e := range result.Errors {
			fmt.Fprintf(os.Stderr, "    - %v\n", e)
		}
		exitFunc(1)
	}
}

func cmdProjects(cfg store.Config) {
	// Route: engram projects list | engram projects consolidate [--all] [--dry-run]
	subCmd := "list"
	if len(os.Args) > 2 {
		subCmd = os.Args[2]
	}
	switch subCmd {
	case "alias":
		cmdProjectsAlias(cfg)
	case "merge":
		cmdProjectsMerge(cfg)
	case "consolidate":
		cmdProjectsConsolidate(cfg)
	case "prune":
		cmdProjectsPrune(cfg)
	case "rescue-ownership":
		cmdProjectsRescueOwnership(cfg)
	case "list", "":
		cmdProjectsList(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown projects subcommand: %s\n", subCmd)
		printProjectsUsage()
		exitFunc(1)
	}
}

func printProjectsUsage() {
	fmt.Fprint(os.Stderr, projectAliasUsage)
	fmt.Fprintln(os.Stderr, "usage: engram projects list")
	fmt.Fprintln(os.Stderr, "       engram projects merge --from <source> --to <canonical> (--dry-run|--apply)")
	fmt.Fprintln(os.Stderr, "       engram projects consolidate [--all] [--dry-run]")
	fmt.Fprintln(os.Stderr, "       engram projects prune [--dry-run] [--paths-only]")
	fmt.Fprintln(os.Stderr, "       engram projects rescue-ownership --project <name> [--session <id>]... [--observation <id>]... [--prompt <id>]...")
}

func cmdProjectsMerge(cfg store.Config) {
	var from, to string
	var dryRun, apply bool
	seen := map[string]bool{}
	for i := 3; i < len(os.Args); i++ {
		flag := os.Args[i]
		if seen[flag] {
			printProjectsUsage()
			exitFunc(1)
			return
		}
		seen[flag] = true
		switch flag {
		case "--from", "--to":
			if i+1 >= len(os.Args) || strings.HasPrefix(os.Args[i+1], "--") {
				printProjectsUsage()
				exitFunc(1)
				return
			}
			i++
			if flag == "--from" {
				from = os.Args[i]
			} else {
				to = os.Args[i]
			}
		case "--dry-run":
			dryRun = true
		case "--apply":
			apply = true
		default:
			printProjectsUsage()
			exitFunc(1)
			return
		}
	}
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" || dryRun == apply {
		printProjectsUsage()
		exitFunc(1)
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer func() { _ = s.Close() }() // Closing the command's store is best effort.
	// Preview and apply share store eligibility; apply revalidates transactionally.
	preview, err := s.PreviewExplicitProjectMerge(from, to)
	if err != nil {
		fatal(err)
		return
	}
	if dryRun {
		fmt.Printf("[dry-run] Source %q -> target %q: observations %d, sessions %d, prompts %d. Sync identity changes: %t. No changes made. Point-in-time preview; apply revalidates and counts may differ.\n", preview.Source, preview.Canonical, preview.ObservationsUpdated, preview.SessionsUpdated, preview.PromptsUpdated, preview.SyncIdentityChanges)
		return
	}
	result, err := s.MergeExplicitProjectVariants([]string{from}, to)
	if err != nil {
		fatal(err)
		return
	}
	fmt.Printf("Merged source %q into target %q: observations %d, sessions %d, prompts %d. Sync identity may also change.\n", preview.Source, result.Canonical, result.ObservationsUpdated, result.SessionsUpdated, result.PromptsUpdated)
}

// cmdProjectsRescueOwnership assigns explicit ownership to legacy rows that
// carry none. It reaches the local store directly, so it is available in a
// zero-config install where ENGRAM_HTTP_TOKEN is unset and the HTTP rescue
// endpoint is not served. Every ownership error names this command.
func cmdProjectsRescueOwnership(cfg store.Config) {
	params := store.ProjectRescueParams{}
	for i := 3; i < len(os.Args); i++ {
		next := func() (string, bool) {
			if i+1 >= len(os.Args) {
				return "", false
			}
			i++
			return os.Args[i], true
		}
		switch os.Args[i] {
		case "--project":
			if value, ok := next(); ok {
				params.TargetProject = value
			}
		case "--session":
			if value, ok := next(); ok {
				params.SessionIDs = append(params.SessionIDs, value)
			}
		case "--observation":
			if value, ok := next(); ok {
				id, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					fatal(fmt.Errorf("invalid --observation id %q: %w", value, err))
					return
				}
				params.ObservationIDs = append(params.ObservationIDs, id)
			}
		case "--prompt":
			if value, ok := next(); ok {
				id, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					fatal(fmt.Errorf("invalid --prompt id %q: %w", value, err))
					return
				}
				params.PromptIDs = append(params.PromptIDs, id)
			}
		}
	}

	if strings.TrimSpace(params.TargetProject) == "" {
		fmt.Fprintln(os.Stderr, "--project <name> is required")
		printProjectsUsage()
		exitFunc(1)
		return
	}
	if len(params.SessionIDs) == 0 && len(params.ObservationIDs) == 0 && len(params.PromptIDs) == 0 {
		fmt.Fprintln(os.Stderr, "select at least one --session, --observation, or --prompt to rescue")
		printProjectsUsage()
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	result, err := s.RescueNullProjectOwnership(params)
	if err != nil {
		fatal(err)
		return
	}

	fmt.Printf("Rescued ownership into %q: %d sessions, %d observations, %d prompts\n",
		params.TargetProject, result.RescuedSessions, result.RescuedObservations, result.RescuedPrompts)
	if result.Complete {
		fmt.Println("Everything selected now belongs to the target project.")
	} else {
		fmt.Printf("%d selected item(s) were left behind:\n", len(result.Blocked))
		for _, blocked := range result.Blocked {
			owner := blocked.OwnedBy
			if owner == "" {
				owner = "-"
			}
			fmt.Printf("  %-11s %-24s %s (owner: %s)\n", blocked.Kind, blocked.ID, blocked.Reason, owner)
		}
	}
	if result.Journaled {
		fmt.Println("Local sync journal updated; autosync reports reconciliation state.")
	}
}

func cmdProjectsList(cfg store.Config) {
	org := ""
	for i := 3; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--org":
			if i+1 >= len(os.Args) || strings.HasPrefix(os.Args[i+1], "-") {
				fmt.Fprintln(os.Stderr, "error: --org requires a value")
				exitFunc(1)
				return
			}
			org = strings.TrimSpace(os.Args[i+1])
			i++
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	projects, err := s.ListProjectsWithStats(org)
	if err != nil {
		fatal(err)
	}

	if len(projects) == 0 {
		fmt.Println("No projects found.")
		return
	}

	if org != "" {
		fmt.Printf("Projects (%d) — org: %s\n", len(projects), org)
	} else {
		fmt.Printf("Projects (%d):\n", len(projects))
	}
	for _, p := range projects {
		sessionWord := "sessions"
		if p.SessionCount == 1 {
			sessionWord = "session"
		}
		promptWord := "prompts"
		if p.PromptCount == 1 {
			promptWord = "prompt"
		}
		fmt.Printf("  %-30s %4d obs   %3d %-9s  %3d %s\n",
			p.Name,
			p.ObservationCount,
			p.SessionCount, sessionWord,
			p.PromptCount, promptWord,
		)
	}
}

// projectGroup represents a set of project names that should be merged.
type projectGroup struct {
	Names     []string
	Canonical string // normalized operational canonical
}

// groupSimilarProjects groups only project names that normalize to the same value.
// Similarity signals and shared directories are deliberately not merge eligibility.
func groupSimilarProjects(projects []store.ProjectStats) []projectGroup {
	byNormalizedName := make(map[string][]store.ProjectStats)
	for _, p := range projects {
		normalized, _ := store.NormalizeProject(p.Name)
		if normalized != "" {
			byNormalizedName[normalized] = append(byNormalizedName[normalized], p)
		}
	}

	// Build groups — skip singletons (no normalization-equivalent names).
	var groups []projectGroup
	for canonical, members := range byNormalizedName {
		if len(members) < 2 {
			continue
		}
		grpNames := make([]string, len(members))
		for i, member := range members {
			grpNames[i] = member.Name
		}
		sort.Strings(grpNames)
		groups = append(groups, projectGroup{
			Names:     grpNames,
			Canonical: canonical,
		})
	}
	// Sort groups by canonical name for deterministic output
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].Canonical < groups[j].Canonical
	})
	return groups
}

func findNormalizationEquivalentProjects(name string, existing []string) []project.ProjectMatch {
	normalized, _ := store.NormalizeProject(name)
	if normalized == "" {
		return nil
	}

	var matches []project.ProjectMatch
	for _, candidate := range existing {
		candidateNormalized, _ := store.NormalizeProject(candidate)
		if candidate == name || candidateNormalized != normalized {
			continue
		}
		matches = append(matches, project.ProjectMatch{
			Name:      candidate,
			MatchType: "normalization-equivalent",
		})
	}
	return matches
}

// mergedRecordCount reports how many records a merge actually moved. The store
// validates every source against the canonical name and fail-closes on the ones
// it cannot prove normalization-equivalent, so a merge can succeed while moving
// nothing at all. Callers must report that outcome honestly instead of
// announcing a completed merge.
func mergedRecordCount(result *store.MergeResult) int64 {
	if result == nil {
		return 0
	}
	return result.ObservationsUpdated + result.SessionsUpdated + result.PromptsUpdated
}

// reportUnmergedSources names the selected sources the store left untouched, so
// a partially applied merge never reads as a complete one.
func reportUnmergedSources(sources []string, result *store.MergeResult) {
	merged := make(map[string]bool, len(result.SourcesMerged))
	for _, name := range result.SourcesMerged {
		merged[name] = true
	}

	// SourcesMerged holds the trimmed spelling the store actually rewrote, while
	// sources holds the raw spellings the operator selected. Only a source that
	// is literally the canonical name was a no-op by request.
	var skipped []string
	seen := make(map[string]bool, len(sources))
	for _, source := range sources {
		if strings.TrimSpace(source) == "" || source == result.Canonical {
			continue
		}
		if merged[strings.TrimSpace(source)] || seen[source] {
			continue
		}
		seen[source] = true
		skipped = append(skipped, source)
	}
	if len(skipped) == 0 {
		return
	}
	fmt.Printf("  Not merged (no records moved): %s\n", strings.Join(skipped, ", "))
}

func cmdProjectsConsolidate(cfg store.Config) {
	doAll := false
	dryRun := false
	for i := 3; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--all":
			doAll = true
		case "--dry-run":
			dryRun = true
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	if !doAll {
		// Single-project mode: detect canonical project for cwd, find variants
		cwd, err := os.Getwd()
		if err != nil {
			fatal(err)
		}
		res := detectProjectFull(cwd, project.DetectionOptions{HistoryLookup: s.ProjectHistory})
		if res.Error != nil {
			fatal(res.Error)
			return
		}
		canonical, _ := store.NormalizeProject(res.Project)

		allNames, err := s.ListProjectNames()
		if err != nil {
			fatal(err)
		}

		// Check if the detected canonical actually exists in the DB.
		canonicalExists := false
		for _, n := range allNames {
			if n == canonical {
				canonicalExists = true
				break
			}
		}
		if !canonicalExists {
			fmt.Printf("Note: %q has no existing memories. Merging will move memories into this new project name.\n", canonical)
		}

		// Only normalization-equivalent legacy names are safe automatic candidates.
		similar := findNormalizationEquivalentProjects(canonical, allNames)

		allStats, _ := s.ListProjectsWithStats("")
		statsMap := make(map[string]store.ProjectStats)
		for _, ps := range allStats {
			statsMap[ps.Name] = ps
		}

		if len(similar) == 0 {
			fmt.Printf("No similar project names found for %q. Nothing to consolidate.\n", canonical)
			return
		}

		fmt.Printf("Detected project: %q\n\n", canonical)
		fmt.Printf("Found similar project names:\n")
		for i, sm := range similar {
			obs := 0
			if ps, ok := statsMap[sm.Name]; ok {
				obs = ps.ObservationCount
			}
			fmt.Printf("  [%d] %-30s %3d obs  (%s)\n", i+1, sm.Name, obs, sm.MatchType)
		}

		fmt.Printf("\nSelect which to merge into %q (comma-separated numbers, 'all', or 'none'): ", canonical)
		var answer string
		if n, err := scanInputLine(&answer); err != nil && dryRun && n == 0 {
			fatal(fmt.Errorf("dry-run requires a confirmed selection: %w", err))
			return
		}
		answer = strings.TrimSpace(strings.ToLower(answer))

		if answer == "none" || answer == "n" || answer == "" {
			if dryRun && answer == "" {
				fatal(errors.New("dry-run requires a confirmed selection"))
				return
			}
			fmt.Println("Cancelled.")
			return
		}

		plan := planDetectedProjectConsolidation(canonical, similar, answer)
		if len(plan.invalidSelections) > 0 {
			fmt.Fprintf(os.Stderr, "Invalid selection: %q (expected 1-%d)\n", plan.invalidSelections[0], len(similar))
			if dryRun {
				exitFunc(1)
			}
			return
		}
		sources := plan.sources
		if len(sources) == 0 {
			fmt.Println("Nothing selected.")
			return
		}
		if dryRun {
			fmt.Printf("\n[dry-run] Would merge %d project(s) into %q\n", len(sources), canonical)
			return
		}

		fmt.Printf("\nMerging %d project(s) into %q...\n", len(sources), canonical)
		result, err := s.MergeProjects(sources, canonical)
		if err != nil {
			fatal(err)
		}

		if mergedRecordCount(result) == 0 {
			fmt.Printf("Nothing merged into %q: the store moved no records for the %d selected project(s).\n",
				result.Canonical, len(sources))
			return
		}

		fmt.Printf("Done! Merged %d project(s) into %q:\n", len(result.SourcesMerged), result.Canonical)
		fmt.Printf("  Observations: %d\n", result.ObservationsUpdated)
		fmt.Printf("  Sessions:     %d\n", result.SessionsUpdated)
		fmt.Printf("  Prompts:      %d\n", result.PromptsUpdated)
		reportUnmergedSources(sources, result)
		return
	}

	// --all mode: group all projects by normalization equivalence.
	projects, err := s.ListProjectsWithStats("")
	if err != nil {
		fatal(err)
	}

	groups := groupSimilarProjects(projects)

	if len(groups) == 0 {
		fmt.Println("No similar project name groups found.")
		return
	}

	fmt.Printf("Found %d group(s) of similar project names:\n\n", len(groups))

	// Build stats map for obs counts
	projectStatsMap := make(map[string]store.ProjectStats)
	for _, p := range projects {
		projectStatsMap[p.Name] = p
	}

	for i, g := range groups {
		fmt.Printf("Group %d:\n", i+1)
		for j, name := range g.Names {
			obs := 0
			if ps, ok := projectStatsMap[name]; ok {
				obs = ps.ObservationCount
			}
			marker := "  "
			if name == g.Canonical {
				marker = "→ "
			}
			fmt.Printf("  %s[%d] %-30s %3d obs\n", marker, j+1, name, obs)
		}
		fmt.Printf("  Suggested canonical: %q (→)\n", g.Canonical)

		if dryRun {
			fmt.Printf("  [dry-run] Would merge into %q\n\n", g.Canonical)
			continue
		}

		fmt.Printf("\n  Options:\n")
		fmt.Printf("    all     — merge everything into %q\n", g.Canonical)
		fmt.Printf("    1,3,... — merge only selected numbers into %q\n", g.Canonical)
		fmt.Printf("    rename  — choose a different canonical name\n")
		fmt.Printf("    skip    — don't touch this group\n")
		fmt.Printf("  Choice: ")
		var answer string
		scanInputLine(&answer)
		answer = strings.TrimSpace(strings.ToLower(answer))

		if answer == "skip" || answer == "s" || answer == "n" || answer == "" {
			fmt.Println("  Skipped.")
			fmt.Println()
			continue
		}

		renameTarget := ""
		if answer == "rename" || answer == "r" {
			fmt.Printf("  Enter canonical name: ")
			var input string
			scanInputLine(&input)
			input = strings.TrimSpace(input)
			if input == "" {
				fmt.Println("  Empty input, skipping.")
				fmt.Println()
				continue
			}
			// Merging only ever targets the group's normalization-equivalent
			// canonical; the rename is applied afterwards as an explicit
			// project migration so sync identity follows the new name.
			renameTarget, _ = store.NormalizeProject(input)
			answer = "all" // after rename, merge everything then migrate
		}
		plan := planGroupedProjectConsolidation(g, answer, renameTarget)
		mergeCanonical, sources := plan.canonical, plan.sources
		for _, part := range plan.invalidSelections {
			fmt.Fprintf(os.Stderr, "  Invalid selection: %q (expected 1-%d)\n", part, len(g.Names))
			fmt.Println()
		}
		if len(sources) == 0 {
			fmt.Println("  Nothing to merge.")
			fmt.Println()
			continue
		}

		result, err := s.MergeProjects(sources, mergeCanonical)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Error merging: %v\n", err)
			fmt.Println()
			continue
		}
		if mergedRecordCount(result) == 0 {
			fmt.Printf("  Nothing merged into %q: the store moved no records for the %d selected project(s).\n",
				mergeCanonical, len(sources))
		} else {
			fmt.Printf("  Merged: %d obs, %d sessions, %d prompts\n",
				result.ObservationsUpdated, result.SessionsUpdated, result.PromptsUpdated)
			reportUnmergedSources(sources, result)
		}

		if plan.renameTarget != "" && plan.renameTarget != mergeCanonical {
			migrateResult, err := s.MigrateProject(mergeCanonical, plan.renameTarget)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  Error renaming %q → %q: %v\n", mergeCanonical, plan.renameTarget, err)
				fmt.Println()
				continue
			}
			fmt.Printf("  Renamed %q → %q: %d obs, %d sessions, %d prompts\n",
				mergeCanonical, plan.renameTarget,
				migrateResult.ObservationsUpdated, migrateResult.SessionsUpdated, migrateResult.PromptsUpdated)
		}
		fmt.Println()
	}
}

func cmdProjectsPrune(cfg store.Config) {
	dryRun := false
	pathsOnly := false
	for i := 3; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--dry-run":
			dryRun = true
		case "--paths-only":
			pathsOnly = true
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
	}
	defer s.Close()

	allStats, err := s.ListProjectsWithStats("")
	if err != nil {
		fatal(err)
	}

	// Find projects with 0 observations.
	var candidates []store.ProjectStats
	for _, ps := range allStats {
		if ps.ObservationCount != 0 || (pathsOnly && !isPathLikeProjectName(ps.Name)) {
			continue
		}
		candidates = append(candidates, ps)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })

	if len(candidates) == 0 {
		if pathsOnly {
			fmt.Println("No path-named projects to prune.")
			return
		}
		fmt.Println("No empty projects to prune.")
		return
	}

	fmt.Printf("Found %d project(s) with 0 observations:\n\n", len(candidates))
	for i, ps := range candidates {
		fmt.Printf("  [%d] %-30s %3d sessions  %3d prompts\n", i+1, ps.Name, ps.SessionCount, ps.PromptCount)
	}

	if dryRun {
		fmt.Printf("\n[dry-run] Would prune %d project(s)\n", len(candidates))
		return
	}

	fmt.Printf("\nSelect which to prune (comma-separated numbers, 'all', or 'none'): ")
	var answer string
	scanInputLine(&answer)
	answer = strings.TrimSpace(strings.ToLower(answer))

	if answer == "none" || answer == "n" || answer == "" {
		fmt.Println("Cancelled.")
		return
	}

	var selected []store.ProjectStats
	if answer == "all" || answer == "a" {
		selected = candidates
	} else {
		for _, part := range strings.Split(answer, ",") {
			part = strings.TrimSpace(part)
			idx := 0
			if _, err := fmt.Sscanf(part, "%d", &idx); err != nil || idx < 1 || idx > len(candidates) {
				fmt.Fprintf(os.Stderr, "Invalid selection: %q (expected 1-%d)\n", part, len(candidates))
				return
			}
			selected = append(selected, candidates[idx-1])
		}
	}

	if len(selected) == 0 {
		fmt.Println("Nothing selected.")
		return
	}

	totalSessions := int64(0)
	totalPrompts := int64(0)
	successful := 0
	for _, ps := range selected {
		result, err := storePruneProject(s, ps.Name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error pruning %q: %v\n", ps.Name, err)
			continue
		}
		successful++
		totalSessions += result.SessionsDeleted
		totalPrompts += result.PromptsDeleted
	}

	fmt.Printf("\nPruned %d project(s): %d sessions, %d prompts removed.\n", successful, totalSessions, totalPrompts)
}

func cmdInit() {
	var (
		force       bool
		projectName string
	)

	args := os.Args[2:]
	for i := 0; i < len(args); i++ {
		token := args[i]
		switch {
		case token == "-h" || token == "--help" || token == "help":
			fmt.Println("usage: engram init [project_name] [--force]")
			return
		case token == "-f" || token == "--force":
			force = true
		case strings.HasPrefix(token, "-"):
			fmt.Fprintf(os.Stderr, "engram: unknown flag: %s\n\nusage: engram init [project_name] [--force]\n", token)
			exitFunc(1)
			return
		default:
			if projectName == "" {
				projectName = token
			} else {
				fmt.Fprintf(os.Stderr, "engram: unexpected argument: %s\n\nusage: engram init [project_name] [--force]\n", token)
				exitFunc(1)
				return
			}
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		fatal(fmt.Errorf("get current directory: %w", err))
		return
	}

	if projectName == "" {
		projectName = filepath.Base(cwd)
	}

	trimmed := strings.TrimSpace(projectName)
	if trimmed == "" {
		fatal(errors.New("project name is required"))
		return
	}
	if strings.ContainsAny(trimmed, `/\\`) {
		fatal(errors.New("project name must be a name, not a path"))
		return
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			fatal(errors.New("project name contains control characters"))
			return
		}
	}

	data := map[string]string{
		"project_name": trimmed,
	}
	bytes, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		fatal(fmt.Errorf("marshal config: %w", err))
		return
	}
	bytes = append(bytes, '\n')

	if err := writeInitConfig(cwd, bytes, force); err != nil {
		fatal(err)
		return
	}

	fmt.Printf("Initialized Engram project %q in .engram/config.json\n", trimmed)
}

func isPathLikeProjectName(name string) bool {
	return strings.ContainsAny(name, `/\`)
}

// cmdSetup classifies os.Args[2:] with a two-pass, order-independent
// algorithm. The FIRST pass scans every token and only
// accumulates classification state — it never dispatches mid-loop. This
// guarantees a token like --protocol=<v> is always parsed regardless of
// what precedes it (e.g. an earlier unrecognized hyphen-prefixed token no
// longer short-circuits the loop before later tokens are read). The SECOND
// pass dispatches once, in a fixed priority order, using the fully
// accumulated state: helpSeen > extraBareSeen > unknownFlagSeen > slug
// present > protocol-only > no args.
func cmdSetup(cfg store.Config) {
	args := os.Args[2:]

	var (
		helpSeen          bool
		protocolRaw       string
		protocolFlag      bool
		mcpOnly           bool
		allowMemoryWrites bool
		nativePrompt      string
		nativePromptSeen  bool
		windowsGuard      string
		windowsGuardSeen  bool
		slug              string
		slugSeen          bool
		extraBareSeen     bool
		unknownFlagSeen   bool
	)

	for i := 0; i < len(args); i++ {
		token := args[i]
		switch {
		case token == "--help" || token == "-h" || token == "help":
			helpSeen = true
		case token == "--protocol":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				protocolRaw = args[i+1]
				i++
			} else {
				// Dangling --protocol: either it's the last token, or the
				// next token is itself a flag (e.g. `--protocol --help`).
				// Do NOT consume the next token as the value — leave it to
				// be classified normally on the next iteration so
				// `--protocol --help` still shows usage.
				protocolRaw = ""
			}
			protocolFlag = true
		case strings.HasPrefix(token, "--protocol="):
			protocolRaw = strings.TrimPrefix(token, "--protocol=")
			protocolFlag = true
		case token == "--allow-memory-writes":
			allowMemoryWrites = true
		case token == "--mcp-only":
			mcpOnly = true
		case token == "--native-windows-prompt" || strings.HasPrefix(token, "--native-windows-prompt="):
			unknownFlagSeen = unknownFlagSeen || nativePromptSeen
			nativePromptSeen = true
			nativePrompt = strings.TrimPrefix(token, "--native-windows-prompt=")
		case token == "--windows-pretooluse" || strings.HasPrefix(token, "--windows-pretooluse="):
			unknownFlagSeen = unknownFlagSeen || windowsGuardSeen
			windowsGuardSeen = true
			windowsGuard = strings.TrimPrefix(token, "--windows-pretooluse=")
		case strings.HasPrefix(token, "-"):
			// Unrecognized hyphen-prefixed token: record it but keep
			// scanning so a --protocol appearing later is still parsed
			// (regression fix).
			unknownFlagSeen = true
		default:
			if slugSeen {
				extraBareSeen = true
			} else {
				slug = token
				slugSeen = true
			}
		}
	}

	switch {
	case helpSeen:
		printSetupUsage()
		return
	case nativePromptSeen || windowsGuardSeen:
		if slug != "claude-code" || mcpOnly || allowMemoryWrites || protocolFlag || extraBareSeen || unknownFlagSeen ||
			(nativePrompt != "enable" && nativePrompt != "disable") ||
			(windowsGuardSeen && (nativePrompt != "enable" || windowsGuard != "extended")) {
			fatal(fmt.Errorf("usage: engram setup claude-code --native-windows-prompt=enable|disable [--windows-pretooluse=extended with enable]"))
			return
		}
		if windowsGuardSeen {
			if err := setupSetClaudeWindowsExtendedGuard(); err != nil {
				fatal(err)
				return
			}
			fmt.Println("Claude Code Windows native prompt hook and extended PreToolUse deadline enabled.")
			return
		}
		if err := setupSetClaudeWindowsNativePrompt(nativePrompt == "enable"); err != nil {
			fatal(err)
			return
		}
		if nativePrompt == "enable" {
			fmt.Println("Claude Code Windows native prompt hook enabled.")
		} else {
			fmt.Println("Claude Code Windows native prompt hook disabled.")
		}
		return
	case allowMemoryWrites && (!slugSeen || slug != "claude-code" || mcpOnly || extraBareSeen || unknownFlagSeen):
		fatal(fmt.Errorf("--allow-memory-writes requires claude-code and cannot be combined with --mcp-only, unknown flags or extra arguments"))
		return
	case mcpOnly:
		if extraBareSeen || unknownFlagSeen || protocolFlag {
			fatal(fmt.Errorf("--mcp-only cannot be combined with --protocol, unknown flags or extra arguments"))
			return
		}
		message, err := setupEnsureMCPOnly(slug)
		if err != nil {
			fatal(err)
			return
		}
		fmt.Println(message)
		return
	case extraBareSeen:
		fmt.Fprintln(os.Stderr, "usage: engram setup [<agent>] [--protocol=slim|full]")
		exitFunc(1)
		return
	case unknownFlagSeen:
		// Preserve the legacy fallback to the interactive menu (keeps
		// TestCmdSetupHyphenArgFallsBackToInteractive green), but forward
		// the already-parsed --protocol mode (if any) instead of dropping
		// it, regardless of the unknown flag's position.
		mode := ""
		if protocolFlag {
			mode = resolveProtocolModeFlag(protocolRaw)
		}
		cmdSetupInteractive(cfg, mode)
		return
	case slugSeen:
		result, err := setupInstallAgent(slug)
		if err != nil {
			fatal(err)
			return
		}
		if allowMemoryWrites {
			if !result.MCPConfigured {
				fatal(fmt.Errorf("--allow-memory-writes requires successful Claude Code MCP registration; no permissions added"))
				return
			}
			if err := setupAddClaudeCodeMemoryWriteAllowlist(); err != nil {
				fatal(err)
				return
			}
		}
		if protocolFlag {
			mode := resolveProtocolModeFlag(protocolRaw)
			applyProtocolMode(cfg, slug, mode)
			warnIfClaudeCodeSlimUnverified(slug, mode)
		}
		fmt.Printf("✓ Installed %s plugin (%d files)\n", result.Agent, result.Files)
		fmt.Printf("  → %s\n", result.Destination)
		printPostInstallWithMemoryWrites(result, allowMemoryWrites)
	default:
		// No slug: interactive menu. Mode (if any) applies to whichever
		// slug the user selects.
		mode := ""
		if protocolFlag {
			mode = resolveProtocolModeFlag(protocolRaw)
		}
		cmdSetupInteractive(cfg, mode)
	}
}

// cmdSetupInteractive renders the agent picker and installs the chosen
// agent. mode is the already-resolved --protocol value ("slim"/"full") from
// a slug-less invocation, or "" when --protocol was not given at all.
func cmdSetupInteractive(cfg store.Config, mode string) {
	agents := setupSupportedAgents()

	fmt.Println("engram setup — Install agent plugin")
	fmt.Println()
	fmt.Println("Which agent do you want to set up?")
	fmt.Println()

	for i, a := range agents {
		fmt.Printf("  [%d] %s\n", i+1, a.Description)
		fmt.Printf("      Install to: %s\n\n", a.InstallDir)
	}

	fmt.Print("Enter choice (1-", len(agents), "): ")
	var input string
	scanInputLine(&input)

	choice, err := strconv.Atoi(strings.TrimSpace(input))
	if err != nil || choice < 1 || choice > len(agents) {
		fmt.Fprintln(os.Stderr, "Invalid choice.")
		exitFunc(1)
	}

	selected := agents[choice-1]
	fmt.Printf("\nInstalling %s plugin...\n", selected.Name)

	result, err := setupInstallAgent(selected.Name)
	if err != nil {
		fatal(err)
	}
	if mode != "" {
		applyProtocolMode(cfg, selected.Name, mode)
		warnIfClaudeCodeSlimUnverified(selected.Name, mode)
	}

	fmt.Printf("✓ Installed %s plugin (%d files)\n", result.Agent, result.Files)
	fmt.Printf("  → %s\n", result.Destination)
	printPostInstall(result)
}

// printSetupUsage prints `engram setup --help` output. Its Flags section
// MUST contain the literal "--protocol" (Guarantee 1); it must never read
// stdin (Guarantee 2 — safe under a detached/non-TTY stdin).
func printSetupUsage() {
	fmt.Println("usage: engram setup [<agent>] [--protocol=slim|full]")
	fmt.Println()
	fmt.Println("Install an agent plugin (claude-code, opencode, codex, ...).")
	fmt.Println("Claude Code: already-installed engram@engram is updated at user scope; update failures fail setup.")
	fmt.Println("Without <agent>, shows an interactive menu.")
	fmt.Println()
	fmt.Println("Flags:")
	fmt.Println("  --protocol=<slim|full>  Set the session-start protocol verbosity for the")
	fmt.Println("                          installed agent slug (default: full). Unknown or")
	fmt.Println("                          missing values fall back to full with a warning.")
	fmt.Println("                          slim currently only takes effect for claude-code,")
	fmt.Println("                          and only with a clean tagged engram release >= 1.4.0.")
	fmt.Println("                          Claude Code slim also requires Engram plugin >= 0.1.1;")
	fmt.Println("                          setup warns, but continues, when it cannot verify it.")
	fmt.Println("  --allow-memory-writes  Claude Code only: explicitly allow the finite memory-write")
	fmt.Println("                          tool set for both MCP prefixes, without reading stdin.")
	fmt.Println("                          Bypasses prompts and auto-mode classification for these tools;")
	fmt.Println("                          excludes mem_delete and mem_merge_projects. Session checks remain.")
	fmt.Println("                          Cannot be combined with --mcp-only.")
	fmt.Println("  --mcp-only              Register local stdio for claude-code, codex or opencode.")
	fmt.Println("                          Fresh entries use core; existing selections are retained.")
	fmt.Println("  --native-windows-prompt=enable|disable")
	fmt.Println("                          Windows Claude Code only. Select the native prompt hook")
	fmt.Println("                          or return to Bash in the managed user plugin.")
	fmt.Println("  --windows-pretooluse=extended")
	fmt.Println("                          With --native-windows-prompt=enable, allow 10 seconds")
	fmt.Println("                          for Claude and 7 seconds for Engram session confirmation.")
	fmt.Println("  --help, -h              Show this help and exit.")
}

// resolveProtocolModeFlag normalizes a --protocol value to "slim" or "full".
// Unknown or empty values fall back to "full" with a non-fatal stderr
// warning — an invalid --protocol value never fails `engram setup`.
func resolveProtocolModeFlag(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case setup.ProtocolModeSlim:
		return setup.ProtocolModeSlim
	case setup.ProtocolModeFull:
		return setup.ProtocolModeFull
	default:
		fmt.Fprintf(os.Stderr, "warning: unknown --protocol value %q, defaulting to full\n", raw)
		return setup.ProtocolModeFull
	}
}

// applyProtocolMode persists the resolved protocol mode for slug, using the
// SAME cfg.DataDir main() resolved (ENGRAM_DATA_DIR override included) so the
// `protocol-mode` subcommand's read path matches this write path (JD-005). A
// write failure is reported as a non-fatal warning — it never fails setup.
func applyProtocolMode(cfg store.Config, slug, mode string) {
	if err := setup.WriteProtocolMode(cfg.DataDir, slug, mode); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not persist protocol mode: %v\n", err)
	}

	classification := classifyProtocolVersion(version)
	if mode != setup.ProtocolModeSlim || classification == protocolVersionSupported {
		return
	}

	if classification == protocolVersionBelowFloor {
		fmt.Fprintf(os.Stderr, "warning: slim will remain full: engram %q is below 1.4.0; install a clean tagged release at or above 1.4.0.\n", strings.TrimSpace(version))
		return
	}
	fmt.Fprintf(os.Stderr, "warning: slim will remain full: engram %q is not a clean tagged release; install a clean tagged release at or above 1.4.0.\n", strings.TrimSpace(version))
}

func warnIfClaudeCodeSlimUnverified(slug, mode string) {
	if slug != "claude-code" || mode != setup.ProtocolModeSlim {
		return
	}
	if err := setupVerifyClaudeCodeSlim(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: unable to verify the Claude Code Engram plugin supports --protocol=slim (requires plugin 0.1.1+): %v\n", err)
		fmt.Fprintln(os.Stderr, "  Update the plugin through your normal Claude Code plugin update path, then restart Claude Code.")
		fmt.Fprintln(os.Stderr, "  Session-only plugins loaded with `claude --plugin-dir ...` cannot be detected by this check.")
	}
}

// cmdProtocolMode implements `engram protocol-mode <slug>`: prints "slim" to
// stdout ONLY when the persisted mode for slug is "slim" AND the running
// binary's version meets the slim floor (>= 1.4.0); any other case
// (unrecognized slug, missing/corrupted mode file, version below floor,
// unparseable version) prints "full". All branching lives here in Go so it
// runs under `go test` — the Claude Code hook scripts only read this single
// line of stdout.
func cmdProtocolMode(cfg store.Config) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: engram protocol-mode <slug>")
		exitFunc(1)
		return
	}
	slug := os.Args[2]

	mode := setup.ReadProtocolMode(cfg.DataDir, slug)
	if mode == setup.ProtocolModeSlim && meetsProtocolVersionFloor(version) {
		fmt.Println(setup.ProtocolModeSlim)
		return
	}
	fmt.Println(setup.ProtocolModeFull)
}

// protocolVersionFloor is the minimum engram version required to honor a
// persisted "slim" protocol-mode: the slim status block relies on the
// MCP serverInstructions duplication fix shipped in this release.
var protocolVersionFloor = [3]int{1, 4, 0}

type protocolVersionClassification uint8

const (
	protocolVersionUnsupported protocolVersionClassification = iota
	protocolVersionBelowFloor
	protocolVersionSupported
)

// classifyProtocolVersion distinguishes clean releases that can use slim from
// releases below the floor and development, pseudo, dirty, or other non-release
// build versions. Legacy numeric versions such as "1.4" remain supported.
func classifyProtocolVersion(v string) protocolVersionClassification {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	segments := strings.Split(v, ".")
	if len(segments) < 2 || len(segments) > 3 {
		return protocolVersionUnsupported
	}

	var parts [3]int
	for i, segment := range segments {
		if segment == "" {
			return protocolVersionUnsupported
		}
		n, err := strconv.Atoi(segment)
		if err != nil || n < 0 {
			return protocolVersionUnsupported
		}
		parts[i] = n
	}

	for i := 0; i < 3; i++ {
		if parts[i] != protocolVersionFloor[i] {
			if parts[i] > protocolVersionFloor[i] {
				return protocolVersionSupported
			}
			return protocolVersionBelowFloor
		}
	}
	return protocolVersionSupported
}

// meetsProtocolVersionFloor reports whether v is a clean release at or above
// protocolVersionFloor. Unsupported versions fall back to "full".
func meetsProtocolVersionFloor(v string) bool {
	return classifyProtocolVersion(v) == protocolVersionSupported
}

// printPostInstall prints the agent-specific next steps after a successful
// setup run, including MCP registration status and allowlist prompts.
func printPostInstall(result *setup.Result) {
	printPostInstallWithMemoryWrites(result, false)
}

// memoryWritesAllowed means the explicit, bounded settings write already succeeded.
func printPostInstallWithMemoryWrites(result *setup.Result, memoryWritesAllowed bool) {
	switch result.Agent {
	case "opencode":
		fmt.Println("\nNext steps:")
		if result.MCPConfigured {
			fmt.Println("  1. Configuration written: the OpenCode plugin and Engram MCP registration.")
		} else {
			fmt.Println("  1. Plugin written, but Engram MCP registration needs the manual configuration shown above.")
		}
		fmt.Println("  2. Restart OpenCode, then run `opencode mcp list` to confirm that OpenCode reports Engram connected.")
		fmt.Println("  3. Start a new OpenCode agent session and confirm it can use an `engram_mem_*` tool before relying on Engram.")
		fmt.Println("     Setup and server connectivity checks cannot verify tool exposure in the active agent session.")
		fmt.Println("  4. The plugin auto-starts the Engram HTTP server when needed.")
		if result.TUIPluginEnabled {
			fmt.Println("\nAlso enabled: opencode-subagent-statusline in tui.json — sub-agent activity in the sidebar/footer.")
		}
	case "pi":
		fmt.Println("\nNext steps:")
		fmt.Println("  1. Restart Pi so packages and MCP config are reloaded")
		fmt.Println("  2. Verify with: pi list")
	case "claude-code":
		if memoryWritesAllowed {
			fmt.Println("  Claude Code memory-write permissions added for both Engram MCP prefixes.")
			fmt.Println("  These tools bypass permission prompts and the auto-mode classifier; session checks still apply.")
			fmt.Println("  mem_delete and mem_merge_projects were not added; existing permissions remain unchanged.")
		} else {
			// Offer to add engram tools to the permissions allowlist
			fmt.Printf("\nAdd engram tools to %s allowlist?\n", setup.ClaudeCodeSettingsPath())
			fmt.Print("This prevents Claude Code from asking permission on every tool call.\n")
			fmt.Print("Add to allowlist? (y/N): ")
			var answer string
			// EOF or unreadable input leaves the default decision as no consent.
			_, _ = scanInputLine(&answer)
			answer = strings.TrimSpace(strings.ToLower(answer))
			if answer == "y" || answer == "yes" {
				if err := setupAddClaudeCodeAllowlist(); err != nil {
					fmt.Fprintf(os.Stderr, "  warning: could not update allowlist: %v\n", err)
					fmt.Fprintf(os.Stderr, "  You can add them manually to permissions.allow in %s\n", setup.ClaudeCodeSettingsPath())
				} else {
					fmt.Println("  ✓ Engram tools added to allowlist")
				}
			} else {
				fmt.Printf("  Skipped. You can add them later to permissions.allow in %s\n", setup.ClaudeCodeSettingsPath())
			}
		}

		fmt.Println("\nNext steps:")
		fmt.Println("  1. Restart Claude Code — the plugin is active immediately")
		fmt.Println("  2. Verify with: claude plugin list")
		if result.MCPConfigured {
			fmt.Printf("  3. Claude CLI registered the user MCP server in %s using an absolute binary path\n", setup.ClaudeCodeUserMCPPath())
			fmt.Println("     If the binary moves, run: claude mcp remove engram --scope user")
			fmt.Println("     Then re-run: engram setup claude-code")
		} else {
			fmt.Println("  3. MCP configuration was not written. Re-run 'engram setup claude-code' after resolving the reported error.")
		}
	default:
		// Every other agent's "next steps" are declared as data in the registry,
		// so the message is rendered generically instead of one case per agent.
		printNextSteps(setup.PostInstallSteps(result.Agent))
	}
}

// printNextSteps renders a numbered "Next steps" list, or nothing when empty.
func printNextSteps(steps []string) {
	if len(steps) == 0 {
		return
	}
	fmt.Println("\nNext steps:")
	for i, step := range steps {
		fmt.Printf("  %d. %s\n", i+1, step)
	}
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

func printUsage() {
	fmt.Print(usageText())
}

func usageText() string {
	return fmt.Sprintf(`engram v%s — Persistent memory for AI coding agents

Usage:
  engram <command> [arguments]

Commands:
  serve [port]       Start HTTP API server (default: 7437)
  serve --session-owned  Private ephemeral HTTP server; requires ENGRAM_TOKEN, stops on stdin EOF
  run [-d] [-p PORT]  Start the HTTP API daemon; -d detaches to the background, records
                     the pidfile under the data dir and prints PID and port; without -d it
                     serves in the foreground exactly like serve
  ps                 Report daemon status: running (pid N) on port P / not running / unreachable
  stop               Stop the daemon tracked by the pidfile (graceful stop, then force)
  logs [-f]          Print the daemon log; -f follows it (Ctrl+C to exit)
  restart [-p PORT]  Stop the daemon if running, then start it detached again
  mcp [--tools=PROFILE] [--project NAME]
                     Start MCP server (stdio transport, for any AI agent)
                        Profiles: agent (%d tools), admin (%d tools), all (default, %d)
                       Core: --tools=core (6 tools) or ENGRAM_PROFILE=core for the host
                       Combine: --tools=agent,admin or pick individual tools
                       Example: engram mcp --tools=agent
                       --project NAME  Set process-level default project (overrides cwd detection).
                                       Also accepted as ENGRAM_PROJECT=NAME env var.
                       ENGRAM_MEM_SAVE_TIMING=1  Log mem_save stage timings to stderr (off by default).
  tui                Launch interactive terminal UI
  test [suite] [--quick] [--json]
                     Run isolated local reliability and performance self-tests
                       suites: reliability, performance (default: both)
  migrate-copy --data-dir <absolute-source> --output-dir <new-absolute-destination> --confirm-quiescent --json
                     Copy a stopped store completely and migrate only the copy; see docs/bundled-upgrade.md
  compatibility --data-dir <absolute-directory> --json
                     Read-only offline store observation (JSON). It never opens, migrates or repairs
                     the store, and never authorizes automatic opening; see README
  search <query>     Search memories [--type TYPE] [--project PROJECT|--all] [--scope SCOPE] [--org ORG] [--limit N] [--match all|any] [--full] [--json]
  save <title> <msg> Save a memory; <msg> - reads it from stdin  [--type TYPE] [--project PROJECT] [--scope SCOPE] [--org ORG] [--topic KEY]
                       --topic KEY  Save again with the same key to revise that memory instead of adding one
  delete <obs_id>... Delete one or more observations [--hard] (soft-delete by default; --hard removes permanently)
  delete session <id>
                     Delete a session by ID (session must have no observations)
  delete prompt <id>
                     Delete a prompt by ID (permanent)
  delete project <name> [--hard]
                     Cascade-delete a project: soft-deletes observations (or hard if --hard),
                     removes prompts; with --hard also removes sessions
  timeline <obs_id>  Show chronological context around an observation [--before N] [--after N] [--project PROJECT|--all]
  get <ref>...       Print observations in full; <ref> is an id or topic:KEY[@PROJECT]
                     [--project P] [--max-chars N] [--json]
  update <ref>       Edit an observation [--title T] [--content TEXT|-] [--append TEXT|-] [--type T]
                     [--topic KEY] [--project P] [--find OLD --replace NEW]; - reads the text from stdin
  list               List recent observations [--project PROJECT|--all] [--type TYPE] [--limit N] [--json]
  pin <ref>          Pin an observation so context always includes it; unpin <obs_id> undoes it
  review             List memories whose review date has passed [--project PROJECT|--all] [--limit N] [--json]
  review mark <id>   Confirm a memory is still true: restarts its review date
  conflicts <sub>   Inspect and manage memory conflict relations
                       list     [--project P]  [--status S]  [--since RFC3339]  [--limit N]
                       show     <relation_id>
                       stats    [--project P]
                       scan     [--project P]  [--since RFC3339]  [--limit N]  [--cursor ID]
                                [--dry-run]  [--apply]  [--max-insert N]  [--semantic]  [--concurrency N]  [--timeout-per-call SECONDS]
                                [--max-semantic N]  [--yes]
                       deferred [--status S]  [--limit N]  [--inspect SYNC_ID]  [--replay]
  doctor             Run read-only operational diagnostics [--json] [--project P] [--check CODE]
                       repair --project P --check CODE (--plan|--dry-run|--apply)
                       repair mutates state: only --apply writes.
  context [project] [--project PROJECT|--all] [--scope SCOPE] [--older-history]
                     Show recent context from previous sessions
  stats [--project PROJECT|--all]
                     Show memory system statistics
  export [file] [--project PROJECT|--all]
                     Export memories to JSON (default: engram-export.json)
  import <file>      Import memories from a JSON export file
  init [name]        Initialize an Engram project (.engram/config.json) in current directory
                       --force, -f   Overwrite existing .engram/config.json
  hook resolve-hook-project
                     Inspect the absolute cwd in hook JSON on stdin without HTTP, database or binding writes
  projects list [--org ORG]
                     List all projects with observation, session, and prompt counts
  projects merge --from <source> --to <canonical> (--dry-run|--apply)
                     Preview or apply a legacy case, separator or Unicode normalization variant merge
  projects consolidate [--all] [--dry-run]
                     Merge similar project names into one canonical name
                       --all      Scan ALL projects for similar name groups
                       --dry-run  Preview what would be merged (no changes)
  projects prune [--dry-run] [--paths-only]
                     Remove projects with no observations
                       --dry-run     Preview projects without removing data
                       --paths-only  Limit pruning to project names containing / or \
  setup [agent]      Install/setup agent integration (opencode, pi, claude-code,
                     gemini-cli, codex, antigravity-cli, windsurf, qwen, kiro,
                     cursor, vscode-copilot, kilocode, kimi, commandcode)
  sync               Export new memories as compressed chunk to .engram/
                         --import   Import new chunks from .engram/ into local DB
                         --status   Show sync status
                         --project  Filter export to a specific project
                         --all      Export ALL projects (ignore directory-based filter)
		                 --cloud    Run sync against configured cloud endpoint (requires explicit --project)
                          --literal-project Skip URL decoding of explicit cloud project names
	  cloud <subcommand> Cloud integration commands (opt-in)
	                        status     Show cloud config status
	                        enroll     Enroll a project for cloud sync
	                        config     Set cloud server URL
	                        serve      Run cloud backend + dashboard
  obsidian-export [--project PROJECT|--all]
                     Export memories to an Obsidian-compatible markdown vault
                       --vault         Path to Obsidian vault root (required)
                        --project       Filter export to a single project (optional; cannot combine with --all)
                        --org           Filter export to a single org (optional)
                        --all           Export every project
                       --limit         Unsupported; rejected to protect complete reconciliation
                       --since         Export only observations after this date, e.g. 2026-01-01 (optional)
                       --force         Ignore incremental state, full re-export (optional)
                       --graph-config  Graph layout mode: preserve|force|skip (default: preserve)
                       --watch         Enable auto-sync mode (runs on interval until Ctrl+C)
                       --interval      Sync interval for --watch mode (default: 10m, minimum: 1m)

  version            Print version
  help               Show this help

Environment:
  ENGRAM_DATA_DIR    Engram CLI data directory. Empty or whitespace-only values use the
                     platform default; nonblank values are used as provided (default: ~/.engram)
  ENGRAM_PORT        Override HTTP server port (default: 7437)
  ENGRAM_PROJECT     Process-level default project override, applied by every entry point
                     with one precedence rule: explicit request project (engram save --project,
                     an MCP tool project argument) > process override (engram mcp --project,
                     then ENGRAM_PROJECT) > cwd detection.
                     For "engram save": owns the observation when --project is omitted.
                     For "engram serve": fallback for GET /sync/status with no project param.
                     For "engram mcp": sets DefaultProject, overriding cwd detection for all tools.
  ENGRAM_HTTP_TOKEN  Optional Bearer auth for local HTTP server (engram serve).
                     When set, the following routes require Authorization: Bearer <token>:
                       DELETE /sessions/{id}, DELETE /observations/{id}, DELETE /prompts/{id},
                       GET /export, POST /import
                     POST /projects/rescue-ownership and deprecated alias POST /projects/migrate
                       always require a configured token and matching Bearer credential; unset returns 503.
                     Comparison is constant-time. Token is read per-request (no restart needed).
                     Other routes remain open when unset (zero-config default).
  ENGRAM_TIMEZONE    Timezone for timestamp display in TUI and cloud dashboard.
                     Accepts any IANA zone name (e.g. America/New_York, Europe/Berlin).
                     Falls back to system local time when unset or invalid.
  ENGRAM_URL         Explicit nonblank URL selects client-local project inspection in native
                     Claude/Codex hooks, including loopback SSH tunnel URLs. Unset/blank
                     retains server resolution over local port/socket defaults. Registered
                     owners and server permission checks remain authoritative.
  ENGRAM_HOOK_SESSION_CONFIRMATION_TIMEOUT
                     Total inspection/HTTP budget for Claude/Codex PreToolUse (default: 4s).
                     Accepts a positive Go duration, e.g. 8s or 500ms; unset, blank,
                     invalid, or nonpositive values use 4s. Increase the host hook timeout
                     too, leaving time for process startup and verdict output.
                     Does not change Codex prompt capture or bypass session confirmation.
                     Mitigates slow confirmation; does not fix autosync latency.
  ENGRAM_AGENT_CLI   LLM runner for conflicts scan --semantic (claude or opencode)
  ENGRAM_NO_UPDATE_CHECK
                     Set to 1 to disable GitHub release update checks for every caller,
                     including the TUI; true, yes, and on are also accepted.
  ENGRAM_CLOUD_AUTOSYNC
                     Set to 1 to enable background autosync; also requires
                     ENGRAM_CLOUD_TOKEN and ENGRAM_CLOUD_SERVER
  ENGRAM_CLOUD_SERVER
                     Cloud server URL used by autosync and engram sync --cloud
  ENGRAM_DATABASE_URL
                     Postgres DSN for engram cloud serve
  ENGRAM_CLOUD_HOST  Bind host for engram cloud serve (default: 127.0.0.1)
  ENGRAM_CLOUD_MAX_PUSH_BYTES
                     Max cloud push payload bytes (default: 8388608)
  ENGRAM_CLOUD_TOKEN Bearer token required in authenticated cloud serve mode
  ENGRAM_CLOUD_INSECURE_NO_AUTH
                     Set to 1 ONLY for local insecure cloud serve mode (no auth)
                     Cannot be combined with ENGRAM_CLOUD_TOKEN
                     Cannot be combined with ENGRAM_CLOUD_ADMIN
  ENGRAM_CLOUD_ALLOWED_PROJECTS
                     Comma-separated project allowlist enforced by cloud server.
                     Required for cloud serve in BOTH token auth and insecure no-auth mode.
                     Use * to allow all projects (dev/internal deploys).
  ENGRAM_JWT_SECRET  Required in authenticated cloud serve mode (ENGRAM_CLOUD_TOKEN set);
                     must be explicitly set to a non-default value
  ENGRAM_CLOUD_ADMIN Optional admin-only dashboard token in authenticated mode
                     Ignored/rejected in insecure mode (ENGRAM_CLOUD_INSECURE_NO_AUTH=1)

MCP Configuration (add to your agent's config):
  {
    "mcp": {
      "engram": {
        "type": "stdio",
        "command": "engram",
        "args": ["mcp", "--tools=agent"]
      }
    }
  }
`, version, len(mcp.ProfileAgent), len(mcp.ProfileAdmin), len(mcp.ResolveTools("agent,admin")))
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "engram: %s\n", err)
	exitFunc(1)
}

// resolveHomeFallback tries platform-specific environment variables to find
// a home directory when os.UserHomeDir() fails. This commonly happens on
// Windows when engram is launched as an MCP subprocess without full env
// propagation.
func resolveHomeFallback() string {
	// Windows: try common env vars that might be set even when
	// %USERPROFILE% is missing.
	for _, env := range []string{"USERPROFILE", "HOME", "LOCALAPPDATA"} {
		if v := os.Getenv(env); v != "" {
			if env == "LOCALAPPDATA" {
				// LOCALAPPDATA is C:\Users\<user>\AppData\Local — go up two levels.
				parent := filepath.Dir(filepath.Dir(v))
				if parent != "." && parent != v {
					return parent
				}
			}
			return v
		}
	}

	// Unix: $HOME should always work, but try passwd-style fallback.
	if v := os.Getenv("HOME"); v != "" {
		return v
	}

	return ""
}

// migrateOrphanedDB checks for engram databases that ended up in wrong
// locations (e.g. drive root on Windows when UserHomeDir failed silently)
// and moves them to the correct location if the correct location has no DB.
func migrateOrphanedDB(correctDir string) {
	correctDB := filepath.Join(correctDir, "engram.db")

	// If the correct DB already exists, nothing to migrate.
	if _, err := os.Stat(correctDB); err == nil {
		return
	}

	// Known wrong locations: relative ".engram" resolved from common roots.
	// On Windows this typically ends up at C:\.engram or D:\.engram.
	candidates := []string{
		filepath.Join(string(filepath.Separator), ".engram", "engram.db"),
	}

	// On Windows, check all drive letter roots.
	if filepath.Separator == '\\' {
		for _, drive := range "CDEFGHIJ" {
			candidates = append(candidates,
				filepath.Join(string(drive)+":\\", ".engram", "engram.db"),
			)
		}
	}

	for _, candidate := range candidates {
		if candidate == correctDB {
			continue
		}
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}

		// Found an orphaned DB — migrate it.
		log.Printf("[engram] found orphaned database at %s, migrating to %s", candidate, correctDB)

		if err := os.MkdirAll(correctDir, 0755); err != nil {
			log.Printf("[engram] migration failed (create dir): %v", err)
			return
		}

		// Move DB and WAL/SHM files if they exist.
		for _, suffix := range []string{"", "-wal", "-shm"} {
			src := candidate + suffix
			dst := correctDB + suffix
			if _, statErr := os.Stat(src); statErr != nil {
				continue
			}
			if renameErr := os.Rename(src, dst); renameErr != nil {
				log.Printf("[engram] migration failed (move %s): %v", filepath.Base(src), renameErr)
				return
			}
		}

		// Clean up empty orphaned directory.
		orphanDir := filepath.Dir(candidate)
		entries, _ := os.ReadDir(orphanDir)
		if len(entries) == 0 {
			os.Remove(orphanDir)
		}

		log.Printf("[engram] migration complete — memories recovered")
		return
	}
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}
