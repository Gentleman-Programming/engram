package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/autosync"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudserver"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/constants"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/remote"
	"github.com/Gentleman-Programming/engram/v3/internal/mcp"
	engramsrv "github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/setup"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
	"github.com/Gentleman-Programming/engram/v3/internal/tui"
	versioncheck "github.com/Gentleman-Programming/engram/v3/internal/version"

	tea "github.com/charmbracelet/bubbletea"
	mcpserver "github.com/mark3labs/mcp-go/server"
	_ "modernc.org/sqlite"
)

type exitCode int

type stubCloudAutosyncManager struct {
	onRun    func()
	notified int
}

type stubCloudRuntimeServer struct {
	started bool
	err     error
}

type stubManifestReader struct {
	manifest *engramsync.Manifest
	err      error
}

func (s stubManifestReader) ReadManifest(context.Context, string) (*engramsync.Manifest, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.manifest != nil {
		return s.manifest, nil
	}
	return &engramsync.Manifest{}, nil
}

func (s *stubCloudRuntimeServer) Start(*cloudserver.StartupListener) error {
	s.started = true
	return s.err
}

func (m *stubCloudAutosyncManager) Run(ctx context.Context) {
	if m.onRun != nil {
		m.onRun()
	}
	<-ctx.Done()
}

func (m *stubCloudAutosyncManager) NotifyDirty() {
	m.notified++
}

func (m *stubCloudAutosyncManager) Status() cloudSyncStatus {
	return cloudSyncStatus{Phase: "idle"}
}

func captureOutputAndRecover(t *testing.T, fn func()) (stdout string, stderr string, recovered any) {
	t.Helper()

	oldOut := os.Stdout
	oldErr := os.Stderr

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}

	os.Stdout = outW
	os.Stderr = errW

	func() {
		defer func() {
			recovered = recover()
		}()
		fn()
	}()

	_ = outW.Close()
	_ = errW.Close()
	os.Stdout = oldOut
	os.Stderr = oldErr

	outBytes, err := io.ReadAll(outR)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	errBytes, err := io.ReadAll(errR)
	if err != nil {
		t.Fatalf("read stderr: %v", err)
	}

	return string(outBytes), string(errBytes), recovered
}

func stubExitWithPanic(t *testing.T) {
	t.Helper()
	old := exitFunc
	exitFunc = func(code int) { panic(exitCode(code)) }
	t.Cleanup(func() { exitFunc = old })
}

func TestMainDataDirEnvBlankUsesDefault(t *testing.T) {
	stubExitWithPanic(t)

	oldStoreDefaultConfig := storeDefaultConfig
	t.Cleanup(func() { storeDefaultConfig = oldStoreDefaultConfig })

	oldCheckForUpdates := checkForUpdates
	checkForUpdates = func(string) versioncheck.CheckResult { return versioncheck.CheckResult{} }
	t.Cleanup(func() { checkForUpdates = oldCheckForUpdates })

	cwd := t.TempDir()
	withCwd(t, cwd)

	explicitDataDir := " explicit-data-dir "
	if runtime.GOOS == "windows" {
		// Windows does not preserve trailing spaces in directory names.
		explicitDataDir = " explicit-data-dir"
	}

	tests := []struct {
		name          string
		unsetEnv      bool
		envValue      string
		createDataDir bool
		wantDataDir   func(defaultDir string) string
	}{
		{
			name:        "absent uses default",
			unsetEnv:    true,
			wantDataDir: func(defaultDir string) string { return defaultDir },
		},
		{
			name:        "empty uses default",
			envValue:    "",
			wantDataDir: func(defaultDir string) string { return defaultDir },
		},
		{
			name:        "whitespace only uses default",
			envValue:    " \t\n ",
			wantDataDir: func(defaultDir string) string { return defaultDir },
		},
		{
			name:          "explicit path is preserved",
			envValue:      explicitDataDir,
			createDataDir: true,
			wantDataDir:   func(string) string { return filepath.Join(cwd, explicitDataDir) },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defaultDir := filepath.Join(t.TempDir(), "default")
			storeDefaultConfig = func() (store.Config, error) {
				return store.Config{DataDir: defaultDir}, nil
			}

			if tc.unsetEnv {
				previous, wasSet := os.LookupEnv("ENGRAM_DATA_DIR")
				if err := os.Unsetenv("ENGRAM_DATA_DIR"); err != nil {
					t.Fatalf("unset ENGRAM_DATA_DIR: %v", err)
				}
				t.Cleanup(func() {
					if wasSet {
						_ = os.Setenv("ENGRAM_DATA_DIR", previous)
						return
					}
					_ = os.Unsetenv("ENGRAM_DATA_DIR")
				})
			} else {
				t.Setenv("ENGRAM_DATA_DIR", tc.envValue)
			}

			wantDataDir := tc.wantDataDir(defaultDir)
			if tc.createDataDir {
				if err := os.MkdirAll(wantDataDir, 0o755); err != nil {
					t.Fatalf("create explicit data directory: %v", err)
				}
			}

			withArgs(t, "engram", "instance-id")
			stdout, stderr, recovered := captureOutputAndRecover(t, main)
			if recovered != nil || stderr != "" {
				t.Fatalf("instance-id should succeed, panic=%v stderr=%q", recovered, stderr)
			}

			id := strings.TrimSpace(stdout)
			if len(id) != 32 {
				t.Fatalf("instance ID length = %d, want 32: %q", len(id), id)
			}
			for _, char := range id {
				if char < '0' || char > '9' && char < 'a' || char > 'f' {
					t.Fatalf("instance ID = %q, want lowercase hex", id)
				}
			}

			if _, err := os.Stat(filepath.Join(wantDataDir, ".instance-id")); err != nil {
				t.Fatalf("instance ID file in expected data directory: %v", err)
			}
		})
	}
}

func stubRuntimeHooks(t *testing.T) {
	t.Helper()
	oldStoreNew := storeNew
	oldNewHTTPServer := newHTTPServer
	oldListenLocalStartup := listenLocalStartup
	oldStartHTTP := startHTTP
	oldNewMCPServer := newMCPServer
	oldNewMCPServerWithTools := newMCPServerWithTools
	oldServeMCP := serveMCP
	oldNewTUIModel := newTUIModel
	oldNewTeaProgram := newTeaProgram
	oldRunTeaProgram := runTeaProgram
	oldSetupSupportedAgents := setupSupportedAgents
	oldSetupInstallAgent := setupInstallAgent
	oldScanInputLine := scanInputLine
	oldStoreSearch := storeSearch
	oldStoreAddObservation := storeAddObservation
	oldStoreTimeline := storeTimeline
	oldStoreFormatContext := storeFormatContext
	oldStoreStats := storeStats
	oldStoreExport := storeExport
	oldJSONMarshalIndent := jsonMarshalIndent
	oldSyncStatus := syncStatus
	oldSyncImport := syncImport
	oldSyncImportWithProgress := syncImportWithProgress
	oldSyncExport := syncExport
	oldNewCloudAutosyncManager := newCloudAutosyncManager
	oldCheckForUpdates := checkForUpdates
	oldCloudDaemonProbe := cloudDaemonProbe

	storeNew = store.New
	newHTTPServer = func(s *store.Store, _ int) *engramsrv.Server { return engramsrv.New(s, 0) }
	listenLocalStartup = func(int) (*engramsrv.LocalStartup, error) { return nil, nil }
	startHTTP = func(_ *engramsrv.Server) error { return nil }
	newMCPServer = func(s *store.Store) *mcpserver.MCPServer {
		return mcpserver.NewMCPServer("test", "0", mcpserver.WithRecovery())
	}
	newMCPServerWithTools = func(s *store.Store, allowlist map[string]bool) *mcpserver.MCPServer {
		return mcpserver.NewMCPServer("test", "0", mcpserver.WithRecovery())
	}
	serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error { return nil }
	newTUIModel = func(_ *store.Store) tui.Model { return tui.New(nil, "") }
	newTeaProgram = func(tea.Model, ...tea.ProgramOption) *tea.Program { return &tea.Program{} }
	runTeaProgram = func(*tea.Program) (tea.Model, error) { return nil, nil }
	setupSupportedAgents = setup.SupportedAgents
	setupInstallAgent = setup.Install
	scanInputLine = fmt.Scanln
	storeSearch = func(s *store.Store, query string, opts store.SearchOptions) ([]store.SearchResult, error) {
		return s.Search(query, opts)
	}
	storeAddObservation = func(s *store.Store, p store.AddObservationParams) (int64, error) {
		return s.AddObservation(p)
	}
	storeTimeline = func(s *store.Store, observationID int64, before, after int) (*store.TimelineResult, error) {
		return s.Timeline(observationID, before, after)
	}
	storeFormatContext = func(s *store.Store, project, scope string) (string, error) {
		return s.FormatContext(project, scope)
	}
	storeStats = func(s *store.Store) (*store.Stats, error) { return s.Stats() }
	storeExport = func(s *store.Store) (*store.ExportData, error) { return s.Export() }
	jsonMarshalIndent = json.MarshalIndent
	syncStatus = func(sy *engramsync.Syncer) (localChunks int, remoteChunks int, pendingImport int, err error) {
		return sy.Status()
	}
	syncImport = func(sy *engramsync.Syncer) (*engramsync.ImportResult, error) { return sy.Import() }
	syncImportWithProgress = func(sy *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
		return sy.ImportWithProgress(report)
	}
	syncExport = func(sy *engramsync.Syncer, createdBy, project string) (*engramsync.SyncResult, error) {
		return sy.Export(createdBy, project)
	}
	newCloudAutosyncManager = func(*store.Store, any) cloudAutosyncManager { return &stubCloudAutosyncManager{} }
	checkForUpdates = func(string) versioncheck.CheckResult {
		return versioncheck.CheckResult{Status: versioncheck.StatusUpToDate}
	}
	cloudDaemonProbe = func(_ context.Context, port int) daemonProbeResult {
		return daemonProbeResult{Status: daemonProbeRunning, Port: port}
	}

	t.Cleanup(func() {
		storeNew = oldStoreNew
		newHTTPServer = oldNewHTTPServer
		listenLocalStartup = oldListenLocalStartup
		startHTTP = oldStartHTTP
		newMCPServer = oldNewMCPServer
		newMCPServerWithTools = oldNewMCPServerWithTools
		serveMCP = oldServeMCP
		newTUIModel = oldNewTUIModel
		newTeaProgram = oldNewTeaProgram
		runTeaProgram = oldRunTeaProgram
		setupSupportedAgents = oldSetupSupportedAgents
		setupInstallAgent = oldSetupInstallAgent
		scanInputLine = oldScanInputLine
		storeSearch = oldStoreSearch
		storeAddObservation = oldStoreAddObservation
		storeTimeline = oldStoreTimeline
		storeFormatContext = oldStoreFormatContext
		storeStats = oldStoreStats
		storeExport = oldStoreExport
		jsonMarshalIndent = oldJSONMarshalIndent
		syncStatus = oldSyncStatus
		syncImport = oldSyncImport
		syncImportWithProgress = oldSyncImportWithProgress
		syncExport = oldSyncExport
		newCloudAutosyncManager = oldNewCloudAutosyncManager
		checkForUpdates = oldCheckForUpdates
		cloudDaemonProbe = oldCloudDaemonProbe
	})
}

func TestFatal(t *testing.T) {
	stubExitWithPanic(t)
	_, stderr, recovered := captureOutputAndRecover(t, func() {
		fatal(errors.New("boom"))
	})

	code, ok := recovered.(exitCode)
	if !ok || int(code) != 1 {
		t.Fatalf("expected exit code 1 panic, got %v", recovered)
	}
	if !strings.Contains(stderr, "engram: boom") {
		t.Fatalf("fatal stderr mismatch: %q", stderr)
	}
}

func TestCmdServeWiresBuildVersionIntoHealth(t *testing.T) {
	cfg := testConfig(t)
	stubRuntimeHooks(t)
	withArgs(t, "engram", "serve")
	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "")

	const buildVersion = "test-build-version"
	oldVersion := version
	version = buildVersion
	t.Cleanup(func() { version = oldVersion })

	checkedHealth := false
	startHTTP = func(srv *engramsrv.Server) error {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, req)

		if res.Code != http.StatusOK {
			t.Fatalf("health status=%d want=%d", res.Code, http.StatusOK)
		}
		var health struct {
			Version string `json:"version"`
		}
		if err := json.NewDecoder(res.Body).Decode(&health); err != nil {
			t.Fatalf("decode health response: %v", err)
		}
		if health.Version != buildVersion {
			t.Fatalf("health version=%q want=%q", health.Version, buildVersion)
		}
		checkedHealth = true
		return nil
	}

	cmdServe(cfg)
	if !checkedHealth {
		t.Fatal("cmdServe did not start the HTTP server")
	}
}

func TestCmdServeParsesPortAndErrors(t *testing.T) {
	cfg := testConfig(t)
	stubRuntimeHooks(t)

	tests := []struct {
		name      string
		envPort   string
		argPort   string
		wantPort  int
		startErr  error
		wantFatal bool
		wantError string
	}{
		{name: "default port", wantPort: 7437},
		{name: "env port", envPort: "8123", wantPort: 8123},
		{name: "arg overrides env", envPort: "8123", argPort: "9001", wantPort: 9001},
		{name: "invalid env keeps default", envPort: "nope", wantPort: 7437},
		{name: "invalid argument is rejected", envPort: "8123", argPort: "bad", wantPort: -1, wantFatal: true, wantError: "unknown serve argument"},
		{name: "start failure", wantPort: 7437, startErr: errors.New("listen failed"), wantFatal: true, wantError: "listen failed"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stubExitWithPanic(t)
			t.Setenv("ENGRAM_SOCKET", "")
			if tc.envPort != "" {
				t.Setenv("ENGRAM_PORT", tc.envPort)
			} else {
				t.Setenv("ENGRAM_PORT", "")
			}

			args := []string{"engram", "serve"}
			if tc.argPort != "" {
				args = append(args, tc.argPort)
			}
			withArgs(t, args...)

			seenPort := -1
			newHTTPServer = func(s *store.Store, port int) *engramsrv.Server {
				seenPort = port
				return engramsrv.New(s, 0)
			}
			startHTTP = func(_ *engramsrv.Server) error {
				return tc.startErr
			}

			_, stderr, recovered := captureOutputAndRecover(t, func() {
				if err := cmdServe(cfg); err != nil {
					fatal(err)
				}
			})

			if seenPort != tc.wantPort {
				t.Fatalf("port=%d want=%d", seenPort, tc.wantPort)
			}
			if tc.wantFatal {
				if _, ok := recovered.(exitCode); !ok {
					t.Fatalf("expected fatal exit, got %v", recovered)
				}
				if !strings.Contains(stderr, tc.wantError) {
					t.Fatalf("stderr missing expected error: %q", stderr)
				}
			} else if recovered != nil {
				t.Fatalf("expected no panic, got %v", recovered)
			}
		})
	}
}

func TestCmdServeAutosyncLifecycleGating(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)

	t.Run("local-only serve does not start autosync", func(t *testing.T) {
		cfg := testConfig(t)
		t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "")

		started := false
		newCloudAutosyncManager = func(*store.Store, any) cloudAutosyncManager {
			started = true
			return &stubCloudAutosyncManager{}
		}

		withArgs(t, "engram", "serve", "9011")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("local serve should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if started {
			t.Fatal("autosync manager must remain off for local-only serve")
		}
	})

	t.Run("cloud autosync env with token and server starts successfully", func(t *testing.T) {
		// REQ-210: inverted test — with valid config, serve starts WITHOUT fatal.
		cfg := testConfig(t)
		t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
		t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
		t.Setenv("ENGRAM_CLOUD_SERVER", "http://127.0.0.1:9999")

		withArgs(t, "engram", "serve", "9011")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
		// Must NOT call fatal / panic with exitCode.
		if _, ok := recovered.(exitCode); ok {
			t.Fatalf("expected serve to start without fatal, got exitCode panic; stderr=%q", stderr)
		}
		if strings.Contains(stderr, "cloud autosync is not available") {
			t.Fatalf("should not get autosync unavailability message; stderr=%q", stderr)
		}
	})
}

// serveWithAutosyncEnv runs cmdServe with the given autosync environment and
// reports how many managers were created and what was logged. It fails unless
// serve reaches the HTTP server and returns cleanly.
func serveWithAutosyncEnv(t *testing.T, enabled, token, serverURL string) (managers int, logged string) {
	t.Helper()
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", enabled)
	t.Setenv("ENGRAM_CLOUD_TOKEN", token)
	t.Setenv("ENGRAM_CLOUD_SERVER", serverURL)

	oldManager := newAutosyncManager
	t.Cleanup(func() { newAutosyncManager = oldManager })
	newAutosyncManager = func(*store.Store, autosync.CloudTransport, autosync.Config) startableAutosyncManager {
		managers++
		return &fakeStartableManager{}
	}
	served := false
	startHTTP = func(*engramsrv.Server) error { served = true; return nil }
	var diagnostic bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&diagnostic)
	t.Cleanup(func() { log.SetOutput(oldLog) })

	withArgs(t, "engram", "serve", "9111")
	var serveErr error
	_, stderr, recovered := captureOutputAndRecover(t, func() { serveErr = cmdServe(cfg) })
	if serveErr != nil || recovered != nil || !served {
		t.Fatalf("serve must continue: served=%v err=%v panic=%v stderr=%q", served, serveErr, recovered, stderr)
	}
	return managers, diagnostic.String()
}

func TestAutosyncEnvAbsent(t *testing.T) {
	// REQ-210: ENGRAM_CLOUD_AUTOSYNC not set → autosync does not start.
	managers, logged := serveWithAutosyncEnv(t, "", "tok", "https://localhost:9999")
	if managers != 0 || strings.Contains(logged, "[autosync]") {
		t.Fatalf("autosync must stay silently off: managers=%d log=%q", managers, logged)
	}
}

func TestAutosyncEnvNotOne(t *testing.T) {
	// REQ-210: ENGRAM_CLOUD_AUTOSYNC=true (not "1") → autosync does not start.
	managers, logged := serveWithAutosyncEnv(t, "true", "tok", "https://localhost:9999")
	if managers != 0 || strings.Contains(logged, "[autosync]") {
		t.Fatalf("autosync must stay silently off: managers=%d log=%q", managers, logged)
	}
}

func TestAutosyncGatingTokenMissing(t *testing.T) {
	// REQ-211: token missing → skip autosync with error log, serve continues.
	managers, logged := serveWithAutosyncEnv(t, "1", "", "https://localhost:9999")
	if managers != 0 || !strings.Contains(logged, "[autosync] ERROR: cloud token is not configured") {
		t.Fatalf("missing token must log and skip autosync: managers=%d log=%q", managers, logged)
	}
}

func TestAutosyncGatingServerMissing(t *testing.T) {
	// REQ-211: server URL missing → skip autosync with error log, serve continues.
	managers, logged := serveWithAutosyncEnv(t, "1", "tok", "")
	if managers != 0 || !strings.Contains(logged, "[autosync] ERROR: cloud server URL is not configured") {
		t.Fatalf("missing server URL must log and skip autosync: managers=%d log=%q", managers, logged)
	}
}

func TestCmdServeStartsWithoutAutosync(t *testing.T) {
	// REQ-211: serve must start successfully even without autosync.
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "")

	withArgs(t, "engram", "serve", "9115")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
	if _, ok := recovered.(exitCode); ok {
		t.Fatalf("serve should start without autosync, stderr=%q", stderr)
	}
}

// TestTryStartAutosyncReturnsStopFn verifies BW7:
// tryStartAutosync must return a non-nil stop function when autosync starts,
// so the signal handler can call it before os.Exit to release the sync lease.
//
// BR2-3: Stubs newAutosyncManager with a fully deterministic fake that has no
// goroutines, no WaitGroup, and no real network calls — eliminating the racy
// wg.Add/wg.Wait interleave that occurred when using the real *autosync.Manager.
func TestCmdServeGenerationChangeStopsAutosyncAndReturnsTerminalError(t *testing.T) {
	run, ok := any(cmdServe).(func(store.Config) error)
	if !ok {
		t.Fatal("cmdServe cannot return a terminal cause after cleanup")
	}
	stubRuntimeHooks(t)
	withArgs(t, "engram", "serve")
	t.Setenv("ENGRAM_SOCKET", "")
	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://localhost:9999")
	oldManager := newAutosyncManager
	t.Cleanup(func() { newAutosyncManager = oldManager })
	var stopped atomic.Int32
	ctxSeen := make(chan context.Context, 1)
	newAutosyncManager = func(*store.Store, autosync.CloudTransport, autosync.Config) startableAutosyncManager {
		return &fakeStartableManager{runFn: func(ctx context.Context) { ctxSeen <- ctx }, stopFn: func() { stopped.Add(1) }}
	}
	oldNotify := serveGenerationInvalidated
	t.Cleanup(func() { serveGenerationInvalidated = oldNotify })
	notification := make(chan struct{}, 1)
	serveGenerationInvalidated = func(*engramsrv.Server) <-chan struct{} { return notification }
	startHTTP = func(*engramsrv.Server) error { notification <- struct{}{}; return nil }
	var diagnostic bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&diagnostic)
	t.Cleanup(func() { log.SetOutput(oldLog) })
	cfg := testConfig(t)
	var opened *store.Store
	storeNew = func(cfg store.Config) (*store.Store, error) {
		var err error
		opened, err = store.New(cfg)
		return opened, err
	}
	err := run(cfg)
	if _, err := opened.Stats(); err == nil {
		t.Fatal("store not closed before return")
	}
	const message = "[engram] database generation changed; stopping server; restart Engram"
	if strings.Count(diagnostic.String(), message) != 1 || strings.Contains(diagnostic.String(), cfg.DataDir) {
		t.Fatalf("unsafe or duplicate diagnostic: %q", diagnostic.String())
	}
	if !errors.Is(err, store.ErrDatabaseGenerationChanged) {
		t.Fatalf("terminal cause = %v", err)
	}
	if stopped.Load() != 1 {
		t.Fatalf("stop calls = %d", stopped.Load())
	}
	select {
	case <-(<-ctxSeen).Done():
	default:
		t.Fatal("autosync context not canceled before return")
	}
}

// This accessor seam proves owner consultation before store close, not a blocked
// handler integration or real store invalidation. The notification stays empty.
func TestCmdServeStickyGenerationWithoutNotification(t *testing.T) {
	for _, trigger := range []string{"signal", "serve_error", "serve_nil"} {
		for _, state := range []string{"sticky", "nil", "transient"} {
			t.Run(trigger+"/"+state, func(t *testing.T) {
				stubRuntimeHooks(t)
				withArgs(t, "engram", "serve")
				t.Setenv("ENGRAM_SOCKET", "")
				t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
				t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
				t.Setenv("ENGRAM_CLOUD_SERVER", "https://localhost:9999")
				oldManager, oldGeneration := newAutosyncManager, serveGenerationInvalidated
				oldAccessor, oldNotify, oldStop := serveGenerationError, notifySignals, stopSignals
				t.Cleanup(func() {
					newAutosyncManager, serveGenerationInvalidated = oldManager, oldGeneration
					serveGenerationError, notifySignals, stopSignals = oldAccessor, oldNotify, oldStop
				})
				notification := make(chan struct{})
				serveGenerationInvalidated = func(*engramsrv.Server) <-chan struct{} { return notification }
				notifySignals = func(ch chan<- os.Signal, _ ...os.Signal) {
					if trigger == "signal" {
						ch <- syscall.SIGTERM
					}
				}
				stopSignals = func(chan<- os.Signal) {}
				var original error
				if trigger == "serve_error" {
					original = errors.New("serving loop failed")
				}
				release, serverDone := make(chan struct{}), make(chan struct{})
				startHTTP = func(*engramsrv.Server) error {
					defer close(serverDone)
					if trigger == "signal" {
						<-release
					}
					return original
				}
				var stopped, reads int
				var observed error
				newAutosyncManager = func(*store.Store, autosync.CloudTransport, autosync.Config) startableAutosyncManager {
					return &fakeStartableManager{stopFn: func() {
						stopped++
						switch state {
						case "sticky":
							observed = fmt.Errorf("private fixture detail: %w", store.ErrDatabaseGenerationChanged)
						case "transient":
							observed = errors.New("private transient fixture detail")
						}
						close(release)
					}}
				}
				serveGenerationError = func(s *store.Store) error {
					reads++
					if stopped != 1 {
						t.Fatal("sticky accessor consulted before background cleanup")
					}
					if _, err := s.Stats(); err != nil {
						t.Fatalf("store closed before sticky accessor: %v", err)
					}
					return observed
				}
				var diagnostic bytes.Buffer
				oldLog := log.Writer()
				log.SetOutput(&diagnostic)
				t.Cleanup(func() { log.SetOutput(oldLog) })
				var opened *store.Store
				storeNew = func(cfg store.Config) (*store.Store, error) {
					var err error
					opened, err = store.New(cfg)
					return opened, err
				}
				err := cmdServe(testConfig(t))
				<-serverDone
				if _, err := opened.Stats(); err == nil {
					t.Fatal("store not closed before return")
				}
				want, count := original, 0
				if state == "sticky" {
					want, count = store.ErrDatabaseGenerationChanged, 1
				}
				if err != want {
					t.Fatalf("terminal cause = %v, want %v", err, want)
				}
				if reads != 1 || stopped != 1 {
					t.Fatalf("accessor reads = %d, Stop calls = %d, want 1 each", reads, stopped)
				}
				const message = "[engram] database generation changed; stopping server; restart Engram"
				if strings.Count(diagnostic.String(), message) != count || strings.Contains(diagnostic.String(), "private") {
					t.Fatalf("diagnostic = %q, want %d privacy-safe generation messages", diagnostic.String(), count)
				}
			})
		}
	}
}

func TestCmdServeResultShutdownGenerationPrecedence(t *testing.T) {
	for _, generation := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_generation=%t", generation), func(t *testing.T) {
			stubRuntimeHooks(t)
			withArgs(t, "engram", "serve")
			t.Setenv("ENGRAM_SOCKET", "")
			t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
			t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
			t.Setenv("ENGRAM_CLOUD_SERVER", "https://localhost:9999")
			oldManager, oldGeneration := newAutosyncManager, serveGenerationInvalidated
			oldNotify, oldStop := notifySignals, stopSignals
			t.Cleanup(func() {
				newAutosyncManager, serveGenerationInvalidated = oldManager, oldGeneration
				notifySignals, stopSignals = oldNotify, oldStop
			})
			notification := make(chan struct{}, 1)
			serveGenerationInvalidated = func(*engramsrv.Server) <-chan struct{} { return notification }
			notifySignals = func(chan<- os.Signal, ...os.Signal) {}
			stopSignals = func(chan<- os.Signal) {}
			serveErr := errors.New("serving loop failed")
			startHTTP = func(*engramsrv.Server) error { return serveErr }
			ctxSeen := make(chan context.Context, 1)
			var stopped int
			newAutosyncManager = func(*store.Store, autosync.CloudTransport, autosync.Config) startableAutosyncManager {
				return &fakeStartableManager{
					runFn: func(ctx context.Context) { ctxSeen <- ctx },
					stopFn: func() {
						stopped++
						// Only serveResult is ready; invalidation arrives during cleanup.
						if generation {
							notification <- struct{}{}
						}
					},
				}
			}
			cfg := testConfig(t)
			var opened *store.Store
			storeNew = func(cfg store.Config) (*store.Store, error) {
				var err error
				opened, err = store.New(cfg)
				return opened, err
			}
			var diagnostic bytes.Buffer
			oldLog := log.Writer()
			log.SetOutput(&diagnostic)
			t.Cleanup(func() { log.SetOutput(oldLog) })
			err := cmdServe(cfg)
			if stopped != 1 {
				t.Fatalf("Stop calls = %d, want 1", stopped)
			}
			select {
			case <-(<-ctxSeen).Done():
			default:
				t.Fatal("background context not canceled before return")
			}
			if _, err := opened.Stats(); err == nil {
				t.Fatal("store not closed before return")
			}
			wantErr := serveErr
			wantDiagnostics := 0
			if generation {
				wantErr = store.ErrDatabaseGenerationChanged
				wantDiagnostics = 1
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("terminal cause = %v, want %v", err, wantErr)
			}
			const message = "[engram] database generation changed; stopping server; restart Engram"
			if strings.Count(diagnostic.String(), message) != wantDiagnostics {
				t.Fatalf("diagnostic = %q, want count %d", diagnostic.String(), wantDiagnostics)
			}
		})
	}
}

func TestCmdServeSignalShutdownGenerationPrecedence(t *testing.T) {
	for _, generation := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_generation=%t", generation), func(t *testing.T) {
			stubRuntimeHooks(t)
			withArgs(t, "engram", "serve")
			t.Setenv("ENGRAM_SOCKET", "")
			t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
			t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
			t.Setenv("ENGRAM_CLOUD_SERVER", "https://localhost:9999")
			oldManager, oldGeneration := newAutosyncManager, serveGenerationInvalidated
			oldNotify, oldStop := notifySignals, stopSignals
			t.Cleanup(func() {
				newAutosyncManager, serveGenerationInvalidated = oldManager, oldGeneration
				notifySignals, stopSignals = oldNotify, oldStop
			})
			notification := make(chan struct{}, 1)
			serveGenerationInvalidated = func(*engramsrv.Server) <-chan struct{} { return notification }
			notifySignals = func(ch chan<- os.Signal, _ ...os.Signal) { ch <- syscall.SIGTERM }
			stopSignals = func(chan<- os.Signal) {}
			release, serverDone := make(chan struct{}), make(chan struct{})
			startHTTP = func(*engramsrv.Server) error { defer close(serverDone); <-release; return nil }
			ctxSeen := make(chan context.Context, 1)
			var stopped atomic.Int32
			newAutosyncManager = func(*store.Store, autosync.CloudTransport, autosync.Config) startableAutosyncManager {
				return &fakeStartableManager{
					runFn: func(ctx context.Context) { ctxSeen <- ctx },
					stopFn: func() {
						stopped.Add(1)
						// Only signal selection can reach Stop: both other select cases remain blocked.
						if generation {
							notification <- struct{}{}
						}
						close(release)
					},
				}
			}
			cfg := testConfig(t)
			var opened *store.Store
			storeNew = func(cfg store.Config) (*store.Store, error) {
				var err error
				opened, err = store.New(cfg)
				return opened, err
			}
			var diagnostic bytes.Buffer
			oldLog := log.Writer()
			log.SetOutput(&diagnostic)
			t.Cleanup(func() { log.SetOutput(oldLog) })
			err := cmdServe(cfg)
			<-serverDone
			if stopped.Load() != 1 {
				t.Fatalf("Stop calls = %d, want 1", stopped.Load())
			}
			select {
			case <-(<-ctxSeen).Done():
			default:
				t.Fatal("background context not canceled")
			}
			if _, err := opened.Stats(); err == nil {
				t.Fatal("store not closed before return")
			}
			if generation && !errors.Is(err, store.ErrDatabaseGenerationChanged) {
				t.Fatalf("late generation terminal cause = %v, want ErrDatabaseGenerationChanged", err)
			}
			if !generation && err != nil {
				t.Fatalf("signal-only terminal cause = %v, want nil", err)
			}
			wantDiagnostics := 0
			if generation {
				wantDiagnostics = 1
			}
			const message = "[engram] database generation changed; stopping server; restart Engram"
			if strings.Count(diagnostic.String(), message) != wantDiagnostics || strings.Contains(diagnostic.String(), cfg.DataDir) {
				t.Fatalf("unsafe or duplicate diagnostic: %q", diagnostic.String())
			}
		})
	}
}

func TestTryStartAutosyncReturnsStopFn(t *testing.T) {
	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://localhost:9999")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	// BR2-3: stub newAutosyncManager with a deterministic fake.
	// No real goroutines are spawned; Stop() is synchronous and race-free.
	stopCalled := make(chan struct{}, 1)
	fakeMgr := &fakeStartableManager{
		stopFn: func() { stopCalled <- struct{}{} },
	}
	oldNewAutosyncManager := newAutosyncManager
	newAutosyncManager = func(_ *store.Store, _ autosync.CloudTransport, _ autosync.Config) startableAutosyncManager {
		return fakeMgr
	}
	defer func() { newAutosyncManager = oldNewAutosyncManager }()

	_, stopFn := tryStartAutosync(ctx, s, cfg)
	if stopFn == nil {
		t.Fatal("expected tryStartAutosync to return a non-nil stop function when autosync is enabled")
	}
	// stopFn must not panic and must return synchronously.
	stopFn()
	select {
	case <-stopCalled:
		// expected
	default:
		t.Fatal("expected Stop to be called via stopFn")
	}
}

// fakeStartableManager is a deterministic fake implementing startableAutosyncManager.
// Run exits immediately (no goroutines); Stop is synchronous and calls stopFn.
// BR2-3: Used to stub newAutosyncManager in tests.
type fakeStartableManager struct {
	runFn  func(context.Context)
	stopFn func()
}

func (f *fakeStartableManager) Run(ctx context.Context) {
	if f.runFn != nil {
		f.runFn(ctx)
	}
} // exits immediately — no goroutine spawned unless runFn blocks
func (f *fakeStartableManager) Stop() {
	if f.stopFn != nil {
		f.stopFn()
	}
}
func (f *fakeStartableManager) Status() autosync.Status {
	return autosync.Status{Phase: autosync.PhaseIdle}
}

func TestCmdMCPAndTUIBranches(t *testing.T) {
	cfg := testConfig(t)
	stubRuntimeHooks(t)
	stubExitWithPanic(t)

	serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error { return errors.New("mcp failed") }
	_, mcpErr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(mcpErr, "mcp failed") {
		t.Fatalf("expected mcp fatal, got panic=%v stderr=%q", recovered, mcpErr)
	}

	serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error { return nil }
	_, _, recovered = captureOutputAndRecover(t, func() { cmdMCP(cfg) })
	if recovered != nil {
		t.Fatalf("unexpected panic on successful mcp: %v", recovered)
	}

	runTeaProgram = func(*tea.Program) (tea.Model, error) { return nil, errors.New("tui failed") }
	_, tuiErr, recovered := captureOutputAndRecover(t, func() { cmdTUI(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(tuiErr, "tui failed") {
		t.Fatalf("expected tui fatal, got panic=%v stderr=%q", recovered, tuiErr)
	}

	runTeaProgram = func(*tea.Program) (tea.Model, error) { return nil, nil }
	_, _, recovered = captureOutputAndRecover(t, func() { cmdTUI(cfg) })
	if recovered != nil {
		t.Fatalf("unexpected panic on successful tui: %v", recovered)
	}
}

func TestCloudCommandIsolationDoesNotMutateLocalState(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	cfg := testConfig(t)
	cfg.DataDir = filepath.Join(tmpHome, ".engram")

	withArgs(t, "engram", "cloud", "status")
	_, _, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil {
		t.Fatalf("cloud status should not exit: %v", recovered)
	}

	if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); err == nil {
		t.Fatalf("cloud status should not create local database")
	}

	if _, err := os.Stat(filepath.Join(cfg.DataDir, "cloud.json")); err == nil {
		t.Fatalf("cloud status should not mutate cloud config")
	}
}

func TestCmdSaveCreatesManualSessionWithCWDDirectory(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	cwd := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	withArgs(t, "engram", "save", "Manual title", "Manual content", "--project", "manual-proj")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cmdSave should succeed, panic=%v stderr=%q", recovered, stderr)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	session, err := s.GetSession("manual-save-manual-proj")
	if err != nil {
		t.Fatalf("get manual session: %v", err)
	}
	wantDir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatalf("resolve cwd symlinks: %v", err)
	}
	gotDir, err := filepath.EvalSymlinks(session.Directory)
	if err != nil {
		t.Fatalf("resolve session directory symlinks: %v", err)
	}
	if gotDir != wantDir {
		t.Fatalf("manual session directory = %q, want %q", session.Directory, cwd)
	}
}

func TestCloudEnrollAndSyncHelpDoNotMutateLocalState(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	for _, tc := range []struct {
		name string
		args []string
		run  func(store.Config)
	}{
		{name: "cloud enroll help", args: []string{"engram", "cloud", "enroll", "--help"}, run: cmdCloud},
		{name: "sync help", args: []string{"engram", "sync", "--help"}, run: cmdSync},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			cfg := testConfig(t)
			cfg.DataDir = filepath.Join(tmpHome, ".engram")

			withArgs(t, tc.args...)
			stdout, stderr, recovered := captureOutputAndRecover(t, func() { tc.run(cfg) })
			if recovered != nil || stderr != "" {
				t.Fatalf("help should return cleanly, panic=%v stderr=%q stdout=%q", recovered, stderr, stdout)
			}
			if !strings.Contains(stdout, "usage:") {
				t.Fatalf("expected usage output, got %q", stdout)
			}
			if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); err == nil {
				t.Fatalf("help should not create local database")
			}
		})
	}
}

func TestCloudEnrollReportsNormalizedProjectName(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	withArgs(t, "engram", "cloud", "enroll", "MiXeD-Project")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil {
		t.Fatalf("cloud enroll should succeed, panic=%v", recovered)
	}
	if !strings.Contains(stderr, `⚠️ Project name normalized: "MiXeD-Project" → "mixed-project"`) {
		t.Fatalf("expected normalization warning, got %q", stderr)
	}
	if !strings.Contains(stdout, `✓ Project "mixed-project" enrolled for cloud sync`) {
		t.Fatalf("expected canonical enrollment confirmation, got %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list enrolled projects: %v", err)
	}
	if len(projects) != 1 || projects[0].Project != "mixed-project" {
		t.Fatalf("enrolled projects = %+v, want canonical mixed-project", projects)
	}
}

func TestUpdateChecksSkipCriticalStartupCommands(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "mcp", args: []string{"mcp"}},
		{name: "serve", args: []string{"serve"}},
		{name: "cloud serve", args: []string{"cloud", "serve"}},
		{name: "protocol mode", args: []string{"protocol-mode", "claude-code"}},
		{name: "version", args: []string{"version"}},
		{name: "version short", args: []string{"-v"}},
		{name: "version long", args: []string{"--version"}},
		{name: "help", args: []string{"help"}},
		{name: "help short", args: []string{"-h"}},
		{name: "help long", args: []string{"--help"}},
		{name: "tui", args: []string{"tui"}},
		{name: "doctor", args: []string{"doctor"}},
		{name: "regular command", args: []string{"search", "query"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldCheckForUpdates(tt.args); got != tt.want {
				t.Fatalf("shouldCheckForUpdates(%q) = %t, want %t", tt.args, got, tt.want)
			}
		})
	}
}

func TestMainCloudHelpDoesNotCreateLocalDatabase(t *testing.T) {
	stubRuntimeHooks(t)
	dataDir := filepath.Join(t.TempDir(), ".engram")
	t.Setenv("ENGRAM_DATA_DIR", dataDir)
	withArgs(t, "engram", "cloud", "--help")

	stdout, stderr, recovered := captureOutputAndRecover(t, func() { main() })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud help should return cleanly, panic=%v stderr=%q stdout=%q", recovered, stderr, stdout)
	}
	if !strings.Contains(stdout, "usage: engram cloud") {
		t.Fatalf("expected cloud usage output, got %q", stdout)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "engram.db")); err == nil {
		t.Fatal("cloud help should not create local database")
	}
}

func TestCmdCloudStatusDistinguishesAuthAndSyncReadiness(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	t.Run("configured but missing token", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")
		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Cloud status: configured") {
			t.Fatalf("expected configured output, got %q", stdout)
		}
		if !strings.Contains(stdout, "Auth status: token not configured") || !strings.Contains(stdout, "Sync readiness: ready to attempt") {
			t.Fatalf("expected token-optional readiness output, got %q", stdout)
		}
	})

	t.Run("configured in insecure no-auth mode", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")
		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Auth status: ready") || !strings.Contains(stdout, "insecure local-dev mode") {
			t.Fatalf("expected insecure ready auth output, got %q", stdout)
		}
		if !strings.Contains(stdout, "Sync readiness: ready") {
			t.Fatalf("expected ready sync output in insecure mode, got %q", stdout)
		}
	})

	t.Run("configured with token", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")
		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Auth status: ready") || !strings.Contains(stdout, "Sync readiness: ready") {
			t.Fatalf("expected ready readiness output, got %q", stdout)
		}
	})
}

func TestCmdCloudStatusEmitsLocalDaemonLine(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)

	t.Run("not configured suppresses daemon probe", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "")
		t.Setenv("ENGRAM_CLOUD_SERVER", "")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

		// Override the probe with a sentinel so we can detect any accidental call.
		probed := false
		prev := cloudDaemonProbe
		cloudDaemonProbe = func(_ context.Context, port int) daemonProbeResult {
			probed = true
			return daemonProbeResult{Status: daemonProbeRunning, Port: port}
		}
		t.Cleanup(func() { cloudDaemonProbe = prev })

		notConfiguredCfg := testConfig(t)
		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(notConfiguredCfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "not configured") {
			t.Fatalf("expected not-configured output, got %q", stdout)
		}
		if probed {
			t.Fatalf("daemon probe must not run when cloud is not configured")
		}
		if strings.Contains(stdout, "Local daemon:") {
			t.Fatalf("expected no daemon line in not-configured output, got %q", stdout)
		}
	})

	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	t.Run("configured prints running daemon line", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

		prev := cloudDaemonProbe
		cloudDaemonProbe = func(_ context.Context, port int) daemonProbeResult {
			return daemonProbeResult{Status: daemonProbeRunning, Port: port}
		}
		t.Cleanup(func() { cloudDaemonProbe = prev })

		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Local daemon: running on port") {
			t.Fatalf("expected running daemon line, got %q", stdout)
		}
	})

	t.Run("configured prints recovery hint when daemon is down", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

		prev := cloudDaemonProbe
		cloudDaemonProbe = func(_ context.Context, port int) daemonProbeResult {
			return daemonProbeResult{Status: daemonProbeNotRunning, Port: port}
		}
		t.Cleanup(func() { cloudDaemonProbe = prev })

		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed when daemon is down, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Local daemon: not running on port") {
			t.Fatalf("expected not-running daemon line, got %q", stdout)
		}
		if !strings.Contains(stdout, "engram serve") {
			t.Fatalf("expected recovery hint mentioning `engram serve`, got %q", stdout)
		}
	})

	t.Run("insecure mode also prints daemon line", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_TOKEN", "")
		t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")

		prev := cloudDaemonProbe
		cloudDaemonProbe = func(_ context.Context, port int) daemonProbeResult {
			return daemonProbeResult{Status: daemonProbeRunning, Port: port}
		}
		t.Cleanup(func() { cloudDaemonProbe = prev })

		withArgs(t, "engram", "cloud", "status")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "insecure local-dev mode") {
			t.Fatalf("expected insecure-mode banner, got %q", stdout)
		}
		if !strings.Contains(stdout, "Local daemon: running on port") {
			t.Fatalf("expected running daemon line in insecure mode, got %q", stdout)
		}
	})
}

func TestCmdCloudUpgradeDoctorRequiresProjectAndIsDeterministic(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	t.Run("missing project fails loudly", func(t *testing.T) {
		withArgs(t, "engram", "cloud", "upgrade", "doctor")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal exit for missing --project, got %v", recovered)
		}
		if !strings.Contains(stderr, "--project") || !strings.Contains(stderr, "usage") {
			t.Fatalf("expected usage guidance mentioning --project, got %q", stderr)
		}
	})

	t.Run("deterministic findings for unchanged state", func(t *testing.T) {
		withArgs(t, "engram", "cloud", "upgrade", "doctor", "--project", "proj-a")
		stdout1, stderr1, recovered1 := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered1 != nil || stderr1 != "" {
			t.Fatalf("doctor should succeed, panic=%v stderr=%q", recovered1, stderr1)
		}
		if !strings.Contains(stdout1, "status: blocked") || !strings.Contains(stdout1, "class: repairable") {
			t.Fatalf("expected categorized blocked+repairable output, got %q", stdout1)
		}

		withArgs(t, "engram", "cloud", "upgrade", "doctor", "--project", "proj-a")
		stdout2, stderr2, recovered2 := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered2 != nil || stderr2 != "" {
			t.Fatalf("second doctor should succeed, panic=%v stderr=%q", recovered2, stderr2)
		}
		if stdout1 != stdout2 {
			t.Fatalf("expected deterministic doctor output, got first=%q second=%q", stdout1, stdout2)
		}
	})

	t.Run("policy denied is surfaced from runtime sync state", func(t *testing.T) {
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		targetKey := cloudTargetKeyForProject("proj-a")
		if err := s.MarkSyncBlocked(targetKey, constants.ReasonPolicyForbidden, "project blocked by org policy"); err != nil {
			t.Fatalf("seed policy denied sync state: %v", err)
		}

		withArgs(t, "engram", "cloud", "upgrade", "doctor", "--project", "proj-a")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("doctor should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "status: blocked") || !strings.Contains(stdout, "class: policy") || !strings.Contains(stdout, "reason_code: policy_forbidden") {
			t.Fatalf("expected policy-denied diagnosis output, got %q", stdout)
		}
	})

	t.Run("legacy payload gaps are surfaced by doctor and block bootstrap preflight", func(t *testing.T) {
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if err := s.CreateSession("legacy-s1", "proj-legacy", "/tmp/proj-legacy"); err != nil {
			_ = s.Close()
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(store.AddObservationParams{SessionID: "legacy-s1", Type: "decision", Title: "Authoritative title", Content: "Authoritative content", Project: "proj-legacy", Scope: "project"}); err != nil {
			_ = s.Close()
			t.Fatalf("add observation: %v", err)
		}
		if err := s.EnrollProject("proj-legacy"); err != nil {
			_ = s.Close()
			t.Fatalf("enroll project: %v", err)
		}
		_ = s.Close()

		db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
		if err != nil {
			t.Fatalf("open raw db: %v", err)
		}
		defer db.Close()

		var syncID string
		if err := db.QueryRow(`SELECT sync_id FROM observations WHERE session_id = ? ORDER BY id DESC LIMIT 1`, "legacy-s1").Scan(&syncID); err != nil {
			t.Fatalf("lookup sync id: %v", err)
		}
		payload := `{"sync_id":"` + syncID + `","session_id":"legacy-s1","type":"decision","content":"legacy payload missing title","scope":"project"}`
		if _, err := db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			store.DefaultSyncTargetKey,
			store.SyncEntityObservation,
			syncID,
			store.SyncOpUpsert,
			payload,
			store.SyncSourceLocal,
			"proj-legacy",
		); err != nil {
			t.Fatalf("insert malformed mutation: %v", err)
		}

		withArgs(t, "engram", "cloud", "upgrade", "doctor", "--project", "proj-legacy")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("doctor should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "status: blocked") || !strings.Contains(stdout, "class: repairable") || !strings.Contains(stdout, "reason_code: upgrade_repairable_legacy_mutation_payload") {
			t.Fatalf("expected doctor to classify legacy mutation as repairable blocker, got %q", stdout)
		}

		bootstrapCalled := false
		oldBootstrap := runUpgradeBootstrap
		runUpgradeBootstrap = func(_ *store.Store, _ string, _ *cloudConfig) (*engramsync.UpgradeBootstrapResult, error) {
			bootstrapCalled = true
			return &engramsync.UpgradeBootstrapResult{Project: "proj-legacy", Stage: store.UpgradeStageBootstrapVerified}, nil
		}
		t.Cleanup(func() { runUpgradeBootstrap = oldBootstrap })

		withArgs(t, "engram", "cloud", "upgrade", "bootstrap", "--project", "proj-legacy")
		_, bootstrapStderr, bootstrapRecovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if _, ok := bootstrapRecovered.(exitCode); !ok {
			t.Fatalf("expected bootstrap preflight to fail loudly, got %v", bootstrapRecovered)
		}
		if bootstrapCalled {
			t.Fatal("bootstrap preflight must block before running bootstrap orchestration")
		}
		if !strings.Contains(bootstrapStderr, "legacy mutation payloads require repair") {
			t.Fatalf("expected actionable legacy-repair guidance, got %q", bootstrapStderr)
		}
		capturedState, err := store.New(cfg)
		if err != nil {
			t.Fatalf("reopen store after bootstrap preflight: %v", err)
		}
		defer capturedState.Close()
		state, err := capturedState.GetCloudUpgradeState("proj-legacy")
		if err != nil || state == nil || !state.Snapshot.Captured || !state.Snapshot.ProjectEnrolled {
			t.Fatalf("bootstrap must capture enrollment before legacy diagnosis: state=%+v err=%v", state, err)
		}
	})
}

func TestCmdCloudUpgradeDoctorScopesPolicyToProject(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("selected project denied=%t", denied), func(t *testing.T) {
			stubExitWithPanic(t)
			stubRuntimeHooks(t)
			cfg := testConfig(t)
			if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
				t.Fatal(err)
			}
			s, err := store.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Errorf("close store: %v", err)
				}
			})
			for _, project := range []string{"project-a", "project-b"} {
				if err := s.EnrollProject(project); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.MarkSyncHealthy("cloud:project-a"); err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{"cloud:project-b", constants.TargetKeyCloud} {
				if err := s.MarkSyncBlocked(target, constants.ReasonPolicyForbidden, "project-b denied"); err != nil {
					t.Fatal(err)
				}
			}
			if denied {
				if err := s.MarkSyncBlocked("cloud:project-a", constants.ReasonPolicyForbidden, "project-a denied"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{Project: "project-a", Stage: store.UpgradeStageBootstrapVerified}); err != nil {
				t.Fatal(err)
			}

			withArgs(t, "engram", "cloud", "upgrade", "doctor", "--project", "project-a")
			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
			if recovered != nil || stderr != "" {
				t.Fatalf("doctor must succeed: recovered=%v stderr=%q", recovered, stderr)
			}
			want := "project: project-a\nstatus: ready\nclass: ready\nreason_code: upgrade_ready\nmessage: project \"project-a\" is ready for cloud bootstrap\n"
			wantStage, wantClass, wantCode := store.UpgradeStageDoctorReady, "ready", "upgrade_ready"
			if denied {
				want = "project: project-a\nstatus: blocked\nclass: policy\nreason_code: policy_forbidden\nmessage: project \"project-a\" is blocked by organization policy\n"
				wantStage, wantClass, wantCode = store.UpgradeStageDoctorBlocked, "policy", constants.ReasonPolicyForbidden
			}
			if stdout != want {
				t.Fatalf("doctor output: got %q, want %q", stdout, want)
			}
			// Read persisted results through the public CLI, not the underlying tables.
			withArgs(t, "engram", "cloud", "upgrade", "status", "--project", "project-a")
			stdout, stderr, recovered = captureOutputAndRecover(t, func() { cmdCloud(cfg) })
			if recovered != nil || stderr != "" {
				t.Fatalf("status must succeed: recovered=%v stderr=%q", recovered, stderr)
			}
			for _, field := range []string{"stage: " + wantStage, "class: " + wantClass, "reason_code: " + wantCode} {
				if !strings.Contains(stdout, field+"\n") {
					t.Fatalf("status missing %q: %q", field, stdout)
				}
			}
		})
	}
}

func TestCmdSyncCloudPreflightsLegacyMutationPayloads(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.CreateSession("sync-legacy-s1", "sync-legacy", "/tmp/sync-legacy"); err != nil {
		_ = s.Close()
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(store.AddObservationParams{SessionID: "sync-legacy-s1", Type: "decision", Title: "Canonical title", Content: "Canonical content", Project: "sync-legacy", Scope: "project"}); err != nil {
		_ = s.Close()
		t.Fatalf("add observation: %v", err)
	}
	if err := s.EnrollProject("sync-legacy"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	_ = s.Close()

	db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer db.Close()
	var syncID string
	if err := db.QueryRow(`SELECT sync_id FROM observations WHERE session_id = ? ORDER BY id DESC LIMIT 1`, "sync-legacy-s1").Scan(&syncID); err != nil {
		t.Fatalf("lookup sync id: %v", err)
	}
	legacyPayload := `{"sync_id":"` + syncID + `","session_id":"sync-legacy-s1","type":"decision","content":"legacy payload missing title","scope":"project"}`
	if _, err := db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		store.DefaultSyncTargetKey,
		store.SyncEntityObservation,
		syncID,
		store.SyncOpUpsert,
		legacyPayload,
		store.SyncSourceLocal,
		"sync-legacy",
	); err != nil {
		t.Fatalf("insert legacy mutation: %v", err)
	}

	exportCalled := false
	oldSyncExport := syncExport
	syncExport = func(_ *engramsync.Syncer, _, _ string) (*engramsync.SyncResult, error) {
		exportCalled = true
		return &engramsync.SyncResult{}, nil
	}
	t.Cleanup(func() { syncExport = oldSyncExport })

	withArgs(t, "engram", "sync", "--cloud", "--project", "sync-legacy")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected cloud sync preflight to fail loudly, got %v", recovered)
	}
	if exportCalled {
		t.Fatal("cloud sync must block before export/canonicalization")
	}
	if !strings.Contains(stderr, "legacy mutation payloads require repair before cloud sync") ||
		!strings.Contains(stderr, "engram cloud upgrade doctor --project sync-legacy") ||
		!strings.Contains(stderr, "engram cloud upgrade repair --project sync-legacy --apply") {
		t.Fatalf("expected actionable legacy mutation guidance, got %q", stderr)
	}

	var persistedPayload string
	if err := db.QueryRow(`SELECT payload FROM sync_mutations WHERE project = ? AND payload = ?`, "sync-legacy", legacyPayload).Scan(&persistedPayload); err != nil {
		t.Fatalf("expected sync preflight not to auto-repair payload: %v", err)
	}
}

func TestCmdCloudUpgradeBootstrapStatusAndRollbackSemantics(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	t.Run("status shows stage and reason", func(t *testing.T) {
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{Project: "proj-a", Stage: store.UpgradeStageBootstrapPushed, RepairClass: store.UpgradeRepairClassRepairable, LastErrorCode: "upgrade_repair_backfill_sync_journal", LastErrorMessage: "repair pending"}); err != nil {
			t.Fatalf("seed upgrade state: %v", err)
		}

		withArgs(t, "engram", "cloud", "upgrade", "status", "--project", "proj-a")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "stage: bootstrap_pushed") || !strings.Contains(stdout, "reason_code: upgrade_repair_backfill_sync_journal") {
			t.Fatalf("expected stage+reason in status output, got %q", stdout)
		}
	})

	t.Run("rollback blocked after bootstrap verified", func(t *testing.T) {
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{
			Project:     "proj-a",
			Stage:       store.UpgradeStageBootstrapVerified,
			RepairClass: store.UpgradeRepairClassReady,
			Snapshot: store.CloudUpgradeSnapshot{
				Captured: true,
			},
		}); err != nil {
			t.Fatalf("seed verified state: %v", err)
		}

		withArgs(t, "engram", "cloud", "upgrade", "rollback", "--project", "proj-a")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected rollback to fail after verified boundary, got %v", recovered)
		}
		if !strings.Contains(stderr, "rollback is unavailable post-bootstrap") {
			t.Fatalf("expected explicit rollback boundary message, got %q", stderr)
		}
	})

	t.Run("bootstrap resume flag accepted", func(t *testing.T) {
		oldBootstrap := runUpgradeBootstrap
		runUpgradeBootstrap = func(_ *store.Store, project string, _ *cloudConfig) (*engramsync.UpgradeBootstrapResult, error) {
			return &engramsync.UpgradeBootstrapResult{Project: project, Stage: store.UpgradeStageBootstrapVerified, Resumed: true, NoOp: false}, nil
		}
		t.Cleanup(func() { runUpgradeBootstrap = oldBootstrap })

		withArgs(t, "engram", "cloud", "upgrade", "bootstrap", "--project", "proj-a", "--resume")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("bootstrap should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "stage: bootstrap_verified") {
			t.Fatalf("expected verified bootstrap stage output, got %q", stdout)
		}
	})

	t.Run("bootstrap captures rollback snapshot before progression", func(t *testing.T) {
		captured := false
		oldBootstrap := runUpgradeBootstrap
		runUpgradeBootstrap = func(s *store.Store, project string, _ *cloudConfig) (*engramsync.UpgradeBootstrapResult, error) {
			captured = true
			state, err := s.GetCloudUpgradeState(project)
			if err != nil {
				return nil, fmt.Errorf("load state inside bootstrap stub: %w", err)
			}
			if state == nil {
				return nil, fmt.Errorf("expected pre-bootstrap state snapshot")
			}
			if !state.Snapshot.Captured {
				return nil, fmt.Errorf("expected pre-bootstrap snapshot to be captured")
			}
			if state.Snapshot.ProjectEnrolled {
				return nil, fmt.Errorf("expected snapshot to preserve pre-bootstrap unenrolled state")
			}
			return &engramsync.UpgradeBootstrapResult{Project: project, Stage: store.UpgradeStageBootstrapVerified}, nil
		}
		t.Cleanup(func() { runUpgradeBootstrap = oldBootstrap })

		withArgs(t, "engram", "cloud", "upgrade", "bootstrap", "--project", "proj-a", "--resume")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("bootstrap should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !captured {
			t.Fatal("expected bootstrap stub to verify snapshot capture")
		}
		if !strings.Contains(stdout, "stage: bootstrap_verified") {
			t.Fatalf("expected verified bootstrap stage output, got %q", stdout)
		}
	})
}

func TestCmdCloudUpgradeBootstrapSnapshotExcludesCloudCredentials(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	const token = "test-bootstrap-token-must-not-reach-sqlite"
	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test", Token: token}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	oldBootstrap := runUpgradeBootstrap
	runUpgradeBootstrap = func(s *store.Store, project string, _ *cloudConfig) (*engramsync.UpgradeBootstrapResult, error) {
		var snapshotJSON string
		if err := s.DB().QueryRow(`SELECT snapshot_json FROM cloud_upgrade_state WHERE project = ?`, project).Scan(&snapshotJSON); err != nil {
			return nil, fmt.Errorf("read persisted bootstrap snapshot: %w", err)
		}
		if strings.Contains(snapshotJSON, token) || strings.Contains(snapshotJSON, `"token"`) || strings.Contains(snapshotJSON, "cloud_config") {
			return nil, fmt.Errorf("bootstrap snapshot persisted credential material: %s", snapshotJSON)
		}
		return &engramsync.UpgradeBootstrapResult{Project: project, Stage: store.UpgradeStageBootstrapVerified}, nil
	}
	t.Cleanup(func() { runUpgradeBootstrap = oldBootstrap })

	withArgs(t, "engram", "cloud", "upgrade", "bootstrap", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("bootstrap should not persist cloud credentials, panic=%v stderr=%q", recovered, stderr)
	}
}

func TestCmdCloudUpgradeBootstrapCapturesEnrollmentFromPreBootstrapState(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	for _, stage := range []string{store.UpgradeStageDoctorReady, store.UpgradeStageRepairApplied} {
		t.Run(stage, func(t *testing.T) {
			cfg := testConfig(t)
			if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
				t.Fatalf("save cloud config: %v", err)
			}
			s, err := store.New(cfg)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			if err := s.EnrollProject("proj-a"); err != nil {
				_ = s.Close()
				t.Fatalf("seed enrollment: %v", err)
			}
			if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{
				Project:     "proj-a",
				Stage:       stage,
				RepairClass: store.UpgradeRepairClassReady,
			}); err != nil {
				_ = s.Close()
				t.Fatalf("seed pre-bootstrap state: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close seeded store: %v", err)
			}

			oldBootstrap := runUpgradeBootstrap
			runUpgradeBootstrap = func(s *store.Store, project string, _ *cloudConfig) (*engramsync.UpgradeBootstrapResult, error) {
				state, err := s.GetCloudUpgradeState(project)
				if err != nil {
					return nil, fmt.Errorf("load captured state: %w", err)
				}
				if state == nil || !state.Snapshot.Captured || !state.Snapshot.ProjectEnrolled {
					return nil, fmt.Errorf("expected enrolled pre-bootstrap snapshot, got %+v", state)
				}
				return &engramsync.UpgradeBootstrapResult{Project: project, Stage: store.UpgradeStageBootstrapVerified}, nil
			}
			t.Cleanup(func() { runUpgradeBootstrap = oldBootstrap })

			withArgs(t, "engram", "cloud", "upgrade", "bootstrap", "--project", "proj-a")
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
			if recovered != nil || stderr != "" {
				t.Fatalf("bootstrap should capture existing enrollment, panic=%v stderr=%q", recovered, stderr)
			}
		})
	}
}

func TestCmdCloudUpgradeBootstrapRejectsUncapturedPostSideEffectCheckpoints(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	for _, stage := range []string{
		store.UpgradeStageBootstrapEnrolled,
		store.UpgradeStageBootstrapPushed,
		store.UpgradeStageBootstrapVerified,
	} {
		t.Run(stage, func(t *testing.T) {
			cfg := testConfig(t)
			if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
				t.Fatalf("save cloud config: %v", err)
			}
			s, err := store.New(cfg)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			if err := s.EnrollProject("proj-a"); err != nil {
				_ = s.Close()
				t.Fatalf("seed enrollment: %v", err)
			}
			if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{
				Project:     "proj-a",
				Stage:       stage,
				RepairClass: store.UpgradeRepairClassRepairable,
			}); err != nil {
				_ = s.Close()
				t.Fatalf("seed uncaptured checkpoint: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close seeded store: %v", err)
			}

			called := false
			oldBootstrap := runUpgradeBootstrap
			runUpgradeBootstrap = func(*store.Store, string, *cloudConfig) (*engramsync.UpgradeBootstrapResult, error) {
				called = true
				return nil, nil
			}
			t.Cleanup(func() { runUpgradeBootstrap = oldBootstrap })

			withArgs(t, "engram", "cloud", "upgrade", "bootstrap", "--project", "proj-a")
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
			if _, ok := recovered.(exitCode); !ok {
				t.Fatalf("expected bootstrap checkpoint rejection, got %v", recovered)
			}
			if !strings.Contains(stderr, "requires a captured pre-bootstrap snapshot") {
				t.Fatalf("expected captured-snapshot guidance, got %q", stderr)
			}
			if called {
				t.Fatal("bootstrap must not proceed from an uncaptured checkpoint")
			}

			s, err = store.New(cfg)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			defer s.Close()
			enrolled, err := s.IsProjectEnrolled("proj-a")
			if err != nil || !enrolled {
				t.Fatalf("rejected bootstrap must preserve enrollment: enrolled=%t err=%v", enrolled, err)
			}
		})
	}
}

func TestCmdCloudUpgradeRepairStatusAndRollbackBranches(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	t.Run("repair requires project", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "cloud", "upgrade", "repair")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal exit for missing --project, got %v", recovered)
		}
		if !strings.Contains(stderr, "usage: engram cloud upgrade repair") || !strings.Contains(stderr, "--project") {
			t.Fatalf("expected usage guidance with --project, got %q", stderr)
		}
	})

	t.Run("repair dry-run stays non-applied", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "cloud", "upgrade", "repair", "--project", "proj-a")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("repair should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "class: blocked") || !strings.Contains(stdout, "applied: false") {
			t.Fatalf("expected deterministic blocked dry-run output, got %q", stdout)
		}
	})

	t.Run("repair apply flag is accepted", func(t *testing.T) {
		cfg := testConfig(t)
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if err := s.CreateSession("repair-s1", "proj-a", "/tmp/proj-a"); err != nil {
			_ = s.Close()
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(store.AddObservationParams{SessionID: "repair-s1", Type: "decision", Title: "repair", Content: "repair", Project: "proj-a", Scope: "project"}); err != nil {
			_ = s.Close()
			t.Fatalf("seed observation: %v", err)
		}
		if err := s.EnrollProject("proj-a"); err != nil {
			_ = s.Close()
			t.Fatalf("enroll project: %v", err)
		}
		_ = s.Close()

		withArgs(t, "engram", "cloud", "upgrade", "repair", "--project", "proj-a", "--apply")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("repair apply should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "class: ready") || !strings.Contains(stdout, "applied: false") {
			t.Fatalf("expected successful apply-flag execution output, got %q", stdout)
		}
	})

	t.Run("status defaults to planned when state is absent", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "cloud", "upgrade", "status", "--project", "proj-a")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("status should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "stage: planned") {
			t.Fatalf("expected planned default stage output, got %q", stdout)
		}
	})

	t.Run("rollback requires existing checkpoint state", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "cloud", "upgrade", "rollback", "--project", "proj-a")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal rollback exit without checkpoint state, got %v", recovered)
		}
		if !strings.Contains(stderr, "rollback requires existing upgrade checkpoint state") {
			t.Fatalf("expected missing-checkpoint rollback error, got %q", stderr)
		}
	})

	t.Run("rollback leaves existing cloud config in place", func(t *testing.T) {
		const token = "test-rollback-token-must-not-reach-sqlite"
		cfg := testConfig(t)
		if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://rollback.example.test", Token: token}); err != nil {
			t.Fatalf("seed current cloud config: %v", err)
		}
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{
			Project:     "proj-a",
			Stage:       store.UpgradeStageBootstrapPushed,
			RepairClass: store.UpgradeRepairClassRepairable,
			Snapshot: store.CloudUpgradeSnapshot{
				Captured:        true,
				ProjectEnrolled: false,
			},
		}); err != nil {
			_ = s.Close()
			t.Fatalf("seed rollback state: %v", err)
		}
		_ = s.Close()
		withArgs(t, "engram", "cloud", "upgrade", "rollback", "--project", "proj-a")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("rollback should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "stage: rolled_back") {
			t.Fatalf("expected rolled_back stage output, got %q", stdout)
		}
		data, err := os.ReadFile(filepath.Join(cfg.DataDir, "cloud.json"))
		if err != nil {
			t.Fatalf("read existing cloud config after rollback: %v", err)
		}
		if !strings.Contains(string(data), "rollback.example.test") || !strings.Contains(string(data), token) {
			t.Fatalf("expected rollback to leave existing cloud config intact, got %q", string(data))
		}
	})
}

func TestCmdCloudUpgradeHelpShowsGuidedWorkflow(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)
	cfg := testConfig(t)

	withArgs(t, "engram", "cloud", "upgrade", "--help")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("upgrade help should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "doctor -> repair -> bootstrap -> status/rollback") {
		t.Fatalf("expected guided workflow in help output, got %q", stdout)
	}
	if !strings.Contains(stdout, "use remirror only to rebuild cloud state from authoritative local data") {
		t.Fatalf("expected remirror recovery guidance in help output, got %q", stdout)
	}
	if !strings.Contains(stdout, "local SQLite remains source of truth") {
		t.Fatalf("expected local-first semantics in help output, got %q", stdout)
	}
}

func TestCloudUpgradeDocsMatchHelpAndLocalFirstSemantics(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)
	cfg := testConfig(t)

	withArgs(t, "engram", "cloud", "upgrade", "--help")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("upgrade help should succeed, panic=%v stderr=%q", recovered, stderr)
	}

	helpRequired := []string{
		"doctor -> repair -> bootstrap -> status/rollback",
		"use remirror only to rebuild cloud state from authoritative local data",
		"local SQLite remains source of truth",
	}
	for _, token := range helpRequired {
		if !strings.Contains(stdout, token) {
			t.Fatalf("help output missing %q, got %q", token, stdout)
		}
	}

	read := func(pathParts ...string) string {
		t.Helper()
		path := filepath.Join(pathParts...)
		bytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(bytes)
	}

	readme := read("..", "..", "README.md")
	docs := read("..", "..", "DOCS.md")
	agentSetup := read("..", "..", "docs", "AGENT-SETUP.md")
	plugins := read("..", "..", "docs", "PLUGINS.md")

	commandExamples := []string{
		"engram cloud upgrade doctor --project",
		"engram cloud upgrade repair --project",
		"engram cloud upgrade bootstrap --project",
		"engram cloud upgrade status --project",
	}
	for _, cmd := range commandExamples {
		if !strings.Contains(readme, cmd) {
			t.Fatalf("README missing command example %q", cmd)
		}
		if !strings.Contains(docs, cmd) {
			t.Fatalf("DOCS missing command example %q", cmd)
		}
	}

	localFirstTokens := []string{
		"local SQLite",
		"replication/shared access",
	}
	for _, token := range localFirstTokens {
		if !strings.Contains(strings.ToLower(readme), strings.ToLower(token)) {
			t.Fatalf("README missing local-first token %q", token)
		}
		if !strings.Contains(strings.ToLower(docs), strings.ToLower(token)) {
			t.Fatalf("DOCS missing local-first token %q", token)
		}
	}

	if !strings.Contains(strings.ToLower(agentSetup), "deferred") || !strings.Contains(agentSetup, "engram cloud") {
		t.Fatalf("AGENT-SETUP must describe deferred automation/manual cloud CLI flow")
	}
	if !strings.Contains(strings.ToLower(plugins), "deferred") || !strings.Contains(plugins, "engram cloud") {
		t.Fatalf("PLUGINS must describe deferred automation/manual cloud CLI flow")
	}
}

func TestCloudDashboardDocsEnablementFlowIsExecutable(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)
	cfg := testConfig(t)

	read := func(pathParts ...string) string {
		t.Helper()
		path := filepath.Join(pathParts...)
		bytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(bytes)
	}

	readme := read("..", "..", "README.md")
	docs := read("..", "..", "DOCS.md")
	for _, token := range []string{
		"engram cloud config --server",
		"engram cloud enroll smoke-project",
		"/dashboard/login",
		"/dashboard/contributors",
		"ENGRAM_CLOUD_TOKEN",
		"ENGRAM_JWT_SECRET",
		"ENGRAM_CLOUD_ADMIN",
	} {
		if !strings.Contains(readme, token) && !strings.Contains(docs, token) {
			t.Fatalf("expected docs-backed enablement token %q in README or DOCS", token)
		}
	}

	withArgs(t, "engram", "cloud", "config", "--server", "http://127.0.0.1:18080")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud config should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Cloud server set") {
		t.Fatalf("expected cloud config success output, got %q", stdout)
	}

	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	withArgs(t, "engram", "cloud", "status")
	stdout, stderr, recovered = captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud status should succeed after config, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Cloud status: configured") {
		t.Fatalf("expected configured cloud status output, got %q", stdout)
	}

	withArgs(t, "engram", "cloud", "enroll", "smoke-project")
	stdout, stderr, recovered = captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud enroll should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "enrolled for cloud sync") {
		t.Fatalf("expected enroll success output, got %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	enrolled, err := s.IsProjectEnrolled("smoke-project")
	if err != nil {
		t.Fatalf("check enrolled project: %v", err)
	}
	if !enrolled {
		t.Fatal("expected smoke-project to be enrolled after docs flow command sequence")
	}

	t.Setenv("ENGRAM_JWT_SECRET", strings.Repeat("x", 32))
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "smoke-project")
	t.Setenv("ENGRAM_CLOUD_ADMIN", "token-abc")

	var seen cloud.Config
	stubCloudStartupPort(t)
	runtimeStub := &stubCloudRuntimeServer{}
	oldRuntime := newCloudRuntime
	newCloudRuntime = func(_ context.Context, c cloud.Config) (cloudServerRuntime, error) {
		seen = c
		return runtimeStub, nil
	}
	t.Cleanup(func() { newCloudRuntime = oldRuntime })

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered = captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud serve should succeed for docs-backed authenticated runtime, panic=%v stderr=%q", recovered, stderr)
	}
	if !runtimeStub.started {
		t.Fatal("expected cloud runtime start to be called in docs-backed flow")
	}
	if seen.AdminToken != "token-abc" {
		t.Fatalf("expected ENGRAM_CLOUD_ADMIN to flow into runtime config, got %q", seen.AdminToken)
	}
}

func TestCmdCloudStatusHonorsEnvServerOverride(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://env-cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "env-token")

	withArgs(t, "engram", "cloud", "status")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Cloud status: configured") {
		t.Fatalf("expected configured output, got %q", stdout)
	}
	if !strings.Contains(stdout, "Server: https://env-cloud.example.test") {
		t.Fatalf("expected env server override to be reported, got %q", stdout)
	}
	if !strings.Contains(stdout, "Auth status: ready") {
		t.Fatalf("expected ready auth state with env token, got %q", stdout)
	}
}

func TestCmdCloudStatusSurfacesPersistedNonEnrolledPendingDiagnostic(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://env-cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "env-token")
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.MarkSyncBlocked(store.DefaultSyncTargetKey, constants.ReasonNonEnrolledPendingMutations, "pending cloud sync mutations are blocked because project(s) are not enrolled: alpha=2. Run `engram cloud enroll <project>` for each intended project or review enrollment."); err != nil {
		_ = s.Close()
		t.Fatalf("mark blocked: %v", err)
	}
	_ = s.Close()

	withArgs(t, "engram", "cloud", "status")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud status should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	for _, want := range []string{"Sync diagnostic: degraded", "reason_code: non_enrolled_pending_mutations", "engram cloud enroll <project>"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected cloud status output to contain %q, got %q", want, stdout)
		}
	}
}

func TestCmdCloudStatusRejectsInvalidEffectiveRuntimeServerURL(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://env-cloud.example.test?debug=1")
	withArgs(t, "engram", "cloud", "status")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit for invalid runtime server url, got %v", recovered)
	}
	if strings.Contains(stdout, "Cloud status: configured") {
		t.Fatalf("status must not report configured when runtime url is invalid, stdout=%q", stdout)
	}
	if !strings.Contains(stderr, "invalid cloud runtime server URL") || !strings.Contains(stderr, "query is not allowed") {
		t.Fatalf("expected runtime URL validation error in stderr, got %q", stderr)
	}
}

func TestResolveCloudRuntimeConfigReturnsErrorWhenPersistedConfigUnreadable(t *testing.T) {
	cfg := testConfig(t)
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "cloud.json"), []byte("{invalid-json"), 0644); err != nil {
		t.Fatalf("write invalid cloud config: %v", err)
	}

	runtimeCfg, err := resolveCloudRuntimeConfig(cfg)
	if err == nil {
		t.Fatal("expected cloud runtime config error for malformed cloud.json")
	}
	if !strings.Contains(err.Error(), "read cloud config") {
		t.Fatalf("expected read cloud config context, got %v", err)
	}
	if runtimeCfg != nil {
		t.Fatalf("expected nil runtime config on malformed file, got %+v", runtimeCfg)
	}
}

func TestResolveCloudRuntimeConfigUsesPersistedTokenAsFallback(t *testing.T) {
	// Issue #343: when ENGRAM_CLOUD_TOKEN is not set, the token stored in
	// cloud.json must be used so that `engram sync --cloud` works without
	// requiring users to export the env var in every shell session.
	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test", Token: "file-token"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")

	runtimeCfg, err := resolveCloudRuntimeConfig(cfg)
	if err != nil {
		t.Fatalf("resolve cloud runtime config: %v", err)
	}
	if runtimeCfg == nil {
		t.Fatal("expected non-nil cloud runtime config")
	}
	if runtimeCfg.Token != "file-token" {
		t.Fatalf("expected persisted token %q as fallback, got %q", "file-token", runtimeCfg.Token)
	}
	if runtimeCfg.ServerURL != "https://cloud.example.test" {
		t.Fatalf("expected server URL to remain available, got %q", runtimeCfg.ServerURL)
	}
}

func TestCmdCloudConfigRejectsInvalidServerURL(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	tests := []string{
		"cloud.example.test",
		"ftp://cloud.example.test",
		"http://",
		"://bad-url",
		"https://cloud.example.test?debug=1",
		"https://cloud.example.test#dev",
	}

	for _, input := range tests {
		t.Run(input, func(t *testing.T) {
			withArgs(t, "engram", "cloud", "config", "--server", input)
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
			if _, ok := recovered.(exitCode); !ok {
				t.Fatalf("expected fatal exit for invalid URL, got %v", recovered)
			}
			if !strings.Contains(stderr, "invalid server URL") {
				t.Fatalf("expected invalid server URL error, got %q", stderr)
			}
		})
	}
}

func TestCmdCloudConfigAcceptsValidServerURL(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	const savedToken = "stored-token"
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://previous.example.test", Token: savedToken}); err != nil {
		t.Fatalf("seed cloud config: %v", err)
	}
	withArgs(t, "engram", "cloud", "config", "--server", "https://cloud.example.test")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected cloud config success, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Cloud server set") {
		t.Fatalf("expected success output, got %q", stdout)
	}

	cc, err := loadCloudConfig(cfg)
	if err != nil {
		t.Fatalf("load cloud config: %v", err)
	}
	if cc == nil {
		t.Fatal("expected persisted cloud config")
	}
	if cc.ServerURL != "https://cloud.example.test" {
		t.Fatalf("expected persisted server URL, got %q", cc.ServerURL)
	}
	if cc.Token != savedToken {
		t.Fatal("expected existing cloud token to be preserved")
	}
}

func TestCmdCloudConfigCreatesMissingConfigAndPreservesLoadFailureFile(t *testing.T) {
	t.Run("missing config is saved as an empty config", func(t *testing.T) {
		stubExitWithPanic(t)
		stubRuntimeHooks(t)
		cfg := testConfig(t)

		withArgs(t, "engram", "cloud", "config", "--server", "https://cloud.example.test")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if recovered != nil || stderr != "" || !strings.Contains(stdout, "Cloud server set") {
			t.Fatalf("cloud config result = stdout %q stderr %q panic %v", stdout, stderr, recovered)
		}
		config, err := loadCloudConfig(cfg)
		if err != nil {
			t.Fatalf("load saved cloud config: %v", err)
		}
		if config.ServerURL != "https://cloud.example.test" || config.Token != "" {
			t.Fatalf("saved cloud config = %+v, want server-only config", config)
		}
	})

	t.Run("load failure is fatal and does not overwrite the file", func(t *testing.T) {
		stubExitWithPanic(t)
		stubRuntimeHooks(t)
		cfg := testConfig(t)
		path := filepath.Join(cfg.DataDir, "cloud.json")
		raw := []byte(`{"token":"stored-token"`)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("write malformed cloud config: %v", err)
		}

		withArgs(t, "engram", "cloud", "config", "--server", "https://cloud.example.test")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("cloud config load failure panic = %v, want fatal exit", recovered)
		}
		if stdout != "" || !strings.Contains(stderr, "engram:") {
			t.Fatalf("cloud config load failure output = stdout %q stderr %q", stdout, stderr)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read cloud config after failed update: %v", err)
		}
		if string(after) != string(raw) {
			t.Fatalf("cloud config was overwritten after load failure: %q", after)
		}
	})
}

func TestCmdCloudStatusSurfacesCloudConfigParseError(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "cloud.json"), []byte("{invalid-json"), 0644); err != nil {
		t.Fatalf("write invalid cloud config: %v", err)
	}

	withArgs(t, "engram", "cloud", "status")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit on malformed cloud config, got %v", recovered)
	}
	if strings.Contains(stdout, "Cloud status: not configured") {
		t.Fatalf("cloud status must surface parse error instead of not configured, stdout=%q", stdout)
	}
	if !strings.Contains(stderr, "unable to read cloud runtime config") || !strings.Contains(stderr, "invalid") {
		t.Fatalf("expected parse error surfaced in stderr, got %q", stderr)
	}
}

func TestCmdCloudServeStartsCloudRuntime(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_JWT_SECRET", strings.Repeat("x", 32))
	t.Setenv("ENGRAM_CLOUD_HOST", "0.0.0.0")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_MAX_PUSH_BYTES", "10485760")

	var seen cloud.Config
	stubCloudStartupPort(t)
	runtimeStub := &stubCloudRuntimeServer{}
	oldRuntime := newCloudRuntime
	newCloudRuntime = func(_ context.Context, c cloud.Config) (cloudServerRuntime, error) {
		seen = c
		return runtimeStub, nil
	}
	t.Cleanup(func() { newCloudRuntime = oldRuntime })

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud serve should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !runtimeStub.started {
		t.Fatal("expected cloud runtime server Start to be called")
	}
	if seen.JWTSecret == "" {
		t.Fatal("expected cloud runtime config to include jwt secret")
	}
	if seen.BindHost != "0.0.0.0" {
		t.Fatalf("expected cloud runtime config bind host from env, got %q", seen.BindHost)
	}
	if seen.MaxPushBodyBytes != 10485760 {
		t.Fatalf("expected cloud runtime max push bytes from env, got %d", seen.MaxPushBodyBytes)
	}
}

func TestCmdCloudServeRequiresAuthTokenByDefault(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

	originalListen := listenCloudDuringStartup
	t.Cleanup(func() { listenCloudDuringStartup = originalListen })
	listenCloudDuringStartup = func(string, string) (net.Listener, error) {
		t.Fatal("cloud serve attempted to listen with invalid auth configuration")
		return nil, nil
	}
	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_CLOUD_TOKEN") {
		t.Fatalf("expected auth token requirement error, got %q", stderr)
	}
}

func TestCmdCloudServeRequiresProjectAllowlistByDefault(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_CLOUD_ALLOWED_PROJECTS") {
		t.Fatalf("expected project allowlist requirement error, got %q", stderr)
	}
}

func TestCmdCloudServeRequiresProjectAllowlistInInsecureMode(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_CLOUD_ALLOWED_PROJECTS") {
		t.Fatalf("expected insecure allowlist requirement error, got %q", stderr)
	}
}

func TestCmdCloudServeInsecureModeDoesNotRequireJWTServiceStartup(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")
	t.Setenv("ENGRAM_JWT_SECRET", "short")

	stubCloudStartupPort(t)
	runtimeStub := &stubCloudRuntimeServer{}
	oldRuntime := newCloudRuntime
	newCloudRuntime = func(_ context.Context, c cloud.Config) (cloudServerRuntime, error) {
		return runtimeStub, nil
	}
	t.Cleanup(func() { newCloudRuntime = oldRuntime })

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if recovered != nil {
		t.Fatalf("expected insecure cloud serve startup to continue without JWT-backed auth service, panic=%v stderr=%q", recovered, stderr)
	}
	if !runtimeStub.started {
		t.Fatal("expected cloud runtime start to be called")
	}
	if strings.Contains(stderr, "jwt secret") || strings.Contains(stderr, "ErrSecretTooShort") {
		t.Fatalf("expected insecure startup to ignore jwt secret validation, stderr=%q", stderr)
	}
}

func TestCmdCloudServeInsecureModeRejectsDashboardAdminToken(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")
	t.Setenv("ENGRAM_CLOUD_ADMIN", "admin-token")

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_CLOUD_ADMIN") || !strings.Contains(stderr, "ENGRAM_CLOUD_INSECURE_NO_AUTH") {
		t.Fatalf("expected clear insecure/admin conflict error, got %q", stderr)
	}
}

func TestCmdCloudServeAuthenticatedModeRequiresExplicitJWTSecret(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_JWT_SECRET", "")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_JWT_SECRET") || !strings.Contains(stderr, "non-default") {
		t.Fatalf("expected explicit jwt secret requirement error, got %q", stderr)
	}
}

func TestCmdCloudServeAuthenticatedModeRejectsDefaultJWTSecret(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_JWT_SECRET", cloud.DefaultJWTSecret)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_JWT_SECRET") || !strings.Contains(stderr, "default") {
		t.Fatalf("expected default jwt secret rejection, got %q", stderr)
	}
}

func TestUnconfiguredCloudKeepsLocalCommandDefaults(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	t.Setenv("ENGRAM_CLOUD_SERVER", "")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")

	cfg := testConfig(t)

	withArgs(t, "engram", "serve", "9011")
	_, _, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
	if recovered != nil {
		t.Fatalf("serve should keep local path with no cloud config, got %v", recovered)
	}

	withArgs(t, "engram", "mcp")
	_, _, recovered = captureOutputAndRecover(t, func() { cmdMCP(cfg) })
	if recovered != nil {
		t.Fatalf("mcp should keep local path with no cloud config, got %v", recovered)
	}

	withArgs(t, "engram", "search")
	_, searchErr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
	if code, ok := recovered.(exitCode); !ok || int(code) != 1 {
		t.Fatalf("search missing query should keep exit code 1, got %v", recovered)
	}
	if !strings.Contains(searchErr, "usage: engram search <query>") {
		t.Fatalf("unexpected search usage: %q", searchErr)
	}

	withArgs(t, "engram", "context")
	ctxOut, ctxErr, recovered := captureOutputAndRecover(t, func() { cmdContext(cfg) })
	if recovered != nil {
		t.Fatalf("context should not exit, got %v", recovered)
	}
	if ctxErr != "" {
		t.Fatalf("context stderr must be empty, got %q", ctxErr)
	}
	if !strings.Contains(ctxOut, "No previous session memories found") {
		t.Fatalf("unexpected context output: %q", ctxOut)
	}

	withArgs(t, "engram", "sync", "--status")
	_, _, recovered = captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil {
		t.Fatalf("sync --status should keep local path with no cloud config, got %v", recovered)
	}
}

func TestCmdServeWiresPersistedSyncStatusProvider(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_PROJECT", "proj-a")
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	withArgs(t, "engram", "serve")

	newHTTPServer = func(s *store.Store, _ int) *engramsrv.Server {
		return engramsrv.New(s, 0)
	}
	startHTTP = func(srv *engramsrv.Server) error {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected /sync/status=200, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"enabled":true`) {
			t.Fatalf("expected configured sync status provider, got body=%q", rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"phase":"idle"`) {
			t.Fatalf("expected idle phase from persisted sync state, got body=%q", rec.Body.String())
		}
		return nil
	}

	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cmdServe should not fail, panic=%v stderr=%q", recovered, stderr)
	}
}

func TestCmdCloudServeRejectsInsecureModeWhenTokenIsSet(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_CLOUD_ALLOWED_PROJECTS", "proj-a")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "1")

	withArgs(t, "engram", "cloud", "serve")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCloud(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "ENGRAM_CLOUD_INSECURE_NO_AUTH") || !strings.Contains(stderr, "ENGRAM_CLOUD_TOKEN") {
		t.Fatalf("expected conflicting auth config error, got %q", stderr)
	}
}

func TestCmdServeSyncStatusUsesDetectedProjectScopedState(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.MarkSyncFailure(cloudTargetKeyForProject("proj-a"), "network timeout", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("mark sync failure: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	t.Setenv("ENGRAM_PROJECT", "proj-a")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	withArgs(t, "engram", "serve")

	newHTTPServer = func(s *store.Store, _ int) *engramsrv.Server {
		return engramsrv.New(s, 0)
	}
	startHTTP = func(srv *engramsrv.Server) error {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected /sync/status=200, got %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `"enabled":true`) {
			t.Fatalf("expected enabled=true, got body=%q", body)
		}
		if !strings.Contains(body, `"phase":"degraded"`) || !strings.Contains(body, `"reason_code":"transport_failed"`) {
			t.Fatalf("expected persisted project-scoped degraded sync status, got body=%q", body)
		}
		return nil
	}

	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cmdServe should not fail, panic=%v stderr=%q", recovered, stderr)
	}
}

func TestCmdServeSyncStatusUsesCurrentProjectWhenNoOverrideResolves(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	t.Setenv("ENGRAM_PROJECT", "")

	oldDetectProject := detectProject
	detectProject = func(string) string { return "" }
	t.Cleanup(func() { detectProject = oldDetectProject })

	withArgs(t, "engram", "serve")
	newHTTPServer = func(s *store.Store, _ int) *engramsrv.Server {
		return engramsrv.New(s, 0)
	}
	startHTTP = func(srv *engramsrv.Server) error {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected /sync/status=200, got %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `"enabled":false`) {
			t.Fatalf("expected enabled=false for the unresolved current project, got body=%q", body)
		}
		if !strings.Contains(body, `"reason_code":"blocked_unenrolled"`) {
			t.Fatalf("expected blocked_unenrolled reason code for the current project, got body=%q", body)
		}
		return nil
	}

	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cmdServe should not fail, panic=%v stderr=%q", recovered, stderr)
	}
}

func TestCmdServeSyncStatusAllowsProjectOverridePerRequest(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-b"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll proj-b: %v", err)
	}
	if err := s.MarkSyncFailure(cloudTargetKeyForProject("proj-a"), "timeout a", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("mark proj-a degraded: %v", err)
	}
	if err := s.MarkSyncHealthy(cloudTargetKeyForProject("proj-b")); err != nil {
		_ = s.Close()
		t.Fatalf("mark proj-b healthy: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	t.Setenv("ENGRAM_PROJECT", "proj-a")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	withArgs(t, "engram", "serve")

	newHTTPServer = func(s *store.Store, _ int) *engramsrv.Server {
		return engramsrv.New(s, 0)
	}
	startHTTP = func(srv *engramsrv.Server) error {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sync/status?project=proj-b", nil)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected /sync/status=200, got %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `"phase":"healthy"`) {
			t.Fatalf("expected project override to use proj-b healthy state, got body=%q", body)
		}
		return nil
	}

	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdServe(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cmdServe should not fail, panic=%v stderr=%q", recovered, stderr)
	}
}

func TestStoreSyncStatusProviderRequiresExplicitProjectScope(t *testing.T) {
	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	status := storeSyncStatusProvider{store: s, defaultProject: "", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false when no project scope resolves, got %+v", status)
	}
	if status.Phase != store.SyncLifecycleIdle {
		t.Fatalf("expected idle phase without explicit project scope, got %q", status.Phase)
	}
	if status.ReasonCode != "project_required" {
		t.Fatalf("expected project_required reason code, got %q", status.ReasonCode)
	}
	if !strings.Contains(status.ReasonMessage, "explicit project") {
		t.Fatalf("expected explicit project message, got %q", status.ReasonMessage)
	}
}

func TestSyncStatusUsesLastSuccessfulSyncAfterLifecycleDegrades(t *testing.T) {
	lastSuccess := "2026-08-30T10:00:00Z"
	status := syncStatusFromState(&store.SyncState{
		Lifecycle:           store.SyncLifecycleDegraded,
		LastSuccessAt:       &lastSuccess,
		ConsecutiveFailures: 1,
	})
	if status.LastSyncAt == nil || !status.LastSyncAt.Equal(time.Date(2026, 8, 30, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("last_sync_at = %v, want last successful sync", status.LastSyncAt)
	}
}

func TestStoreSyncStatusProviderDisabledWhenCloudNotConfigured(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	status := storeSyncStatusProvider{store: s, defaultProject: "proj-a", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false when cloud runtime config is absent, got %+v", status)
	}
	if status.ReasonCode != "cloud_not_configured" {
		t.Fatalf("expected cloud_not_configured reason, got %q", status.ReasonCode)
	}
}

func TestStoreSyncStatusProviderDoesNotFallbackToLegacyGlobalStateWithoutProjectScope(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	if err := s.MarkSyncFailure(cloudTargetKeyForProject(""), "legacy global state", time.Now().UTC().Add(30*time.Second)); err != nil {
		t.Fatalf("seed legacy global sync state: %v", err)
	}

	status := storeSyncStatusProvider{store: s, defaultProject: "", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false when project scope is unresolved, got %+v", status)
	}
	if status.ReasonCode != "cloud_not_configured" {
		t.Fatalf("expected cloud_not_configured reason without project scope, got %q", status.ReasonCode)
	}
}

func TestStoreSyncStatusProviderUsesPersistedStateWhenCloudConfigMissing(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncBlocked(targetKey, constants.ReasonBlockedUnenrolled, "project \"proj-a\" is not enrolled for cloud sync"); err != nil {
		t.Fatalf("seed blocked sync state: %v", err)
	}

	status := storeSyncStatusProvider{store: s, defaultProject: "proj-a", cfg: cfg}.Status("")
	if !status.Enabled {
		t.Fatalf("expected enabled=true when persisted sync state exists, got %+v", status)
	}
	if status.ReasonCode != constants.ReasonBlockedUnenrolled {
		t.Fatalf("expected persisted reason %q, got %q", constants.ReasonBlockedUnenrolled, status.ReasonCode)
	}
	if status.Phase != store.SyncLifecycleDegraded {
		t.Fatalf("expected degraded phase from persisted sync state, got %q", status.Phase)
	}
}

func TestStoreSyncStatusProviderDoesNotUsePersistedStateWhenProjectNotEnrolled(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(targetKey, "stale network timeout", time.Now().UTC().Add(30*time.Second)); err != nil {
		t.Fatalf("seed stale degraded sync state: %v", err)
	}

	status := storeSyncStatusProvider{store: s, defaultProject: "proj-a", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false when project is not enrolled, got %+v", status)
	}
	if status.ReasonCode != constants.ReasonBlockedUnenrolled {
		t.Fatalf("expected reason %q when project is not enrolled, got %q", constants.ReasonBlockedUnenrolled, status.ReasonCode)
	}
	if !strings.Contains(status.ReasonMessage, "not enrolled") {
		t.Fatalf("expected not enrolled message, got %q", status.ReasonMessage)
	}
}

func TestCloudDashboardStatusProviderSanitizesManifestErrors(t *testing.T) {
	provider := cloudDashboardStatusProvider{
		store:    stubManifestReader{err: errors.New("dial tcp 10.0.0.10:443: connection refused")},
		projects: []string{"proj-a"},
	}

	status := provider.Status()
	if status.Phase != "degraded" {
		t.Fatalf("expected degraded phase, got %q", status.Phase)
	}
	if status.ReasonCode != constants.ReasonTransportFailed {
		t.Fatalf("expected reason code %q, got %q", constants.ReasonTransportFailed, status.ReasonCode)
	}
	if status.ReasonMessage != "cloud sync status is temporarily unavailable" {
		t.Fatalf("expected sanitized user-facing message, got %q", status.ReasonMessage)
	}
	if strings.Contains(status.ReasonMessage, "10.0.0.10") || strings.Contains(status.ReasonMessage, "connection refused") {
		t.Fatalf("expected backend details to be hidden from reason_message, got %q", status.ReasonMessage)
	}
}

func TestStoreSyncStatusProviderPrefersCloudConfigErrorOverPersistedState(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(targetKey, "stale network timeout", time.Now().UTC().Add(30*time.Second)); err != nil {
		t.Fatalf("seed stale degraded sync state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "cloud.json"), []byte("{invalid-json"), 0644); err != nil {
		t.Fatalf("write invalid cloud config: %v", err)
	}

	status := storeSyncStatusProvider{store: s, defaultProject: "proj-a", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false when runtime cloud config is malformed, got %+v", status)
	}
	if status.ReasonCode != "cloud_config_error" {
		t.Fatalf("expected cloud_config_error reason, got %q", status.ReasonCode)
	}
}

func TestStoreSyncStatusProviderRejectsInvalidRuntimeServerURL(t *testing.T) {
	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test?debug=1")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	status := storeSyncStatusProvider{store: s, defaultProject: "proj-a", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false for malformed runtime server URL, got %+v", status)
	}
	if status.ReasonCode != "cloud_config_error" {
		t.Fatalf("expected cloud_config_error reason, got %q", status.ReasonCode)
	}
	if !strings.Contains(status.ReasonMessage, "invalid cloud runtime server URL") {
		t.Fatalf("expected invalid runtime URL context, got %q", status.ReasonMessage)
	}
}

func TestStoreSyncStatusProviderRequiresProjectEvenWhenCloudConfigured(t *testing.T) {
	cfg := testConfig(t)
	if err := saveCloudConfig(cfg, &cloudConfig{ServerURL: "https://cloud.example.test"}); err != nil {
		t.Fatalf("save cloud config: %v", err)
	}
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	status := storeSyncStatusProvider{store: s, defaultProject: "", cfg: cfg}.Status("")
	if status.Enabled {
		t.Fatalf("expected enabled=false when project scope is unresolved, got %+v", status)
	}
	if status.ReasonCode != "project_required" {
		t.Fatalf("expected project_required reason_code, got %q", status.ReasonCode)
	}
}

func TestCmdSetupDirectAndInteractive(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	cfg := testConfig(t)

	setupInstallAgent = func(agent string) (*setup.Result, error) {
		if agent == "broken" {
			return nil, errors.New("install failed")
		}
		return &setup.Result{Agent: agent, Destination: "/tmp/dest", Files: 2}, nil
	}

	withArgs(t, "engram", "setup", "codex")
	out, errOut, recovered := captureOutputAndRecover(t, func() { cmdSetup(cfg) })
	if recovered != nil || errOut != "" {
		t.Fatalf("direct setup should succeed, panic=%v stderr=%q", recovered, errOut)
	}
	if !strings.Contains(out, "Installed codex plugin") {
		t.Fatalf("unexpected direct setup output: %q", out)
	}

	withArgs(t, "engram", "setup", "broken")
	_, errOut, recovered = captureOutputAndRecover(t, func() { cmdSetup(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(errOut, "install failed") {
		t.Fatalf("expected direct setup fatal, panic=%v stderr=%q", recovered, errOut)
	}

	setupSupportedAgents = func() []setup.Agent {
		return []setup.Agent{{Name: "opencode", Description: "OpenCode", InstallDir: "/tmp/opencode"}}
	}
	scanInputLine = func(a ...any) (int, error) {
		p := a[0].(*string)
		*p = "1"
		return 1, nil
	}

	withArgs(t, "engram", "setup")
	out, errOut, recovered = captureOutputAndRecover(t, func() { cmdSetup(cfg) })
	if recovered != nil || errOut != "" {
		t.Fatalf("interactive setup should succeed, panic=%v stderr=%q", recovered, errOut)
	}
	if !strings.Contains(out, "Installing opencode plugin") {
		t.Fatalf("unexpected interactive setup output: %q", out)
	}

	scanInputLine = func(a ...any) (int, error) {
		p := a[0].(*string)
		*p = "99"
		return 1, nil
	}
	withArgs(t, "engram", "setup")
	_, errOut, recovered = captureOutputAndRecover(t, func() { cmdSetup(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(errOut, "Invalid choice") {
		t.Fatalf("expected invalid choice exit, panic=%v stderr=%q", recovered, errOut)
	}
}

func TestCmdExportDefaultAndCmdImportErrors(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)

	cfg := testConfig(t)
	stubExitWithPanic(t)

	mustSeedObservation(t, cfg, "s-exp-default", "proj", "note", "title", "content", "project")

	withArgs(t, "engram", "export")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() {
		if _, err := cmdExport(cfg); err != nil {
			fatal(err)
		}
	})
	if recovered != nil || stderr != "" {
		t.Fatalf("export default should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Exported to engram-export.json") {
		t.Fatalf("unexpected default export output: %q", stdout)
	}
	if _, err := os.Stat(filepath.Join(workDir, "engram-export.json")); err != nil {
		t.Fatalf("expected default export file: %v", err)
	}

	badPath := filepath.Join(workDir, "missing", "out.json")
	withArgs(t, "engram", "export", badPath)
	_, stderr, recovered = captureOutputAndRecover(t, func() {
		if _, err := cmdExport(cfg); err != nil {
			fatal(err)
		}
	})
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(stderr, "out.json") {
		t.Fatalf("expected export write fatal, panic=%v stderr=%q", recovered, stderr)
	}

	withArgs(t, "engram", "import")
	_, stderr, recovered = captureOutputAndRecover(t, func() { cmdImport(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(stderr, "usage: engram import") {
		t.Fatalf("expected import usage exit, panic=%v stderr=%q", recovered, stderr)
	}

	withArgs(t, "engram", "import", filepath.Join(workDir, "nope.json"))
	_, stderr, recovered = captureOutputAndRecover(t, func() { cmdImport(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(stderr, "read") {
		t.Fatalf("expected import read fatal, panic=%v stderr=%q", recovered, stderr)
	}

	invalidJSON := filepath.Join(workDir, "invalid.json")
	if err := os.WriteFile(invalidJSON, []byte("{invalid"), 0644); err != nil {
		t.Fatalf("write invalid json: %v", err)
	}
	withArgs(t, "engram", "import", invalidJSON)
	_, stderr, recovered = captureOutputAndRecover(t, func() { cmdImport(cfg) })
	if _, ok := recovered.(exitCode); !ok || !strings.Contains(stderr, "parse") {
		t.Fatalf("expected import parse fatal, panic=%v stderr=%q", recovered, stderr)
	}
}

func TestMainDispatchServeMCPAndTUI(t *testing.T) {
	stubRuntimeHooks(t)

	t.Setenv("ENGRAM_DATA_DIR", t.TempDir())
	withArgs(t, "engram", "serve", "8088")
	_, stderr, recovered := captureOutputAndRecover(t, func() { main() })
	if recovered != nil || stderr != "" {
		t.Fatalf("serve dispatch failed: panic=%v stderr=%q", recovered, stderr)
	}

	withArgs(t, "engram", "mcp")
	_, stderr, recovered = captureOutputAndRecover(t, func() { main() })
	if recovered != nil || stderr != "" {
		t.Fatalf("mcp dispatch failed: panic=%v stderr=%q", recovered, stderr)
	}

	withArgs(t, "engram", "tui")
	_, stderr, recovered = captureOutputAndRecover(t, func() { main() })
	if recovered != nil || stderr != "" {
		t.Fatalf("tui dispatch failed: panic=%v stderr=%q", recovered, stderr)
	}
}

func TestMainTUISkipsOuterUpdateCheck(t *testing.T) {
	stubRuntimeHooks(t)
	t.Setenv("ENGRAM_DATA_DIR", t.TempDir())
	withArgs(t, "engram", "tui")

	checks := 0
	checkForUpdates = func(string) versioncheck.CheckResult {
		checks++
		return versioncheck.CheckResult{Status: versioncheck.StatusUpToDate}
	}

	_, stderr, recovered := captureOutputAndRecover(t, func() { main() })
	if recovered != nil || stderr != "" {
		t.Fatalf("tui dispatch failed: panic=%v stderr=%q", recovered, stderr)
	}
	if checks != 0 {
		t.Fatalf("outer tui update checks = %d, want 0", checks)
	}
}

func TestStoreInitFailurePaths(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	cfg := testConfig(t)
	importFile := filepath.Join(t.TempDir(), "import.json")
	if err := os.WriteFile(importFile, []byte(`{"version":"0.1.0","exported_at":"2026-01-01T00:00:00Z","sessions":[],"observations":[],"prompts":[]}`), 0644); err != nil {
		t.Fatalf("write import file: %v", err)
	}

	storeNew = func(store.Config) (*store.Store, error) {
		return nil, errors.New("store init failed")
	}

	cmds := []func(store.Config){
		func(cfg store.Config) {
			if err := cmdServe(cfg); err != nil {
				fatal(err)
			}
		},
		cmdMCP,
		cmdTUI,
		cmdSearch,
		cmdSave,
		cmdTimeline,
		cmdContext,
		cmdStats,
		func(cfg store.Config) {
			if _, err := cmdExport(cfg); err != nil {
				fatal(err)
			}
		},
		cmdImport,
		cmdSync,
	}

	argsByCmd := [][]string{
		{"engram", "serve"},
		{"engram", "mcp"},
		{"engram", "tui"},
		{"engram", "search", "q"},
		{"engram", "save", "t", "c"},
		{"engram", "timeline", "1"},
		{"engram", "context"},
		{"engram", "stats"},
		{"engram", "export"},
		{"engram", "import", importFile},
		{"engram", "sync"},
	}

	for i, fn := range cmds {
		withArgs(t, argsByCmd[i]...)
		_, stderr, recovered := captureOutputAndRecover(t, func() { fn(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("command %d: expected exit panic, got %v", i, recovered)
		}
		if !strings.Contains(stderr, "store init failed") {
			t.Fatalf("command %d: expected store failure stderr, got %q", i, stderr)
		}
	}
}

func TestUsageAndValidationExits(t *testing.T) {
	cfg := testConfig(t)
	stubExitWithPanic(t)

	tests := []struct {
		name       string
		args       []string
		run        func(store.Config)
		errSubstr  string
		stderrOnly bool
	}{
		{name: "search usage", args: []string{"engram", "search"}, run: cmdSearch, errSubstr: "usage: engram search"},
		{name: "search missing query", args: []string{"engram", "search", "--limit", "3"}, run: cmdSearch, errSubstr: "search query is required"},
		{name: "save usage", args: []string{"engram", "save", "title"}, run: cmdSave, errSubstr: "usage: engram save"},
		{name: "timeline usage", args: []string{"engram", "timeline"}, run: cmdTimeline, errSubstr: "usage: engram timeline"},
		{name: "timeline invalid id", args: []string{"engram", "timeline", "abc"}, run: cmdTimeline, errSubstr: "invalid observation id"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withArgs(t, tc.args...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { tc.run(cfg) })
			if _, ok := recovered.(exitCode); !ok {
				t.Fatalf("expected exit panic, got %v", recovered)
			}
			if !strings.Contains(stderr, tc.errSubstr) {
				t.Fatalf("stderr missing %q: %q", tc.errSubstr, stderr)
			}
		})
	}
}

func TestMainDispatchRemainingCommands(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	withCwd(t, t.TempDir())

	dataDir := t.TempDir()
	t.Setenv("ENGRAM_DATA_DIR", dataDir)

	seedCfg, scErr := store.DefaultConfig()
	if scErr != nil {
		t.Fatalf("DefaultConfig: %v", scErr)
	}
	seedCfg.DataDir = dataDir
	focusID := mustSeedObservation(t, seedCfg, "s-main", "main-proj", "note", "focus", "focus content", "project")
	t.Setenv("ENGRAM_PROJECT", "main-proj")

	importFile := filepath.Join(t.TempDir(), "import.json")
	if err := os.WriteFile(importFile, []byte(`{"version":"0.1.0","exported_at":"2026-01-01T00:00:00Z","sessions":[],"observations":[],"prompts":[]}`), 0644); err != nil {
		t.Fatalf("write import file: %v", err)
	}

	setupInstallAgent = func(agent string) (*setup.Result, error) {
		return &setup.Result{Agent: agent, Destination: "/tmp/dest", Files: 1}, nil
	}

	tests := []struct {
		name string
		args []string
	}{
		{name: "search", args: []string{"engram", "search", "focus"}},
		{name: "save", args: []string{"engram", "save", "t", "c"}},
		{name: "timeline", args: []string{"engram", "timeline", fmt.Sprintf("%d", focusID)}},
		{name: "context", args: []string{"engram", "context", "main-proj"}},
		{name: "stats", args: []string{"engram", "stats"}},
		{name: "export", args: []string{"engram", "export", filepath.Join(t.TempDir(), "exp.json")}},
		{name: "import", args: []string{"engram", "import", importFile}},
		{name: "sync", args: []string{"engram", "sync", "--all"}},
		{name: "setup", args: []string{"engram", "setup", "codex"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withArgs(t, tc.args...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { main() })
			if recovered != nil {
				t.Fatalf("main panic for %s: %v stderr=%q", tc.name, recovered, stderr)
			}
		})
	}
}

func TestCmdSyncAdditionalBranches(t *testing.T) {
	stubExitWithPanic(t)

	t.Run("all projects empty export message", func(t *testing.T) {
		workDir := t.TempDir()
		withCwd(t, workDir)
		cfg := testConfig(t)

		withArgs(t, "engram", "sync", "--all")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("expected clean run, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Exporting ALL memories") || !strings.Contains(stdout, "Nothing new to sync") {
			t.Fatalf("unexpected output: %q", stdout)
		}
	})

	t.Run("status parse error", func(t *testing.T) {
		workDir := t.TempDir()
		withCwd(t, workDir)
		cfg := testConfig(t)

		if err := os.MkdirAll(filepath.Join(workDir, ".engram"), 0755); err != nil {
			t.Fatalf("mkdir .engram: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".engram", "manifest.json"), []byte("{bad json"), 0644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}

		withArgs(t, "engram", "sync", "--status")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal exit, got %v", recovered)
		}
		if !strings.Contains(stderr, "parse manifest") {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
	})

	t.Run("import parse error", func(t *testing.T) {
		workDir := t.TempDir()
		withCwd(t, workDir)
		cfg := testConfig(t)

		if err := os.MkdirAll(filepath.Join(workDir, ".engram"), 0755); err != nil {
			t.Fatalf("mkdir .engram: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".engram", "manifest.json"), []byte("{bad json"), 0644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}

		withArgs(t, "engram", "sync", "--import")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal exit, got %v", recovered)
		}
		if !strings.Contains(stderr, "parse manifest") {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
	})

	t.Run("export parse error", func(t *testing.T) {
		workDir := t.TempDir()
		withCwd(t, workDir)
		cfg := testConfig(t)

		if err := os.MkdirAll(filepath.Join(workDir, ".engram"), 0755); err != nil {
			t.Fatalf("mkdir .engram: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".engram", "manifest.json"), []byte("{bad json"), 0644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}

		withArgs(t, "engram", "sync")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal exit, got %v", recovered)
		}
		if !strings.Contains(stderr, "parse manifest") {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
	})
}

func TestCmdSyncCloudPreflightMissingServerMarksConfigError(t *testing.T) {
	stubExitWithPanic(t)
	workDir := t.TempDir()
	withCwd(t, workDir)

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_SYNC", "1")

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "cloud_config_error") {
		t.Fatalf("expected cloud_config_error stderr, got %q", stderr)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	state, err := s.GetSyncState(cloudTargetKeyForProject("proj-a"))
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.ReasonCode == nil || *state.ReasonCode != "cloud_config_error" {
		t.Fatalf("expected cloud_config_error reason code, got %v", state.ReasonCode)
	}
}

func TestCmdSyncCloudPreflightSurfacesCloudConfigParseError(t *testing.T) {
	stubExitWithPanic(t)
	workDir := t.TempDir()
	withCwd(t, workDir)

	cfg := testConfig(t)
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "cloud.json"), []byte("{invalid-json"), 0644); err != nil {
		t.Fatalf("write invalid cloud config: %v", err)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	_ = s.Close()

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "cloud sync config error") || !strings.Contains(stderr, "invalid") {
		t.Fatalf("expected cloud config parse error surfaced, got %q", stderr)
	}
	if strings.Contains(stderr, "auth_required") || strings.Contains(stderr, "cloud server is missing") {
		t.Fatalf("expected parse error to be surfaced directly, got %q", stderr)
	}
}

func TestPreflightCloudSyncAllowsEmptyTokenWhenServerConfigured(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	t.Setenv("ENGRAM_CLOUD_SERVER", "http://127.0.0.1:9090")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_INSECURE_NO_AUTH", "")

	cc, err := preflightCloudSync(s, cfg, "proj-a", true)
	if err != nil {
		t.Fatalf("preflight should allow missing token when server is configured: %v", err)
	}
	if cc == nil {
		t.Fatal("expected non-nil cloud config")
	}
	if cc.Token != "" {
		t.Fatalf("expected empty token passthrough in insecure mode, got %q", cc.Token)
	}
}

func TestCmdSyncCloudInvalidRuntimeServerURLMarkedConfigError(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "://bad-url")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "invalid cloud runtime server URL") {
		t.Fatalf("expected runtime server URL validation error, got %q", stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(cloudTargetKeyForProject("proj-a"))
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.ReasonCode == nil || *state.ReasonCode != "cloud_config_error" {
		t.Fatalf("expected reason_code=%q, got %v", "cloud_config_error", state.ReasonCode)
	}
}

func TestCmdSyncCloudStatusTransportConfigErrorIsReadOnly(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "://bad-url")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	withArgs(t, "engram", "sync", "--cloud", "--status", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "invalid cloud runtime server URL") {
		t.Fatalf("expected runtime server URL validation error, got %q", stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(cloudTargetKeyForProject("proj-a"))
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.ReasonCode != nil {
		t.Fatalf("status path must be side-effect free; expected nil reason_code, got %v", *state.ReasonCode)
	}
}

func TestCmdSyncCloudStatusPrintsProjectScopedChunkCounts(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "")

	oldSyncStatus := syncStatus
	syncStatus = func(_ *engramsync.Syncer) (int, int, int, error) {
		return 3, 7, 2, nil
	}
	t.Cleanup(func() { syncStatus = oldSyncStatus })

	withArgs(t, "engram", "sync", "--cloud", "--status", "--project", "proj-a")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("sync --cloud --status should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Cloud sync status (project=\"proj-a\")") {
		t.Fatalf("expected cloud sync status header, got %q", stdout)
	}
	if !strings.Contains(stdout, "Local chunks:    3") || !strings.Contains(stdout, "Remote chunks:   7") || !strings.Contains(stdout, "Pending import:  2") {
		t.Fatalf("expected local/remote/pending chunk counts in output, got %q", stdout)
	}
	if strings.Contains(stdout, "not project-scoped") {
		t.Fatalf("stale non-project-scoped disclaimer must not be shown, got %q", stdout)
	}
}

func TestMarkCloudSyncFailureClassifiesHTTPStatusCodes(t *testing.T) {
	tests := []struct {
		name       string
		syncErr    error
		expectCode string
	}{
		{
			name:       "401 maps to auth_required",
			syncErr:    &remote.HTTPStatusError{Operation: "fetch manifest", StatusCode: http.StatusUnauthorized, Body: "unauthorized"},
			expectCode: constants.ReasonAuthRequired,
		},
		{
			name:       "403 maps to policy_forbidden",
			syncErr:    &remote.HTTPStatusError{Operation: "fetch manifest", StatusCode: http.StatusForbidden, Body: "forbidden"},
			expectCode: constants.ReasonPolicyForbidden,
		},
		{
			name:       "generic failures remain transport_failed",
			syncErr:    errors.New("dial tcp timeout"),
			expectCode: constants.ReasonTransportFailed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			s, err := store.New(cfg)
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			defer s.Close()
			targetKey := cloudTargetKeyForProject("proj-a")
			markCloudSyncFailure(s, targetKey, tc.syncErr)

			state, err := s.GetSyncState(targetKey)
			if err != nil {
				t.Fatalf("get sync state: %v", err)
			}
			if state.ReasonCode == nil || *state.ReasonCode != tc.expectCode {
				t.Fatalf("expected reason_code=%q, got %v", tc.expectCode, state.ReasonCode)
			}
		})
	}
}

func TestMarkCloudSyncFailureStoresRepairGuidance(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	targetKey := cloudTargetKeyForProject("proj-a")
	syncErr := &remote.HTTPStatusError{
		Operation:  "push chunk abc123",
		StatusCode: http.StatusBadRequest,
		ErrorClass: "repairable",
		ErrorCode:  "upgrade_repairable_legacy_mutation_payload",
		Body:       "legacy mutation payload missing required field: directory is required",
	}
	markCloudSyncFailure(s, targetKey, syncErr)

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.LastError == nil {
		t.Fatal("expected stored last_error")
	}
	for _, want := range []string{
		"legacy mutation payload missing required field",
		"Known repairable cloud sync failure detected.",
		"engram cloud upgrade doctor --project proj-a",
		"engram cloud upgrade repair --project proj-a --dry-run",
		"engram cloud upgrade repair --project proj-a --apply",
		"engram sync --cloud --project proj-a",
	} {
		if !strings.Contains(*state.LastError, want) {
			t.Fatalf("expected last_error to contain %q, got %q", want, *state.LastError)
		}
	}
	if strings.Contains(*state.LastError, "--auto-repair") {
		t.Fatalf("guidance must not mention auto-repair, got %q", *state.LastError)
	}
	upgradeState, err := s.GetCloudUpgradeState("proj-a")
	if err != nil {
		t.Fatalf("get cloud upgrade state: %v", err)
	}
	if upgradeState != nil {
		t.Fatalf("sync failure guidance must not auto-create repair state, got %+v", upgradeState)
	}
}

func TestCmdSyncCloudFailurePrintsRepairGuidance(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	oldSyncExport := syncExport
	t.Cleanup(func() { syncExport = oldSyncExport })

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	repairableErr := &remote.HTTPStatusError{
		Operation:  "push chunk abc123",
		StatusCode: http.StatusBadRequest,
		ErrorClass: "repairable",
		ErrorCode:  "upgrade_repairable_payload_invalid",
		Body:       "invalid upsert payload: sessions[0].directory is required",
	}
	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return nil, repairableErr
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if code, ok := recovered.(exitCode); !ok || int(code) != 1 {
		t.Fatalf("expected fatal exit code 1, got %v", recovered)
	}
	for _, want := range []string{
		"invalid upsert payload: sessions[0].directory is required",
		"Known repairable cloud sync failure detected.",
		"engram cloud upgrade doctor --project proj-a",
		"engram cloud upgrade repair --project proj-a --dry-run",
		"engram cloud upgrade repair --project proj-a --apply",
		"engram sync --cloud --project proj-a",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("expected stderr to contain %q, got %q", want, stderr)
		}
	}
	if strings.Contains(stderr, "--auto-repair") {
		t.Fatalf("guidance must not mention auto-repair, got %q", stderr)
	}
	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New after failure: %v", err)
	}
	defer s.Close()
	upgradeState, err := s.GetCloudUpgradeState("proj-a")
	if err != nil {
		t.Fatalf("get cloud upgrade state: %v", err)
	}
	if upgradeState != nil {
		t.Fatalf("sync --cloud failure guidance must not auto-create repair state, got %+v", upgradeState)
	}
}

func TestCmdSyncCloudSuccessMarksTargetHealthy(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncStatus := syncStatus
	originalSyncImport := syncImport
	originalSyncImportWithProgress := syncImportWithProgress
	originalSyncExport := syncExport
	t.Cleanup(func() {
		syncStatus = originalSyncStatus
		syncImport = originalSyncImport
		syncImportWithProgress = originalSyncImportWithProgress
		syncExport = originalSyncExport
	})

	tests := []struct {
		name          string
		args          []string
		stub          func()
		expectHealthy bool
	}{
		{
			name: "status",
			args: []string{"engram", "sync", "--cloud", "--status", "--project", "proj-a"},
			stub: func() {
				syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
					return 2, 2, 0, nil
				}
			},
			expectHealthy: false,
		},
		{
			name: "import",
			args: []string{"engram", "sync", "--cloud", "--import", "--project", "proj-a"},
			stub: func() {
				syncImportWithProgress = func(_ *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
					report(engramsync.ImportProgress{Percentage: 100})
					report(engramsync.ImportProgress{Percentage: 100})
					return &engramsync.ImportResult{}, nil
				}
			},
			expectHealthy: true,
		},
		{
			name: "export",
			args: []string{"engram", "sync", "--cloud", "--project", "proj-a"},
			stub: func() {
				syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
					return &engramsync.SyncResult{ChunkID: "chunk-test", SessionsExported: 1}, nil
				}
			},
			expectHealthy: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			withCwd(t, workDir)
			cfg := testConfig(t)

			t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
			t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

			s, err := store.New(cfg)
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			if err := s.EnrollProject("proj-a"); err != nil {
				_ = s.Close()
				t.Fatalf("enroll project: %v", err)
			}
			if err := s.MarkSyncFailure(cloudTargetKeyForProject("proj-a"), "previous failure", time.Now().UTC().Add(30*time.Second)); err != nil {
				_ = s.Close()
				t.Fatalf("seed degraded sync state: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}

			tc.stub()
			withArgs(t, tc.args...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
			if recovered != nil || stderr != "" {
				t.Fatalf("expected successful cloud sync cycle, panic=%v stderr=%q", recovered, stderr)
			}

			s, err = store.New(cfg)
			if err != nil {
				t.Fatalf("store.New after sync: %v", err)
			}
			defer s.Close()

			state, err := s.GetSyncState(cloudTargetKeyForProject("proj-a"))
			if err != nil {
				t.Fatalf("get sync state: %v", err)
			}
			if tc.expectHealthy {
				if state.Lifecycle != store.SyncLifecycleHealthy {
					t.Fatalf("expected lifecycle healthy, got %q", state.Lifecycle)
				}
				if state.ReasonCode != nil || state.LastError != nil {
					t.Fatalf("expected cleared degraded fields, got reason=%v last_error=%v", state.ReasonCode, state.LastError)
				}

				status := storeSyncStatusProvider{store: s, defaultProject: "proj-a"}.Status("")
				if status.LastSyncAt == nil {
					t.Fatal("expected /sync/status last_sync_at after successful cloud cycle")
				}
			} else {
				if state.Lifecycle != store.SyncLifecycleDegraded {
					t.Fatalf("status-only sync must be read-only; expected degraded lifecycle, got %q", state.Lifecycle)
				}
			}
		})
	}
}

func TestCmdSyncCloudImportKeepsPendingWhenLocalMutationsRemain(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncImport := syncImport
	originalSyncImportWithProgress := syncImportWithProgress
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncImport = originalSyncImport
		syncImportWithProgress = originalSyncImportWithProgress
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.CreateSession("sess-pending", "proj-a", "/tmp/proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(store.AddObservationParams{
		SessionID: "sess-pending",
		Type:      "note",
		Title:     "pending local mutation",
		Content:   "still unacked",
		Project:   "proj-a",
		Scope:     "project",
	}); err != nil {
		_ = s.Close()
		t.Fatalf("add observation: %v", err)
	}
	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(targetKey, "previous transport failure", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("seed degraded state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncImportWithProgress = func(_ *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
		report(engramsync.ImportProgress{Percentage: 100})
		report(engramsync.ImportProgress{Percentage: 100})
		return &engramsync.ImportResult{}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 1, 1, 0, nil
	}

	withArgs(t, "engram", "sync", "--cloud", "--import", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected successful cloud import, panic=%v stderr=%q", recovered, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != store.SyncLifecyclePending {
		t.Fatalf("expected lifecycle pending when local mutations remain, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.LastError != nil {
		t.Fatalf("expected successful import to clear degraded metadata, got reason=%v last_error=%v", state.ReasonCode, state.LastError)
	}
}

func TestCmdSyncCloudExportKeepsPendingWhenLocalMutationsRemain(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncExport := syncExport
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncExport = originalSyncExport
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.CreateSession("sess-pending-export", "proj-a", "/tmp/proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(store.AddObservationParams{
		SessionID: "sess-pending-export",
		Type:      "note",
		Title:     "pending local mutation",
		Content:   "still unacked",
		Project:   "proj-a",
		Scope:     "project",
	}); err != nil {
		_ = s.Close()
		t.Fatalf("add observation: %v", err)
	}
	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(targetKey, "previous transport failure", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("seed degraded state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{ChunkID: "chunk-stub", SessionsExported: 1, ObservationsExported: 1}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 1, 1, 0, nil
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected successful cloud export, panic=%v stderr=%q", recovered, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != store.SyncLifecyclePending {
		t.Fatalf("expected lifecycle pending when local mutations remain, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.LastError != nil {
		t.Fatalf("expected successful export to clear degraded metadata, got reason=%v last_error=%v", state.ReasonCode, state.LastError)
	}
}

func TestCmdSyncCloudExportKeepsPendingWhenRemoteImportsRemain(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncExport := syncExport
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncExport = originalSyncExport
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(targetKey, "previous transport failure", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("seed degraded state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{ChunkID: "chunk-stub", SessionsExported: 1}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 1, 2, 1, nil
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected successful cloud export, panic=%v stderr=%q", recovered, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != store.SyncLifecyclePending {
		t.Fatalf("expected lifecycle pending when remote imports remain, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.LastError != nil {
		t.Fatalf("expected successful export to clear degraded metadata, got reason=%v last_error=%v", state.ReasonCode, state.LastError)
	}
}

func TestCmdSyncCloudExportPreservesDegradedWhenPostSuccessStatusRefreshFails(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncExport := syncExport
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncExport = originalSyncExport
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(targetKey, "previous transport failure", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("seed degraded state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{ChunkID: "chunk-stub", SessionsExported: 1}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 0, 0, 0, errors.New("remote status unavailable")
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected successful cloud export despite status refresh error, panic=%v stderr=%q", recovered, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != store.SyncLifecycleDegraded {
		t.Fatalf("expected lifecycle to remain degraded when refresh is unavailable, got %q", state.Lifecycle)
	}
	if state.ReasonCode == nil || *state.ReasonCode != constants.ReasonTransportFailed {
		t.Fatalf("expected degraded reason %q to be preserved, got %v", constants.ReasonTransportFailed, state.ReasonCode)
	}
	if state.LastError == nil || !strings.Contains(*state.LastError, "previous transport failure") {
		t.Fatalf("expected degraded last_error to be preserved, got %v", state.LastError)
	}
}

func TestCmdSyncCloudExportPreservesPendingWhenPostSuccessStatusRefreshFails(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncExport := syncExport
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncExport = originalSyncExport
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	targetKey := cloudTargetKeyForProject("proj-a")
	if err := s.MarkSyncPending(targetKey); err != nil {
		_ = s.Close()
		t.Fatalf("seed pending state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{ChunkID: "chunk-stub", SessionsExported: 1}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 0, 0, 0, errors.New("remote status unavailable")
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected successful cloud export despite status refresh error, panic=%v stderr=%q", recovered, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != store.SyncLifecyclePending {
		t.Fatalf("expected lifecycle to remain pending when refresh is unavailable, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.LastError != nil {
		t.Fatalf("expected pending state metadata to remain clear, got reason=%v last_error=%v", state.ReasonCode, state.LastError)
	}
}

func TestCmdSyncCloudLifecycleStateIsProjectScoped(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncExport := syncExport
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncExport = originalSyncExport
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll proj-a: %v", err)
	}
	if err := s.EnrollProject("proj-b"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll proj-b: %v", err)
	}
	if err := s.MarkSyncFailure(cloudTargetKeyForProject("proj-a"), "previous failure a", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("seed proj-a degraded state: %v", err)
	}
	if err := s.MarkSyncFailure(cloudTargetKeyForProject("proj-b"), "previous failure b", time.Now().UTC().Add(30*time.Second)); err != nil {
		_ = s.Close()
		t.Fatalf("seed proj-b degraded state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{ChunkID: "chunk-proj-b", SessionsExported: 1}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 1, 1, 0, nil
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-b")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected successful cloud sync cycle, panic=%v stderr=%q", recovered, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()

	stateA, err := s.GetSyncState(cloudTargetKeyForProject("proj-a"))
	if err != nil {
		t.Fatalf("get proj-a state: %v", err)
	}
	if stateA.Lifecycle != store.SyncLifecycleDegraded {
		t.Fatalf("expected proj-a to remain degraded, got %q", stateA.Lifecycle)
	}

	stateB, err := s.GetSyncState(cloudTargetKeyForProject("proj-b"))
	if err != nil {
		t.Fatalf("get proj-b state: %v", err)
	}
	if stateB.Lifecycle != store.SyncLifecycleHealthy {
		t.Fatalf("expected proj-b healthy after successful sync, got %q", stateB.Lifecycle)
	}
}

func TestCmdSyncCloudRequiresExplicitProjectAndRejectsAll(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	withArgs(t, "engram", "sync", "--cloud", "--all")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "--all is not supported") {
		t.Fatalf("expected --all cloud rejection, got %q", stderr)
	}

	withArgs(t, "engram", "sync", "--cloud")
	_, stderr, recovered = captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "explicit non-empty --project") {
		t.Fatalf("expected explicit project requirement, got %q", stderr)
	}
}

func TestCmdSyncRejectsCombinedProjectSelectorsBeforeStoreConstruction(t *testing.T) {
	for _, args := range [][]string{
		{"engram", "sync", "--all", "--project", "alpha"},
		{"engram", "sync", "--project", "alpha", "--all"},
	} {
		t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
			stubExitWithPanic(t)
			calledStoreNew := false
			originalStoreNew := storeNew
			storeNew = func(store.Config) (*store.Store, error) {
				calledStoreNew = true
				return nil, errors.New("store must not be constructed")
			}
			t.Cleanup(func() { storeNew = originalStoreNew })

			withArgs(t, args...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(testConfig(t)) })
			if _, ok := recovered.(exitCode); !ok {
				t.Fatalf("expected combined selectors to exit, got %v", recovered)
			}
			if !strings.Contains(stderr, "--all and --project cannot be used together") {
				t.Fatalf("combined selector error = %q", stderr)
			}
			if calledStoreNew {
				t.Fatal("combined selectors constructed a store")
			}
		})
	}

	for _, args := range [][]string{
		{"engram", "sync", "--all", "--status"},
		{"engram", "sync", "--project", "alpha", "--status"},
	} {
		t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
			stubExitWithPanic(t)
			withCwd(t, t.TempDir())
			withArgs(t, args...)
			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(testConfig(t)) })
			if recovered != nil || stderr != "" || !strings.Contains(stdout, "Sync status:") {
				t.Fatalf("valid selector failed: stdout=%q stderr=%q panic=%v", stdout, stderr, recovered)
			}
		})
	}
}

func TestCmdImportStoreImportFailure(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)

	badImport := filepath.Join(t.TempDir(), "bad-import.json")
	badJSON := `{
		"version":"0.1.0",
		"exported_at":"2026-01-01T00:00:00Z",
		"sessions":[],
		"observations":[{"id":1,"session_id":"missing-session","type":"note","title":"x","content":"y","scope":"project","revision_count":1,"duplicate_count":1,"created_at":"2026-01-01 00:00:00","updated_at":"2026-01-01 00:00:00"}],
		"prompts":[]
	}`
	if err := os.WriteFile(badImport, []byte(badJSON), 0644); err != nil {
		t.Fatalf("write bad import: %v", err)
	}

	withArgs(t, "engram", "import", badImport)
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdImport(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "import observation") {
		t.Fatalf("unexpected stderr: %q", stderr)
	}
}

func TestCmdSearchAndSaveDanglingFlags(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)

	withArgs(t, "engram", "save", "dangling-title", "dangling-content", "--type")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("save with dangling flag panic = %v, want exitCode", recovered)
	}
	if !strings.Contains(stderr, "--type requires a value") {
		t.Fatalf("save with dangling flag stderr = %q, want --type requires a value", stderr)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("save with dangling flag opened store or left state: %v", err)
	}

	withArgs(t, "engram", "save", "dangling-title", "dangling-content")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("valid save failed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Memory saved:") {
		t.Fatalf("unexpected valid save output: %q", stdout)
	}

	withArgs(t, "engram", "search", "dangling-content", "--limit", "not-a-number", "--project")
	stdout, stderr, recovered = captureOutputAndRecover(t, func() { cmdSearch(cfg) })
	if recovered != exitCode(1) || stderr != "error: --limit must be a non-negative integer\n" || stdout != "" {
		t.Fatalf("search with malformed --limit = panic %v stderr %q stdout %q, want exitCode(1) and exact flag error", recovered, stderr, stdout)
	}

	withArgs(t, "engram", "search", "dangling-content", "--limit", "10", "--project")
	stdout, stderr, recovered = captureOutputAndRecover(t, func() { cmdSearch(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("search with dangling flags failed, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Found") {
		t.Fatalf("unexpected search output: %q", stdout)
	}
}

func TestCmdSearchForwardsMatchModeWithoutChangingQuery(t *testing.T) {
	cfg := testConfig(t)

	var gotQuery string
	var gotOpts store.SearchOptions
	oldStoreSearch := storeSearch
	storeSearch = func(_ *store.Store, query string, opts store.SearchOptions) ([]store.SearchResult, error) {
		gotQuery = query
		gotOpts = opts
		return nil, nil
	}
	t.Cleanup(func() { storeSearch = oldStoreSearch })

	withArgs(t, "engram", "search", "auth", "compliance", "session", "--all", "--match", "any")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("search failed, panic=%v stderr=%q", recovered, stderr)
	}
	if gotOpts.MatchMode != "any" {
		t.Fatalf("match mode=%q want any", gotOpts.MatchMode)
	}
	if gotQuery != "auth compliance session" {
		t.Fatalf("query=%q want %q", gotQuery, "auth compliance session")
	}
}

func TestCmdSetupHyphenArgFallsBackToInteractive(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	cfg := testConfig(t)

	setupSupportedAgents = func() []setup.Agent {
		return []setup.Agent{{Name: "codex", Description: "Codex", InstallDir: "/tmp/codex"}}
	}
	setupInstallAgent = func(agent string) (*setup.Result, error) {
		return &setup.Result{Agent: agent, Destination: "/tmp/codex", Files: 1}, nil
	}
	scanInputLine = func(a ...any) (int, error) {
		p := a[0].(*string)
		*p = "1"
		return 1, nil
	}

	withArgs(t, "engram", "setup", "--not-an-agent")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSetup(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("setup interactive fallback failed: panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Which agent do you want to set up?") || !strings.Contains(stdout, "Installing codex plugin") {
		t.Fatalf("unexpected setup output: %q", stdout)
	}
}

func TestCmdTimelineNoBeforeAfterSections(t *testing.T) {
	cfg := testConfig(t)
	focusID := mustSeedObservation(t, cfg, "solo-session", "solo", "note", "focus", "only content", "project")
	t.Setenv("ENGRAM_PROJECT", "solo")

	withArgs(t, "engram", "timeline", fmt.Sprintf("%d", focusID), "--before", "0", "--after", "0")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdTimeline(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("timeline failed: panic=%v stderr=%q", recovered, stderr)
	}
	if strings.Contains(stdout, "─── Before ───") || strings.Contains(stdout, "─── After ───") {
		t.Fatalf("unexpected before/after sections in output: %q", stdout)
	}
}

func TestCmdStatsNoProjectsYet(t *testing.T) {
	cfg := testConfig(t)
	withArgs(t, "engram", "stats")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdStats(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("stats failed: panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Projects:     none yet") {
		t.Fatalf("expected empty projects output, got: %q", stdout)
	}
}

func TestCmdSyncImportEmptyAndMixedChunks(t *testing.T) {
	stubExitWithPanic(t)

	t.Run("import with empty manifest", func(t *testing.T) {
		workDir := t.TempDir()
		withCwd(t, workDir)
		cfg := testConfig(t)

		if err := os.MkdirAll(filepath.Join(workDir, ".engram"), 0755); err != nil {
			t.Fatalf("mkdir .engram: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".engram", "manifest.json"), []byte(`{"version":1,"chunks":[]}`), 0644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}

		withArgs(t, "engram", "sync", "--import")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("empty import failed: panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "No new chunks to import") || strings.Contains(stdout, "already imported") {
			t.Fatalf("unexpected empty import output: %q", stdout)
		}
	})

	t.Run("import new plus skipped chunk", func(t *testing.T) {
		workDir := t.TempDir()
		withCwd(t, workDir)

		exportCfg := testConfig(t)
		importCfg := testConfig(t)

		mustSeedObservation(t, exportCfg, "mix-1", "mix", "note", "one", "content-one", "project")
		withArgs(t, "engram", "sync", "--all")
		_, _, _ = captureOutputAndRecover(t, func() { cmdSync(exportCfg) })

		withArgs(t, "engram", "sync", "--import")
		_, _, _ = captureOutputAndRecover(t, func() { cmdSync(importCfg) })

		time.Sleep(1100 * time.Millisecond)
		mustSeedObservation(t, exportCfg, "mix-2", "mix", "note", "two", "content-two", "project")
		withArgs(t, "engram", "sync", "--all")
		_, _, _ = captureOutputAndRecover(t, func() { cmdSync(exportCfg) })

		withArgs(t, "engram", "sync", "--import")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(importCfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("mixed import failed: panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Imported 1 new chunk(s)") || !strings.Contains(stdout, "Skipped:") {
			t.Fatalf("unexpected mixed import output: %q", stdout)
		}
	})
}

func TestCmdSyncImportPrintsRelationCounts(t *testing.T) {
	stubExitWithPanic(t)
	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	originalSyncImport := syncImport
	t.Cleanup(func() { syncImport = originalSyncImport })
	syncImport = func(*engramsync.Syncer) (*engramsync.ImportResult, error) {
		return &engramsync.ImportResult{RelationsReplayed: 2, RelationsDeferred: 3, RelationsDead: 4}, nil
	}

	withArgs(t, "engram", "sync", "--import")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("sync import failed: panic=%v stderr=%q", recovered, stderr)
	}
	for _, want := range []string{"No new chunks to import", "Relations replayed: 2", "Relations deferred: 3", "Relations dead:     4"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected output to contain %q, got %q", want, stdout)
		}
	}
}

func TestCommandErrorSeamsAndUncoveredBranches(t *testing.T) {
	stubRuntimeHooks(t)
	stubExitWithPanic(t)
	cfg := testConfig(t)

	assertFatal := func(t *testing.T, stderr string, recovered any, want string) {
		t.Helper()
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("expected fatal exit, got %v", recovered)
		}
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr missing %q: %q", want, stderr)
		}
	}

	t.Run("search seam error", func(t *testing.T) {
		withArgs(t, "engram", "search", "needle")
		storeSearch = func(*store.Store, string, store.SearchOptions) ([]store.SearchResult, error) {
			return nil, errors.New("forced search error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
		assertFatal(t, stderr, recovered, "forced search error")
	})

	t.Run("save seam error", func(t *testing.T) {
		withArgs(t, "engram", "save", "title", "content")
		storeAddObservation = func(*store.Store, store.AddObservationParams) (int64, error) {
			return 0, errors.New("forced save error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
		assertFatal(t, stderr, recovered, "forced save error")
	})

	t.Run("timeline seam error", func(t *testing.T) {
		withArgs(t, "engram", "timeline", "1", "--all")
		storeTimeline = func(*store.Store, int64, int, int) (*store.TimelineResult, error) {
			return nil, errors.New("forced timeline error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdTimeline(cfg) })
		assertFatal(t, stderr, recovered, "forced timeline error")
	})

	t.Run("timeline prints session summary", func(t *testing.T) {
		summary := "this session has a non-empty summary"
		withArgs(t, "engram", "timeline", "1", "--all")
		storeTimeline = func(*store.Store, int64, int, int) (*store.TimelineResult, error) {
			return &store.TimelineResult{
				Focus:        store.Observation{ID: 1, Type: "note", Title: "focus", Content: "content", CreatedAt: "2026-01-01"},
				SessionInfo:  &store.Session{Project: "proj", StartedAt: "2026-01-01", Summary: &summary},
				TotalInRange: 1,
			}, nil
		}
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdTimeline(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("expected successful timeline render, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, "Session: proj") || !strings.Contains(stdout, "non-empty summary") {
			t.Fatalf("expected summary in timeline output, got: %q", stdout)
		}
	})

	t.Run("context seam error", func(t *testing.T) {
		withArgs(t, "engram", "context")
		storeFormatContext = func(*store.Store, string, string) (string, error) {
			return "", errors.New("forced context error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdContext(cfg) })
		assertFatal(t, stderr, recovered, "forced context error")
	})

	t.Run("stats seam error", func(t *testing.T) {
		withArgs(t, "engram", "stats", "--all")
		storeStats = func(*store.Store) (*store.Stats, error) {
			return nil, errors.New("forced stats error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdStats(cfg) })
		assertFatal(t, stderr, recovered, "forced stats error")
	})

	t.Run("export seam error", func(t *testing.T) {
		withArgs(t, "engram", "export", "--all")
		storeExport = func(*store.Store) (*store.ExportData, error) {
			return nil, errors.New("forced export error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() {
			if _, err := cmdExport(cfg); err != nil {
				fatal(err)
			}
		})
		assertFatal(t, stderr, recovered, "forced export error")
	})

	t.Run("export marshal seam error", func(t *testing.T) {
		withArgs(t, "engram", "export")
		storeExport = func(s *store.Store) (*store.ExportData, error) { return s.Export() }
		jsonMarshalIndent = func(any, string, string) ([]byte, error) {
			return nil, errors.New("forced marshal error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() {
			if _, err := cmdExport(cfg); err != nil {
				fatal(err)
			}
		})
		assertFatal(t, stderr, recovered, "forced marshal error")
	})

	t.Run("sync seam status error", func(t *testing.T) {
		withCwd(t, t.TempDir())
		withArgs(t, "engram", "sync", "--status")
		syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
			return 0, 0, 0, errors.New("forced status error")
		}
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		assertFatal(t, stderr, recovered, "forced status error")
	})

	t.Run("sync uses explicit project flag", func(t *testing.T) {
		withCwd(t, t.TempDir())
		withArgs(t, "engram", "sync", "--project", "explicit-proj")
		stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("sync with --project should succeed, panic=%v stderr=%q", recovered, stderr)
		}
		if !strings.Contains(stdout, `Exporting memories for project "explicit-proj"`) {
			t.Fatalf("expected explicit project output, got: %q", stdout)
		}
	})

	t.Run("setup interactive install error", func(t *testing.T) {
		setupSupportedAgents = func() []setup.Agent {
			return []setup.Agent{{Name: "codex", Description: "Codex", InstallDir: "/tmp/codex"}}
		}
		scanInputLine = func(a ...any) (int, error) {
			p := a[0].(*string)
			*p = "1"
			return 1, nil
		}
		setupInstallAgent = func(string) (*setup.Result, error) {
			return nil, errors.New("forced setup error")
		}

		withArgs(t, "engram", "setup")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSetup(cfg) })
		assertFatal(t, stderr, recovered, "forced setup error")
	})
}

func TestCmdMCP(t *testing.T) {
	cfg := testConfig(t)
	stubRuntimeHooks(t)
	stubExitWithPanic(t)

	assertFatal := func(t *testing.T, stderr string, recovered any, want string) {
		t.Helper()
		code, ok := recovered.(exitCode)
		if !ok || int(code) != 1 {
			t.Fatalf("expected exit code 1 panic, got %v", recovered)
		}
		if !strings.Contains(stderr, want) {
			t.Fatalf("expected stderr to contain %q, got %q", want, stderr)
		}
	}

	t.Run("no tools filter uses newMCPServerWithConfig with nil allowlist", func(t *testing.T) {
		called := false
		newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
			called = true
			if allowlist != nil {
				t.Errorf("expected nil allowlist for no tools filter, got %v", allowlist)
			}
			return mcpserver.NewMCPServer("test", "0")
		}
		withArgs(t, "engram", "mcp")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("expected clean run, got panic=%v stderr=%q", recovered, stderr)
		}
		if !called {
			t.Fatal("expected newMCPServerWithConfig to be called")
		}
	})

	t.Run("--tools flag uses newMCPServerWithConfig with non-nil allowlist", func(t *testing.T) {
		var gotAllowlist map[string]bool
		newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
			gotAllowlist = allowlist
			return mcpserver.NewMCPServer("test", "0")
		}
		withArgs(t, "engram", "mcp", "--tools=agent")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("expected clean run, got panic=%v stderr=%q", recovered, stderr)
		}
		if gotAllowlist == nil {
			t.Fatal("expected newMCPServerWithConfig to be called with non-nil allowlist")
		}
	})

	t.Run("--tools as separate arg uses newMCPServerWithConfig with non-nil allowlist", func(t *testing.T) {
		var gotAllowlist map[string]bool
		newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
			gotAllowlist = allowlist
			return mcpserver.NewMCPServer("test", "0")
		}
		withArgs(t, "engram", "mcp", "--tools", "agent")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("expected clean run, got panic=%v stderr=%q", recovered, stderr)
		}
		if gotAllowlist == nil {
			t.Fatal("expected newMCPServerWithConfig to be called with non-nil allowlist")
		}
	})

	t.Run("cloud autosync env with token and server starts and stops manager", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
		t.Setenv("ENGRAM_CLOUD_TOKEN", "tok")
		t.Setenv("ENGRAM_CLOUD_SERVER", "https://localhost:9999")

		runStarted := make(chan struct{}, 1)
		stopCalled := make(chan struct{}, 1)
		oldNewAutosyncManager := newAutosyncManager
		newAutosyncManager = func(_ *store.Store, _ autosync.CloudTransport, _ autosync.Config) startableAutosyncManager {
			return &fakeStartableManager{
				runFn:  func(context.Context) { runStarted <- struct{}{} },
				stopFn: func() { stopCalled <- struct{}{} },
			}
		}
		t.Cleanup(func() { newAutosyncManager = oldNewAutosyncManager })

		serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error {
			select {
			case <-runStarted:
				return nil
			case <-time.After(time.Second):
				t.Fatal("expected MCP autosync manager to start before serving returned")
				return nil
			}
		}

		withArgs(t, "engram", "mcp")
		_, _, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
		if recovered != nil {
			t.Fatalf("expected clean run, got panic=%v", recovered)
		}
		select {
		case <-stopCalled:
			// expected
		default:
			t.Fatal("expected MCP autosync manager to stop after stdio server exits")
		}
	})

	t.Run("storeNew failure calls fatal", func(t *testing.T) {
		storeNew = func(cfg store.Config) (*store.Store, error) {
			return nil, errors.New("db open failed")
		}
		withArgs(t, "engram", "mcp")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
		assertFatal(t, stderr, recovered, "db open failed")
	})

	t.Run("serveMCP failure calls fatal", func(t *testing.T) {
		storeNew = store.New
		serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error {
			return errors.New("stdio failed")
		}
		withArgs(t, "engram", "mcp")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
		assertFatal(t, stderr, recovered, "stdio failed")
	})
}

func TestCmdMCPAutosyncPushesWriteDuringServe(t *testing.T) {
	cfg := testConfig(t)
	stubExitWithPanic(t)

	var mu sync.Mutex
	var pushed []autosync.MutationEntry
	observationPushed := make(chan struct{})
	var closeObservationPushed sync.Once

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/sync/mutations/push":
			var req struct {
				Entries []autosync.MutationEntry `json:"entries"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			mu.Lock()
			pushed = append(pushed, req.Entries...)
			for _, entry := range req.Entries {
				if entry.Project == "engram" && entry.Entity == store.SyncEntityObservation && strings.Contains(string(entry.Payload), "mcp autosync proof") {
					closeObservationPushed.Do(func() { close(observationPushed) })
				}
			}
			mu.Unlock()

			seqs := make([]int64, len(req.Entries))
			for i := range seqs {
				seqs[i] = int64(i + 1)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted_seqs": seqs})

		case "/sync/mutations/pull":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mutations":  []any{},
				"has_more":   false,
				"latest_seq": 0,
			})

		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	trustTLSServer(t, srv)

	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
	t.Setenv("ENGRAM_CLOUD_SERVER", srv.URL)

	oldStoreNew := storeNew
	oldNewMCPServerWithConfig := newMCPServerWithConfig
	oldServeMCP := serveMCP
	oldNewAutosyncManager := newAutosyncManager
	storeNew = store.New
	t.Cleanup(func() {
		storeNew = oldStoreNew
		newMCPServerWithConfig = oldNewMCPServerWithConfig
		serveMCP = oldServeMCP
		newAutosyncManager = oldNewAutosyncManager
	})

	var mcpStore *store.Store
	newMCPServerWithConfig = func(s *store.Store, _ mcp.MCPConfig, _ map[string]bool) *mcpserver.MCPServer {
		mcpStore = s
		return mcpserver.NewMCPServer("test", "0")
	}
	newAutosyncManager = func(s *store.Store, transport autosync.CloudTransport, cfg autosync.Config) startableAutosyncManager {
		cfg.DebounceDuration = 5 * time.Millisecond
		cfg.PollInterval = 10 * time.Millisecond
		cfg.BaseBackoff = 20 * time.Millisecond
		cfg.MaxBackoff = 50 * time.Millisecond
		return autosync.New(s, transport, cfg)
	}
	serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error {
		if mcpStore == nil {
			return errors.New("MCP store was not wired into server construction")
		}
		if err := mcpStore.EnrollProject("engram"); err != nil {
			return fmt.Errorf("enroll project: %w", err)
		}
		if err := mcpStore.CreateSession("mcp-autosync-session", "engram", t.TempDir()); err != nil {
			return fmt.Errorf("create session: %w", err)
		}
		if _, err := mcpStore.AddObservation(store.AddObservationParams{
			SessionID: "mcp-autosync-session",
			Type:      "bugfix",
			Title:     "mcp autosync proof",
			Content:   "mcp autosync proof mutation created during stdio serving",
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			return fmt.Errorf("add observation: %w", err)
		}

		select {
		case <-observationPushed:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("timed out waiting for autosync to push MCP write")
		}
	}

	withArgs(t, "engram", "mcp")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected MCP autosync proof to complete cleanly, panic=%v stderr=%q", recovered, stderr)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(pushed) == 0 {
		t.Fatal("expected remote mutation endpoint to receive at least one pushed mutation")
	}
}

func TestCmdMCPAutosyncPollTickerPullsDuringServe(t *testing.T) {
	cfg := testConfig(t)
	stubExitWithPanic(t)

	pullCalled := make(chan struct{})
	var closePullCalled sync.Once

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/sync/mutations/pull":
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			closePullCalled.Do(func() { close(pullCalled) })
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mutations":  []any{},
				"has_more":   false,
				"latest_seq": 0,
			})

		case "/sync/mutations/push":
			http.Error(w, "unexpected push without MCP write", http.StatusInternalServerError)

		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	trustTLSServer(t, srv)

	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "1")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "test-token")
	t.Setenv("ENGRAM_CLOUD_SERVER", srv.URL)

	oldStoreNew := storeNew
	oldNewMCPServerWithConfig := newMCPServerWithConfig
	oldServeMCP := serveMCP
	oldNewAutosyncManager := newAutosyncManager
	storeNew = store.New
	t.Cleanup(func() {
		storeNew = oldStoreNew
		newMCPServerWithConfig = oldNewMCPServerWithConfig
		serveMCP = oldServeMCP
		newAutosyncManager = oldNewAutosyncManager
	})

	newMCPServerWithConfig = func(s *store.Store, _ mcp.MCPConfig, _ map[string]bool) *mcpserver.MCPServer {
		return mcpserver.NewMCPServer("test", "0")
	}
	newAutosyncManager = func(s *store.Store, transport autosync.CloudTransport, cfg autosync.Config) startableAutosyncManager {
		cfg.DebounceDuration = time.Hour
		cfg.PollInterval = 10 * time.Millisecond
		cfg.BaseBackoff = 20 * time.Millisecond
		cfg.MaxBackoff = 50 * time.Millisecond
		return autosync.New(s, transport, cfg)
	}
	serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error {
		select {
		case <-pullCalled:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("timed out waiting for autosync poll ticker pull during MCP serve")
		}
	}

	withArgs(t, "engram", "mcp")
	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdMCP(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("expected MCP autosync poll ticker proof to complete cleanly, panic=%v stderr=%q", recovered, stderr)
	}
}

// TestCmdSaveRejectsEmptyTitle pins that `engram save` exits non-zero with the
// store's title-admission message instead of persisting a titleless
// observation (#459). The guard runs before the store is opened, so a rejected
// save must not even create the database or the `manual-save` session.
func TestCmdSaveRejectsEmptyTitle(t *testing.T) {
	cfg := testConfig(t)
	stubExitWithPanic(t)

	for _, title := range []string{"", "   ", " \t\n "} {
		withArgs(t, "engram", "save", title, "content body")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
		if _, ok := recovered.(exitCode); !ok {
			t.Fatalf("title %q: expected exit panic, got %v", title, recovered)
		}
		if !strings.Contains(stderr, store.ErrObservationTitleRequired.Error()) {
			t.Fatalf("title %q: stderr missing title guard message: %q", title, stderr)
		}
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); !os.IsNotExist(err) {
			t.Fatalf("title %q: rejected save opened the store (stat error %v)", title, err)
		}
	}

	// A valid title still saves, so the guard is not rejecting everything.
	withArgs(t, "engram", "save", "Real title", "content body")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if recovered != nil {
		t.Fatalf("valid save exited: %v (stderr %q)", recovered, stderr)
	}
	if !strings.Contains(stdout, "Memory saved") {
		t.Fatalf("expected a saved memory, got stdout %q stderr %q", stdout, stderr)
	}
}

func TestCmdSyncCloudImportRendersBoundedProgressBeforeSummary(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncImportWithProgress := syncImportWithProgress
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncImportWithProgress = originalSyncImportWithProgress
		syncStatus = originalSyncStatus
	})

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncImportWithProgress = func(_ *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
		report(engramsync.ImportProgress{LocalChunks: 0, RemoteChunks: 12, PendingChunks: 12, Percentage: 0})
		for completed := 1; completed <= 12; completed++ {
			report(engramsync.ImportProgress{LocalChunks: completed, RemoteChunks: 12, PendingChunks: 12 - completed, Percentage: completed * 100 / 12})
		}
		return &engramsync.ImportResult{ChunksImported: 12}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) { return 12, 12, 0, nil }

	withArgs(t, "engram", "sync", "--cloud", "--import", "--project", "proj-a")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud import should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if got := strings.Count(stdout, "Cloud import progress:"); got != 7 {
		t.Fatalf("progress line count = %d, want initial + 5 bounded updates + final; output=%q", got, stdout)
	}
	if !strings.Contains(stdout, "Cloud import progress: local=0 remote=12 pending=12 progress=0%") ||
		!strings.Contains(stdout, "Cloud import progress: local=12 remote=12 pending=0 progress=100%") {
		t.Fatalf("progress output missing initial or final snapshot: %q", stdout)
	}
	if strings.LastIndex(stdout, "Cloud import progress:") > strings.Index(stdout, "Imported 12 new remote chunk(s)") {
		t.Fatalf("final progress must precede the existing import summary: %q", stdout)
	}
}

func TestCmdSyncCloudNoOpImportRendersInitialAndFinalProgress(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncImportWithProgress := syncImportWithProgress
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncImportWithProgress = originalSyncImportWithProgress
		syncStatus = originalSyncStatus
	})

	cfg := testConfig(t)
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncImportWithProgress = func(_ *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
		report(engramsync.ImportProgress{LocalChunks: 3, RemoteChunks: 3, PendingChunks: 0, Percentage: 100})
		report(engramsync.ImportProgress{LocalChunks: 3, RemoteChunks: 3, PendingChunks: 0, Percentage: 100})
		return &engramsync.ImportResult{}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) { return 3, 3, 0, nil }

	withArgs(t, "engram", "sync", "--cloud", "--import", "--project", "proj-a")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud no-op import should succeed, panic=%v stderr=%q", recovered, stderr)
	}
	if got := strings.Count(stdout, "Cloud import progress: local=3 remote=3 pending=0 progress=100%"); got != 2 {
		t.Fatalf("no-op progress snapshots = %d, want initial and final; output=%q", got, stdout)
	}
	if strings.LastIndex(stdout, "Cloud import progress:") > strings.Index(stdout, "No new chunks to import.") {
		t.Fatalf("final no-op progress must precede the existing summary: %q", stdout)
	}
}

// TestCmdSyncCloudImportPrintsSkippedRelationWarnings verifies that relation
// upserts skipped for permanently missing endpoints surface as visible CLI
// warnings (issue #1135) instead of dying silently in the deferred queue, on
// both the imported-chunks path and the no-new-chunks path.
func TestCmdSyncCloudImportPrintsSkippedRelationWarnings(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncImport := syncImport
	originalSyncImportWithProgress := syncImportWithProgress
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncImport = originalSyncImport
		syncImportWithProgress = originalSyncImportWithProgress
		syncStatus = originalSyncStatus
	})

	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)

	t.Setenv("ENGRAM_CLOUD_SERVER", "https://cloud.example.test")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "token-abc")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		_ = s.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	cases := []struct {
		name   string
		result *engramsync.ImportResult
	}{
		{
			name: "imported chunks",
			result: &engramsync.ImportResult{
				ChunksImported:       1,
				SessionsImported:     1,
				ObservationsImported: 1,
				SkippedRelations:     []string{"relation rel-a obs-a->obs-b: referenced observation missing permanently"},
			},
		},
		{
			name: "no new chunks",
			result: &engramsync.ImportResult{
				ChunksSkipped:    1,
				SkippedRelations: []string{"relation rel-a obs-a->obs-b: referenced observation missing permanently"},
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			syncImportWithProgress = func(_ *engramsync.Syncer, report func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
				report(engramsync.ImportProgress{Percentage: 100})
				report(engramsync.ImportProgress{Percentage: 100})
				return tc.result, nil
			}
			syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
				return 1, 1, 0, nil
			}

			withArgs(t, "engram", "sync", "--cloud", "--import", "--project", "proj-a")
			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
			if recovered != nil || stderr != "" {
				t.Fatalf("expected successful cloud import, panic=%v stderr=%q", recovered, stderr)
			}
			if !strings.Contains(stdout, "WARNING skipped relation rel-a obs-a->obs-b: referenced observation missing permanently") {
				t.Fatalf("expected skipped relation warning in import output, got:\n%s", stdout)
			}
		})
	}
}
