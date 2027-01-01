package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/mcp"
	"github.com/Gentleman-Programming/engram/v3/internal/obsidian"
	"github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/setup"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
	versioncheck "github.com/Gentleman-Programming/engram/v3/internal/version"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	windowsTempDirCleanupAttempts = 10
	windowsTempDirCleanupDelay    = 10 * time.Millisecond
	windowsErrorDirNotEmpty       = syscall.Errno(145)
)

func TestRemoveWindowsTestTempDir(t *testing.T) {
	const dir = "test-dir"

	wrappedDirNotEmpty := fmt.Errorf("wrapped: %w", windowsErrorDirNotEmpty)
	wrappedPermission := fmt.Errorf("wrapped: %w", os.ErrPermission)
	exhaustedRemoveErrors := make([]error, windowsTempDirCleanupAttempts)
	for i := range exhaustedRemoveErrors {
		exhaustedRemoveErrors[i] = wrappedDirNotEmpty
	}

	tests := []struct {
		name            string
		removeErrors    []error
		wantRemoveCalls int
		wantSleepCalls  int
		wantErr         error
		wantErrMessage  string
	}{
		{
			name:            "immediate successful removal",
			removeErrors:    []error{nil},
			wantRemoveCalls: 1,
		},
		{
			name:            "wrapped directory not empty followed by success",
			removeErrors:    []error{wrappedDirNotEmpty, nil},
			wantRemoveCalls: 2,
			wantSleepCalls:  1,
		},
		{
			name:            "immediate wrapped non-directory-not-empty error",
			removeErrors:    []error{wrappedPermission},
			wantRemoveCalls: 1,
			wantErr:         os.ErrPermission,
			wantErrMessage:  fmt.Sprintf("remove test temp directory %q: %v", dir, wrappedPermission),
		},
		{
			name:            "wrapped directory not empty through retry exhaustion",
			removeErrors:    exhaustedRemoveErrors,
			wantRemoveCalls: windowsTempDirCleanupAttempts,
			wantSleepCalls:  windowsTempDirCleanupAttempts - 1,
			wantErr:         windowsErrorDirNotEmpty,
			wantErrMessage: fmt.Sprintf("remove test temp directory %q after %d attempts: %v",
				dir, windowsTempDirCleanupAttempts, wrappedDirNotEmpty),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var removeDirs []string
			removeAll := func(gotDir string) error {
				removeDirs = append(removeDirs, gotDir)
				return tc.removeErrors[len(removeDirs)-1]
			}
			var sleepDurations []time.Duration
			sleep := func(duration time.Duration) {
				sleepDurations = append(sleepDurations, duration)
			}

			err := removeWindowsTestTempDir(dir, removeAll, sleep)

			if len(removeDirs) != tc.wantRemoveCalls {
				t.Fatalf("remove calls = %d, want %d", len(removeDirs), tc.wantRemoveCalls)
			}
			for _, gotDir := range removeDirs {
				if gotDir != dir {
					t.Fatalf("remove directory = %q, want %q", gotDir, dir)
				}
			}
			if len(sleepDurations) != tc.wantSleepCalls {
				t.Fatalf("sleep calls = %d, want %d", len(sleepDurations), tc.wantSleepCalls)
			}
			for _, gotDuration := range sleepDurations {
				if gotDuration != windowsTempDirCleanupDelay {
					t.Fatalf("sleep duration = %s, want %s", gotDuration, windowsTempDirCleanupDelay)
				}
			}
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("removeWindowsTestTempDir() error = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("removeWindowsTestTempDir() error = %v, want errors.Is(..., %v)", err, tc.wantErr)
			}
			if err.Error() != tc.wantErrMessage {
				t.Fatalf("removeWindowsTestTempDir() error = %q, want %q", err, tc.wantErrMessage)
			}
		})
	}
}

func removeWindowsTestTempDir(dir string, removeAll func(string) error, sleep func(time.Duration)) error {
	var cleanupErr error
	for attempt := 1; attempt <= windowsTempDirCleanupAttempts; attempt++ {
		cleanupErr = removeAll(dir)
		if cleanupErr == nil {
			return nil
		}
		if !errors.Is(cleanupErr, windowsErrorDirNotEmpty) {
			return fmt.Errorf("remove test temp directory %q: %w", dir, cleanupErr)
		}
		if attempt < windowsTempDirCleanupAttempts {
			sleep(windowsTempDirCleanupDelay)
		}
	}
	return fmt.Errorf("remove test temp directory %q after %d attempts: %w", dir, windowsTempDirCleanupAttempts, cleanupErr)
}

func testTempDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return t.TempDir()
	}

	dir, err := os.MkdirTemp("", "engram-test-")
	if err != nil {
		t.Fatalf("create test temp directory: %v", err)
	}
	t.Cleanup(func() {
		if err := removeWindowsTestTempDir(dir, os.RemoveAll, time.Sleep); err != nil {
			t.Fatal(err)
		}
	})
	return dir
}

func testConfig(t *testing.T) store.Config {
	t.Helper()
	cfg, err := store.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = testTempDir(t)
	return cfg
}

func withArgs(t *testing.T, args ...string) {
	t.Helper()
	// Normal main() now changes process TEMP/TMP on Windows. Restore those
	// values before deleting any root they may reference, and keep an otherwise
	// unconfigured mocked-store dispatch away from the user's default data dir.
	if runtime.GOOS == "windows" && len(args) > 1 {
		switch strings.ToLower(strings.TrimSpace(args[1])) {
		case "test", "compatibility", "migrate-copy", "version", "--version", "-v", "help", "--help", "-h", "init", "hook":
		default:
			isolateMainStartup(t)
		}
	}
	old := os.Args
	os.Args = args
	t.Cleanup(func() {
		os.Args = old
	})
}

// isolateMainStartup leaves explicit fixture configs and configuration errors
// intact. Only the resolved real default is redirected; no home files are read.
func isolateMainStartup(t *testing.T) {
	t.Helper()
	root := t.TempDir() // Register deletion before environment restoration (LIFO).
	for _, key := range []string{"TEMP", "TMP"} {
		value, present := os.LookupEnv(key)
		t.Cleanup(func() {
			if present {
				_ = os.Setenv(key, value)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
	oldConfig := storeDefaultConfig
	storeDefaultConfig = func() (store.Config, error) {
		cfg, err := oldConfig()
		if err != nil {
			return cfg, err
		}
		defaultCfg, defaultErr := store.DefaultConfig()
		if defaultErr == nil && cfg.DataDir == defaultCfg.DataDir {
			cfg.DataDir = filepath.Join(root, "data")
		}
		return cfg, nil
	}
	t.Cleanup(func() { storeDefaultConfig = oldConfig })
}

func withCwd(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir to %s: %v", dir, err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(old)
	})
}

func stubCheckForUpdates(t *testing.T, result versioncheck.CheckResult) {
	t.Helper()
	old := checkForUpdates
	checkForUpdates = func(string) versioncheck.CheckResult { return result }
	t.Cleanup(func() { checkForUpdates = old })
}

func captureOutput(t *testing.T, fn func()) (stdout string, stderr string) {
	t.Helper()

	oldOut := os.Stdout
	oldErr := os.Stderr

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		t.Fatalf("stderr pipe: %v", err)
	}

	type captureResult struct {
		output []byte
		err    error
	}
	drain := func(r *os.File) <-chan captureResult {
		done := make(chan captureResult, 1)
		go func() {
			output, err := io.ReadAll(r)
			done <- captureResult{output: output, err: err}
		}()
		return done
	}
	outDone := drain(outR)
	errDone := drain(errR)

	os.Stdout = outW
	os.Stderr = errW

	defer func() {
		os.Stdout = oldOut
		os.Stderr = oldErr
		_ = outW.Close()
		_ = errW.Close()

		outResult := <-outDone
		errResult := <-errDone
		_ = outR.Close()
		_ = errR.Close()
		if outResult.err != nil {
			t.Fatalf("read stdout: %v", outResult.err)
		}
		if errResult.err != nil {
			t.Fatalf("read stderr: %v", errResult.err)
		}
		stdout = string(outResult.output)
		stderr = string(errResult.output)
	}()

	fn()
	return stdout, stderr
}

func TestCaptureOutputRestoresStreams(t *testing.T) {
	t.Run("after normal return", func(t *testing.T) {
		originalStdout := os.Stdout
		originalStderr := os.Stderr

		captureOutput(t, func() {})

		if os.Stdout != originalStdout {
			t.Fatal("stdout was not restored")
		}
		if os.Stderr != originalStderr {
			t.Fatal("stderr was not restored")
		}
	})

	t.Run("after panic", func(t *testing.T) {
		originalStdout := os.Stdout
		originalStderr := os.Stderr
		const wantPanic = "capture output panic"

		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			captureOutput(t, func() {
				panic(wantPanic)
			})
		}()

		if recovered != wantPanic {
			t.Fatalf("recovered panic = %v, want %q", recovered, wantPanic)
		}
		if os.Stdout != originalStdout {
			t.Fatal("stdout was not restored")
		}
		if os.Stderr != originalStderr {
			t.Fatal("stderr was not restored")
		}
	})
}

func TestLargeStdoutAndStderrAreCapturedCompletely(t *testing.T) {
	const helperEnv = "ENGRAM_TEST_CAPTURE_OUTPUT_LARGE_STREAMS_HELPER"
	const payloadSize = 256 * 1024

	if os.Getenv(helperEnv) == "1" {
		stdoutPayload := strings.Repeat("o", payloadSize)
		stderrPayload := strings.Repeat("e", payloadSize)
		stdout, stderr := captureOutput(t, func() {
			if _, err := io.WriteString(os.Stdout, stdoutPayload); err != nil {
				t.Fatalf("write stdout: %v", err)
			}
			if _, err := io.WriteString(os.Stderr, stderrPayload); err != nil {
				t.Fatalf("write stderr: %v", err)
			}
		})
		if stdout != stdoutPayload {
			t.Fatalf("stdout capture length = %d, want %d", len(stdout), len(stdoutPayload))
		}
		if stderr != stderrPayload {
			t.Fatalf("stderr capture length = %d, want %d", len(stderr), len(stderrPayload))
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLargeStdoutAndStderrAreCapturedCompletely$", "-test.count=1")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	output, err := cmd.CombinedOutput()
	const maxDiagnosticOutput = 4096
	diagnostic := string(output)
	if len(diagnostic) > maxDiagnosticOutput {
		diagnostic = diagnostic[:maxDiagnosticOutput] + "\n... subprocess output truncated"
	}
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("captureOutput helper timed out after 10s; subprocess output:\n%s", diagnostic)
	}
	if err != nil {
		t.Fatalf("captureOutput helper failed: %v\nsubprocess output:\n%s", err, diagnostic)
	}
}

func TestCaptureOutputDrainsLargeStdoutAndStderrConcurrently(t *testing.T) {
	stdout := strings.Repeat("stdout ", 12*1024)
	stderr := strings.Repeat("stderr ", 12*1024)

	gotStdout, gotStderr := captureOutput(t, func() {
		_, _ = fmt.Fprint(os.Stdout, stdout)
		_, _ = fmt.Fprint(os.Stderr, stderr)
	})

	if gotStdout != stdout || gotStderr != stderr {
		t.Fatalf("captureOutput() = (%d stdout bytes, %d stderr bytes), want exact output", len(gotStdout), len(gotStderr))
	}
}

func mustSeedObservation(t *testing.T, cfg store.Config, sessionID, project, typ, title, content, scope string) int64 {
	t.Helper()

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	if err := s.CreateSession(sessionID, project, "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	id, err := s.AddObservation(store.AddObservationParams{
		SessionID: sessionID,
		Type:      typ,
		Title:     title,
		Content:   content,
		Project:   project,
		Scope:     scope,
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	return id
}

func rewriteLegacyProjectName(t *testing.T, cfg store.Config, from, to string) {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	for _, table := range []string{"observations", "sessions", "user_prompts"} {
		if _, err := db.Exec("UPDATE "+table+" SET project = ? WHERE project = ?", to, from); err != nil {
			t.Fatalf("rewrite %s project: %v", table, err)
		}
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "short string", in: "abc", max: 10, want: "abc"},
		{name: "exact length", in: "hello", max: 5, want: "hello"},
		{name: "long string", in: "abcdef", max: 3, want: "abc..."},
		{name: "spanish accents", in: "Decisión de arquitectura", max: 8, want: "Decisión..."},
		{name: "emoji", in: "🐛🔧🚀✨🎉💡", max: 3, want: "🐛🔧🚀..."},
		{name: "mixed ascii and multibyte", in: "café☕latte", max: 5, want: "café☕..."},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncate(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("truncate(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
}

func TestPrintUsage(t *testing.T) {
	oldVersion := version
	version = "test-version"
	t.Cleanup(func() {
		version = oldVersion
	})

	stdout, stderr := captureOutput(t, func() { printUsage() })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "engram vtest-version") {
		t.Fatalf("usage missing version: %q", stdout)
	}
	if !strings.Contains(stdout, "search <query>") || !strings.Contains(stdout, "[--match all|any]") || !strings.Contains(stdout, "setup [agent]") {
		t.Fatalf("usage missing expected commands: %q", stdout)
	}
	for _, agent := range []string{"opencode", "pi", "claude-code", "gemini-cli", "codex", "antigravity-cli", "windsurf", "qwen", "kiro", "cursor", "vscode-copilot", "kilocode", "kimi", "commandcode"} {
		if !strings.Contains(stdout, agent) {
			t.Fatalf("usage missing setup agent %q: %q", agent, stdout)
		}
	}
	if !strings.Contains(stdout, "cloud <subcommand>") {
		t.Fatalf("usage missing cloud command tree: %q", stdout)
	}
	if !strings.Contains(stdout, "serve      Run cloud backend + dashboard") {
		t.Fatalf("usage missing cloud serve command: %q", stdout)
	}
	if !strings.Contains(stdout, "Required for cloud serve in BOTH token auth and insecure no-auth mode") {
		t.Fatalf("usage missing updated ENGRAM_CLOUD_ALLOWED_PROJECTS contract: %q", stdout)
	}
	for _, token := range []string{
		"ENGRAM_DATABASE_URL",
		"ENGRAM_CLOUD_HOST",
		"ENGRAM_CLOUD_MAX_PUSH_BYTES",
		"ENGRAM_CLOUD_TOKEN",
		"ENGRAM_CLOUD_INSECURE_NO_AUTH",
		"Cannot be combined with ENGRAM_CLOUD_TOKEN",
		"Cannot be combined with ENGRAM_CLOUD_ADMIN",
		"ENGRAM_CLOUD_ADMIN",
	} {
		if !strings.Contains(stdout, token) {
			t.Fatalf("usage missing cloud serve env/runtime rule %q: %q", token, stdout)
		}
	}
}

func TestHelpDocumentsUpdateCheckOptOut(t *testing.T) {
	stdout, stderr := captureOutput(t, func() { printUsage() })
	if stderr != "" {
		t.Fatalf("unexpected stderr: %q", stderr)
	}
	environment := stdout[strings.Index(stdout, "Environment:"):]
	for _, want := range []string{
		"ENGRAM_NO_UPDATE_CHECK",
		"Set to 1 to disable GitHub release update checks for every caller",
		"including the TUI",
		"true, yes, and on are also accepted",
	} {
		if !strings.Contains(environment, want) {
			t.Errorf("help missing %q in the Environment block", want)
		}
	}
}

func TestPrintPostInstall(t *testing.T) {
	const (
		mcpConfiguredMessage = "Configuration written: the OpenCode plugin and Engram MCP registration."
		mcpManualMessage     = "Plugin written, but Engram MCP registration needs the manual configuration shown above."
		toolGuidance         = "confirm it can use an `engram_mem_*` tool before relying on Engram."
	)

	tests := []struct {
		name       string
		result     *setup.Result
		expects    []string
		notExpects []string
	}{
		{
			name:       "opencode with subagent monitor enabled",
			result:     &setup.Result{Agent: "opencode", MCPConfigured: true, TUIPluginEnabled: true},
			expects:    []string{mcpConfiguredMessage, "opencode mcp list", toolGuidance, "cannot verify tool exposure", "opencode-subagent-statusline", "auto-starts"},
			notExpects: []string{mcpManualMessage, "engram serve &"},
		},
		{
			name:       "opencode with MCP configured and subagent monitor disabled",
			result:     &setup.Result{Agent: "opencode", MCPConfigured: true, TUIPluginEnabled: false},
			expects:    []string{mcpConfiguredMessage, "opencode mcp list", toolGuidance, "cannot verify tool exposure", "auto-starts"},
			notExpects: []string{mcpManualMessage, "opencode-subagent-statusline", "engram serve &"},
		},
		{
			name:       "opencode with incomplete MCP registration and subagent monitor enabled",
			result:     &setup.Result{Agent: "opencode", MCPConfigured: false, TUIPluginEnabled: true},
			expects:    []string{mcpManualMessage, "opencode mcp list", toolGuidance, "cannot verify tool exposure", "opencode-subagent-statusline", "auto-starts"},
			notExpects: []string{mcpConfiguredMessage, "engram serve &"},
		},
		{
			name:       "opencode with incomplete MCP registration",
			result:     &setup.Result{Agent: "opencode", MCPConfigured: false, TUIPluginEnabled: false},
			expects:    []string{mcpManualMessage, "opencode mcp list", toolGuidance, "cannot verify tool exposure", "auto-starts"},
			notExpects: []string{mcpConfiguredMessage, "opencode-subagent-statusline", "engram serve &"},
		},
		{
			name:       "pi",
			result:     &setup.Result{Agent: "pi"},
			expects:    []string{"Restart Pi", "pi list"},
			notExpects: []string{"ENGRAM_BIN"},
		},
		{
			name:    "gemini-cli",
			result:  &setup.Result{Agent: "gemini-cli"},
			expects: []string{"Restart Gemini CLI", "~/.gemini/settings.json"},
		},
		{
			name:    "codex",
			result:  &setup.Result{Agent: "codex"},
			expects: []string{"Restart Codex", "~/.codex/config.toml"},
		},
		{
			name:    "antigravity-cli",
			result:  &setup.Result{Agent: "antigravity-cli"},
			expects: []string{"Restart Antigravity", "~/.gemini/config/mcp_config.json", "~/.gemini/GEMINI.md"},
		},
		{
			name:    "windsurf",
			result:  &setup.Result{Agent: "windsurf"},
			expects: []string{"Restart Windsurf", "~/.codeium/windsurf/mcp_config.json"},
		},
		{
			name:    "qwen",
			result:  &setup.Result{Agent: "qwen"},
			expects: []string{"Restart Qwen Code", "~/.qwen/settings.json"},
		},
		{
			name:    "kiro",
			result:  &setup.Result{Agent: "kiro"},
			expects: []string{"Restart Kiro", "~/.kiro/settings/mcp.json"},
		},
		{
			name:    "cursor",
			result:  &setup.Result{Agent: "cursor"},
			expects: []string{"Restart Cursor", "~/.cursor/mcp.json", "engram-memory-protocol.md", "User Rules"},
		},
		{
			name:    "vscode-copilot",
			result:  &setup.Result{Agent: "vscode-copilot"},
			expects: []string{"Restart VS Code", "servers.engram", "engram.instructions.md"},
		},
		{
			name:    "kilocode",
			result:  &setup.Result{Agent: "kilocode"},
			expects: []string{"Restart Kilo Code", "~/.config/kilo/opencode.json"},
		},
		// kimi lives in TestPrintPostInstallKimiUsesEffectivePaths: its steps
		// depend on KIMI_CODE_HOME, so the expectations need explicit env control.
		{
			name:    "commandcode",
			result:  &setup.Result{Agent: "commandcode"},
			expects: []string{"Restart the CommandCode session", "~/.commandcode/mcp.json", "~/.commandcode/AGENTS.md"},
		},
		{
			name:   "unknown",
			result: &setup.Result{Agent: "unknown"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr := captureOutput(t, func() { printPostInstall(tc.result) })
			if stderr != "" {
				t.Fatalf("expected no stderr, got: %q", stderr)
			}
			for _, expected := range tc.expects {
				if !strings.Contains(stdout, expected) {
					t.Fatalf("output missing %q: %q", expected, stdout)
				}
			}
			for _, forbidden := range tc.notExpects {
				if strings.Contains(stdout, forbidden) {
					t.Fatalf("output unexpectedly contains %q: %q", forbidden, stdout)
				}
			}
			if len(tc.expects) == 0 && stdout != "" {
				t.Fatalf("expected empty output for unknown agent, got: %q", stdout)
			}
		})
	}
}

// TestPrintPostInstallKimiUsesEffectivePaths verifies the Kimi Code next steps
// name the files setup actually wrote: the default data root when
// KIMI_CODE_HOME is unset, and the override when it holds an absolute path.
func TestPrintPostInstallKimiUsesEffectivePaths(t *testing.T) {
	kimiSteps := func(t *testing.T) string {
		t.Helper()
		stdout, stderr := captureOutput(t, func() { printPostInstall(&setup.Result{Agent: "kimi"}) })
		if stderr != "" {
			t.Fatalf("expected no stderr, got: %q", stderr)
		}
		return stdout
	}

	t.Run("default data root", func(t *testing.T) {
		t.Setenv("KIMI_CODE_HOME", "")

		stdout := kimiSteps(t)
		for _, expected := range []string{
			"Restart Kimi Code",
			filepath.Join(".kimi-code", "mcp.json"),
			filepath.Join(".kimi-code", "AGENTS.md"),
		} {
			if !strings.Contains(stdout, expected) {
				t.Fatalf("output missing %q: %q", expected, stdout)
			}
		}
	})

	t.Run("absolute KIMI_CODE_HOME", func(t *testing.T) {
		custom := t.TempDir()
		t.Setenv("KIMI_CODE_HOME", custom)

		stdout := kimiSteps(t)
		for _, expected := range []string{
			filepath.Join(custom, "mcp.json"),
			filepath.Join(custom, "AGENTS.md"),
		} {
			if !strings.Contains(stdout, expected) {
				t.Fatalf("output missing %q: %q", expected, stdout)
			}
		}
		if strings.Contains(stdout, filepath.Join(".kimi-code", "mcp.json")) {
			t.Fatalf("output still points at the default root: %q", stdout)
		}
	})
}

func TestPrintPostInstallClaudeCodeAllowlist(t *testing.T) {
	t.Run("user accepts allowlist", func(t *testing.T) {
		oldScan := scanInputLine
		oldAllowlist := setupAddClaudeCodeAllowlist
		t.Cleanup(func() {
			scanInputLine = oldScan
			setupAddClaudeCodeAllowlist = oldAllowlist
		})

		scanInputLine = func(a ...any) (int, error) {
			ptr := a[0].(*string)
			*ptr = "y"
			return 1, nil
		}
		allowlistCalled := false
		setupAddClaudeCodeAllowlist = func() error {
			allowlistCalled = true
			return nil
		}

		stdout, _ := captureOutput(t, func() { printPostInstall(&setup.Result{Agent: "claude-code"}) })
		if !allowlistCalled {
			t.Fatalf("expected AddClaudeCodeAllowlist to be called")
		}
		if !strings.Contains(stdout, "tools added to allowlist") {
			t.Fatalf("expected success message, got: %q", stdout)
		}
		if !strings.Contains(stdout, "Restart Claude Code") {
			t.Fatalf("expected next steps, got: %q", stdout)
		}
	})

	t.Run("user declines allowlist", func(t *testing.T) {
		oldScan := scanInputLine
		oldAllowlist := setupAddClaudeCodeAllowlist
		t.Cleanup(func() {
			scanInputLine = oldScan
			setupAddClaudeCodeAllowlist = oldAllowlist
		})

		scanInputLine = func(a ...any) (int, error) {
			ptr := a[0].(*string)
			*ptr = "n"
			return 1, nil
		}
		allowlistCalled := false
		setupAddClaudeCodeAllowlist = func() error {
			allowlistCalled = true
			return nil
		}

		stdout, _ := captureOutput(t, func() { printPostInstall(&setup.Result{Agent: "claude-code"}) })
		if allowlistCalled {
			t.Fatalf("expected AddClaudeCodeAllowlist NOT to be called")
		}
		if !strings.Contains(stdout, "Skipped") {
			t.Fatalf("expected skip message, got: %q", stdout)
		}
	})

	t.Run("allowlist error shows warning", func(t *testing.T) {
		oldScan := scanInputLine
		oldAllowlist := setupAddClaudeCodeAllowlist
		t.Cleanup(func() {
			scanInputLine = oldScan
			setupAddClaudeCodeAllowlist = oldAllowlist
		})

		scanInputLine = func(a ...any) (int, error) {
			ptr := a[0].(*string)
			*ptr = "y"
			return 1, nil
		}
		setupAddClaudeCodeAllowlist = func() error {
			return os.ErrPermission
		}

		_, stderr := captureOutput(t, func() { printPostInstall(&setup.Result{Agent: "claude-code"}) })
		if !strings.Contains(stderr, "warning") {
			t.Fatalf("expected warning in stderr, got: %q", stderr)
		}
	})
}

func TestCmdSyncCloudRegressionPreservesLegacyBehaviorWithUpgradeStatePresent(t *testing.T) {
	stubExitWithPanic(t)
	stubRuntimeHooks(t)

	originalSyncExport := syncExport
	originalSyncStatus := syncStatus
	t.Cleanup(func() {
		syncExport = originalSyncExport
		syncStatus = originalSyncStatus
	})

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
	if err := s.SaveCloudUpgradeState(store.CloudUpgradeState{
		Project:          "proj-a",
		Stage:            store.UpgradeStageDoctorBlocked,
		RepairClass:      store.UpgradeRepairClassRepairable,
		LastErrorCode:    "upgrade_repairable_unenrolled",
		LastErrorMessage: "legacy metadata drift",
	}); err != nil {
		_ = s.Close()
		t.Fatalf("seed upgrade state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{ChunkID: "chunk-regression", SessionsExported: 1}, nil
	}
	syncStatus = func(*engramsync.Syncer) (int, int, int, error) {
		return 1, 1, 0, nil
	}

	withArgs(t, "engram", "sync", "--cloud", "--project", "proj-a")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("cloud sync regression path should stay successful, panic=%v stderr=%q", recovered, stderr)
	}
	if !strings.Contains(stdout, "Cloud sync complete for project \"proj-a\".") {
		t.Fatalf("expected unchanged cloud sync success messaging, got %q", stdout)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("store.New (verify): %v", err)
	}
	defer s.Close()
	state, err := s.GetCloudUpgradeState("proj-a")
	if err != nil {
		t.Fatalf("load upgrade state: %v", err)
	}
	if state == nil || state.Stage != store.UpgradeStageDoctorBlocked {
		t.Fatalf("sync --cloud must not mutate upgrade stage; got %+v", state)
	}
}

func TestParseSaveArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    saveArgs
		wantErr string
	}{
		{
			name: "flags before positionals",
			args: []string{"--project", "myproject", "title", "content"},
			want: saveArgs{title: "title", content: "content", typ: "manual", projectName: "myproject", scope: "project"},
		},
		{
			name: "positional first remains supported",
			args: []string{"title", "content", "--type", "bugfix", "--project", "alpha", "--scope", "personal", "--topic", "auth/token"},
			want: saveArgs{title: "title", content: "content", typ: "bugfix", projectName: "alpha", scope: "personal", topicKey: "auth/token"},
		},
		{
			name: "flags between positionals",
			args: []string{"title", "--scope", "global", "content"},
			want: saveArgs{title: "title", content: "content", typ: "manual", scope: "global"},
		},
		{
			name: "end of options permits dash-prefixed positionals",
			args: []string{"--project", "myproject", "--", "--title", "--content"},
			want: saveArgs{title: "--title", content: "--content", typ: "manual", projectName: "myproject", scope: "project"},
		},
		{name: "missing flag value", args: []string{"title", "content", "--project"}, wantErr: "--project requires a value"},
		{name: "flag cannot consume following flag", args: []string{"--project", "--scope", "global", "title", "content"}, wantErr: "--project requires a value"},
		{name: "unknown flag", args: []string{"title", "content", "--unknown"}, wantErr: "unknown save flag: --unknown"},
		{name: "missing positionals", args: []string{"--project", "myproject"}, wantErr: "save requires exactly two positional arguments"},
		{name: "extra positional", args: []string{"title", "content", "extra"}, wantErr: "save requires exactly two positional arguments"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSaveArgs(tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseSaveArgs(%v) error = %v, want %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSaveArgs(%v): %v", tc.args, err)
			}
			if got != tc.want {
				t.Fatalf("parseSaveArgs(%v) = %#v, want %#v", tc.args, got, tc.want)
			}
		})
	}
}

func TestCmdSaveRejectsFlagOnlyArgumentsBeforeOpeningStore(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	withArgs(t, "engram", "save", "--project", "myproject")

	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("cmdSave panic = %v, want exitCode", recovered)
	}
	if !strings.Contains(stderr, "usage: engram save") || !strings.Contains(stderr, "save requires exactly two positional arguments") {
		t.Fatalf("cmdSave stderr = %q, want usage error", stderr)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid save opened store or left state: %v", err)
	}
}

func TestCmdSaveAndSearch(t *testing.T) {
	cfg := testConfig(t)

	withArgs(t,
		"engram", "save", "my-title", "my-content",
		"--type", "bugfix",
		"--project", "alpha",
		"--scope", "personal",
		"--topic", "auth/token",
	)

	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Memory saved:") || !strings.Contains(stdout, "my-title") {
		t.Fatalf("unexpected save output: %q", stdout)
	}

	withArgs(t, "engram", "search", "my-content", "--type", "bugfix", "--project", "alpha", "--scope", "personal", "--limit", "1")
	searchOut, searchErr := captureOutput(t, func() { cmdSearch(cfg) })
	if searchErr != "" {
		t.Fatalf("expected no stderr from search, got: %q", searchErr)
	}
	if !strings.Contains(searchOut, "Found 1 memories") || !strings.Contains(searchOut, "my-title") {
		t.Fatalf("unexpected search output: %q", searchOut)
	}

	// Any term is enough by default; --match all still requires every term.
	withArgs(t, "engram", "search", "my-content", "zzzz", "--project", "alpha")
	partialOut, _ := captureOutput(t, func() { cmdSearch(cfg) })
	withArgs(t, "engram", "search", "my-content", "zzzz", "--project", "alpha", "--match", "all")
	strictOut, _ := captureOutput(t, func() { cmdSearch(cfg) })
	if !strings.Contains(partialOut, "my-title") || !strings.Contains(strictOut, "No memories found") {
		t.Fatalf("default = %q, --match all = %q", partialOut, strictOut)
	}

	withArgs(t, "engram", "search", "definitely-not-found")
	noneOut, noneErr := captureOutput(t, func() { cmdSearch(cfg) })
	if noneErr != "" {
		t.Fatalf("expected no stderr from empty search, got: %q", noneErr)
	}
	if !strings.Contains(noneOut, "No memories found") {
		t.Fatalf("expected empty search message, got: %q", noneOut)
	}
}

func TestCmdSaveReportsContentTruncation(t *testing.T) {
	cfg := testConfig(t)
	content := strings.Repeat("x", cfg.MaxObservationLength+1)
	withArgs(t, "engram", "save", "oversized-title", content, "--project", "alpha")

	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	if !strings.Contains(stdout, "Memory saved:") {
		t.Fatalf("save output = %q, want success", stdout)
	}
	wantWarning := fmt.Sprintf("WARNING: Content was truncated from %d to %d bytes", len(content), cfg.MaxObservationLength)
	if !strings.Contains(stderr, wantWarning) {
		t.Fatalf("save stderr = %q, want truncation warning %q", stderr, wantWarning)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	var storedContent string
	if err := s.DB().QueryRow(`SELECT content FROM observations WHERE title = ?`, "oversized-title").Scan(&storedContent); err != nil {
		t.Fatalf("load saved observation: %v", err)
	}
	if !strings.Contains(storedContent, "... [truncated]") {
		t.Fatalf("stored content = %q, want truncation marker", storedContent)
	}
}

func TestCmdSaveResolvesConfiguredProjectWithoutFlag(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	cwd := t.TempDir()
	configDir := filepath.Join(cwd, ".engram")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("create project config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"Configured-Project"}`), 0644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	withCwd(t, cwd)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store to enroll project: %v", err)
	}
	if err := s.EnrollProject("configured-project"); err != nil {
		if closeErr := s.Close(); closeErr != nil {
			t.Fatalf("close store after failed enrollment: %v", closeErr)
		}
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close enrolled store: %v", err)
	}
	withArgs(t, "engram", "save", "resolved-title", "resolved-content")

	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	if stderr != "" || !strings.Contains(stdout, "Memory saved:") {
		t.Fatalf("cmdSave output = stdout %q stderr %q", stdout, stderr)
	}

	s, err = store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	session, err := s.GetSession("manual-save-configured-project")
	if err != nil || session.Project != "configured-project" {
		t.Fatalf("resolved session = %#v, err=%v", session, err)
	}
	observations, err := s.RecentObservations("configured-project", "project", 10)
	if err != nil || len(observations) != 1 || observations[0].Title != "resolved-title" {
		t.Fatalf("resolved observations = %#v, err=%v", observations, err)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ?`, "configured-project").Scan(&mutations); err != nil || mutations != 2 {
		t.Fatalf("resolved journal mutations = %d, err=%v, want 2", mutations, err)
	}
}

// assertCmdSaveOwnedBy runs cmdSave and asserts the manual session and its
// observation landed under the expected project.
func assertCmdSaveOwnedBy(t *testing.T, cfg store.Config, rawProject, wantProject string) {
	t.Helper()
	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	wantWarning := fmt.Sprintf("Project name normalized: %q → %q", rawProject, wantProject)
	if !strings.Contains(stdout, "Memory saved:") || !strings.Contains(stderr, wantWarning) {
		t.Fatalf("cmdSave output = stdout %q stderr %q, want %q", stdout, stderr, wantWarning)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	session, err := s.GetSession("manual-save-" + wantProject)
	if err != nil || session.Project != wantProject {
		t.Fatalf("resolved session = %#v, err=%v, want project %q", session, err, wantProject)
	}
	observations, err := s.RecentObservations(wantProject, "project", 10)
	if err != nil || len(observations) != 1 || observations[0].Title != "resolved-title" {
		t.Fatalf("resolved observations = %#v, err=%v", observations, err)
	}
}

// seedDetectedProjectCWD points the working directory at a project whose
// .engram/config.json names a project other than any process-level override.
func seedDetectedProjectCWD(t *testing.T) {
	t.Helper()
	cwd := t.TempDir()
	configDir := filepath.Join(cwd, ".engram")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("create project config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"Configured-Project"}`), 0644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	withCwd(t, cwd)
}

func TestCmdSaveHonorsEngramProjectEnvironmentOverride(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	seedDetectedProjectCWD(t)
	t.Setenv("ENGRAM_PROJECT", "Env-Project")
	withArgs(t, "engram", "save", "resolved-title", "resolved-content")

	assertCmdSaveOwnedBy(t, cfg, "Env-Project", "env-project")
}

func TestCmdSaveExplicitProjectFlagBeatsEnvironmentOverride(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	seedDetectedProjectCWD(t)
	t.Setenv("ENGRAM_PROJECT", "Env-Project")
	withArgs(t, "engram", "save", "resolved-title", "resolved-content", "--project", "Flag-Project")

	assertCmdSaveOwnedBy(t, cfg, "Flag-Project", "flag-project")
}

func TestCmdSaveResolvesConfiguredOrgWithoutFlag(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	cwd := t.TempDir()
	configDir := filepath.Join(cwd, ".engram")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("create project config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"Configured-Project","org":"acme-corp"}`), 0644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	withCwd(t, cwd)
	withArgs(t, "engram", "save", "resolved-title", "resolved-content")

	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	if stderr != "" || !strings.Contains(stdout, "Memory saved:") {
		t.Fatalf("cmdSave output = stdout %q stderr %q", stdout, stderr)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = s.Close() }()
	observations, err := s.RecentObservations("configured-project", "project", 10)
	if err != nil || len(observations) != 1 {
		t.Fatalf("resolved observations = %#v, err=%v", observations, err)
	}
	if observations[0].Org == nil || *observations[0].Org != "acme-corp" {
		t.Fatalf("expected org inherited from config, got %#v", observations[0].Org)
	}
}

func TestCmdSaveExplicitOrgFlagBeatsConfig(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	cwd := t.TempDir()
	configDir := filepath.Join(cwd, ".engram")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("create project config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"Configured-Project","org":"acme-corp"}`), 0644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	withCwd(t, cwd)
	withArgs(t, "engram", "save", "resolved-title", "resolved-content", "--org", "globex-inc")

	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	if stderr != "" || !strings.Contains(stdout, "Memory saved:") {
		t.Fatalf("cmdSave output = stdout %q stderr %q", stdout, stderr)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = s.Close() }()
	observations, err := s.RecentObservations("configured-project", "project", 10)
	if err != nil || len(observations) != 1 {
		t.Fatalf("resolved observations = %#v, err=%v", observations, err)
	}
	if observations[0].Org == nil || *observations[0].Org != "globex-inc" {
		t.Fatalf("expected explicit --org to beat config, got %#v", observations[0].Org)
	}
}

// TestCmdSaveRejectsInvalidOrgValue mirrors TestCmdSearchRejectsInvalidOrgValue
// for `engram save --org`.
func TestCmdSaveRejectsInvalidOrgValue(t *testing.T) {
	t.Run("--org at end of args errors", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "save", "a-title", "a-content", "--org")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdSave(cfg) })
		if exitCode != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", exitCode, stderr)
		}
	})

	t.Run("--org followed by another flag errors", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "save", "a-title", "a-content", "--org", "--scope", "personal")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdSave(cfg) })
		if exitCode != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", exitCode, stderr)
		}
	})

	t.Run("--org with a real value still works", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "save", "a-title", "a-content", "--org", "acme-corp")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdSave(cfg) })
		if exitCode != 0 || strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want a normal save", exitCode, stderr)
		}
	})
}

func TestCmdSearchFiltersByOrg(t *testing.T) {
	cfg := testConfig(t)

	withArgs(t, "engram", "save", "acme-title", "acme-content", "--project", "alpha", "--org", "acme-corp")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving acme observation: %q", stderr)
	}
	withArgs(t, "engram", "save", "globex-title", "globex-content", "--project", "alpha", "--org", "globex-inc")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving globex observation: %q", stderr)
	}

	withArgs(t, "engram", "search", "content", "--project", "alpha", "--org", "acme-corp", "--limit", "10")
	stdout, stderr := captureOutput(t, func() { cmdSearch(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "acme-title") || strings.Contains(stdout, "globex-title") {
		t.Fatalf("expected only the acme-corp result, got: %q", stdout)
	}
}

// TestCmdSearchRejectsInvalidOrgValue is a regression test: --org at the end
// of the args, or immediately followed by another flag, was silently
// consumed as an empty or flag-shaped org instead of erroring, so a typo'd
// invocation quietly searched with the wrong (or no) org filter.
func TestCmdSearchRejectsInvalidOrgValue(t *testing.T) {
	t.Run("--org at end of args errors", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "search", "content", "--org")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdSearch(cfg) })
		if exitCode != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", exitCode, stderr)
		}
	})

	t.Run("--org followed by another flag errors", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "search", "content", "--org", "--scope", "personal")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdSearch(cfg) })
		if exitCode != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", exitCode, stderr)
		}
	})

	t.Run("--org with a real value still works", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "search", "content", "--org", "acme-corp")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdSearch(cfg) })
		if exitCode != 0 || strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want a normal search run", exitCode, stderr)
		}
	})
}

// TestCmdSearchDisplaysOrgInResults is a regression test: search results
// printed project and scope but never org, so a cross-project search could
// not tell which org each result belonged to. Non-nil org must render the
// same way project already does; an untagged result must omit it.
func TestCmdSearchDisplaysOrgInResults(t *testing.T) {
	cfg := testConfig(t)

	withArgs(t, "engram", "save", "acme-title", "acme-content", "--project", "alpha", "--org", "acme-corp")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving acme observation: %q", stderr)
	}
	withArgs(t, "engram", "save", "globex-title", "globex-content", "--project", "alpha", "--org", "globex-inc")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving globex observation: %q", stderr)
	}
	withArgs(t, "engram", "save", "untagged-title", "untagged-content", "--project", "alpha")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving untagged observation: %q", stderr)
	}

	withArgs(t, "engram", "search", "content", "--project", "alpha", "--limit", "10")
	stdout, stderr := captureOutput(t, func() { cmdSearch(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "| org: acme-corp") {
		t.Fatalf("expected acme-corp org label in results, got: %q", stdout)
	}
	if !strings.Contains(stdout, "| org: globex-inc") {
		t.Fatalf("expected globex-inc org label in results, got: %q", stdout)
	}
	if got := strings.Count(stdout, "| org:"); got != 2 {
		t.Fatalf("expected exactly 2 org labels (untagged result must omit org), got %d in: %q", got, stdout)
	}
}

func TestCmdProjectsListFiltersByOrg(t *testing.T) {
	cfg := testConfig(t)

	withArgs(t, "engram", "save", "acme-title", "acme-content", "--project", "acme-project", "--org", "acme-corp")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving acme observation: %q", stderr)
	}
	withArgs(t, "engram", "save", "globex-title", "globex-content", "--project", "globex-project", "--org", "globex-inc")
	if _, stderr := captureOutput(t, func() { cmdSave(cfg) }); stderr != "" {
		t.Fatalf("unexpected stderr saving globex observation: %q", stderr)
	}

	withArgs(t, "engram", "projects", "list", "--org", "acme-corp")
	stdout, stderr := captureOutput(t, func() { cmdProjectsList(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Projects (1) — org: acme-corp") {
		t.Fatalf("expected org-scoped header, got: %q", stdout)
	}
	if !strings.Contains(stdout, "acme-project") || strings.Contains(stdout, "globex-project") {
		t.Fatalf("expected only acme-project in org-filtered listing, got: %q", stdout)
	}
}

// TestCmdProjectsListRejectsInvalidOrgValue mirrors
// TestCmdSearchRejectsInvalidOrgValue for `engram projects list --org`.
func TestCmdProjectsListRejectsInvalidOrgValue(t *testing.T) {
	t.Run("--org at end of args errors", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "projects", "list", "--org")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdProjectsList(cfg) })
		if exitCode != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", exitCode, stderr)
		}
	})

	t.Run("--org followed by another flag errors", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "projects", "list", "--org", "--all")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdProjectsList(cfg) })
		if exitCode != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", exitCode, stderr)
		}
	})

	t.Run("--org with a real value still works", func(t *testing.T) {
		cfg := testConfig(t)
		withArgs(t, "engram", "projects", "list", "--org", "acme-corp")
		_, stderr, exitCode := captureExitPanic(t, func() { cmdProjectsList(cfg) })
		if exitCode != 0 || strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want a normal listing run", exitCode, stderr)
		}
	})
}

func TestCmdSaveUsesDetectionSeamAndPrintsNormalizationWarning(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	cwd := t.TempDir()
	withCwd(t, cwd)
	actualCWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("get current working directory: %v", err)
	}
	withArgs(t, "engram", "save", "resolved-title", "resolved-content")

	originalDetectProjectFull := detectProjectFull
	detectProjectFull = func(gotCWD string, _ project.DetectionOptions) project.DetectionResult {
		if gotCWD != actualCWD {
			t.Fatalf("detection cwd = %q, want %q", gotCWD, actualCWD)
		}
		return project.DetectionResult{Project: " Configured--Project "}
	}
	t.Cleanup(func() { detectProjectFull = originalDetectProjectFull })

	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if recovered != nil || !strings.Contains(stdout, "Memory saved:") {
		t.Fatalf("cmdSave result = stdout %q stderr %q panic %v", stdout, stderr, recovered)
	}
	if !strings.Contains(stderr, `Project name normalized: " Configured--Project " → "configured-project"`) {
		t.Fatalf("normalization warning = %q", stderr)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	if _, err := s.GetSession("manual-save-configured-project"); err != nil {
		t.Fatalf("normalized manual session: %v", err)
	}
}

func TestCmdSaveRejectsUnresolvableProjectBeforeOpeningStore(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	cwd := t.TempDir()
	configDir := filepath.Join(cwd, ".engram")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("create project config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":""}`), 0644); err != nil {
		t.Fatalf("write invalid project config: %v", err)
	}
	withCwd(t, cwd)
	withArgs(t, "engram", "save", "rejected-title", "rejected-content")

	_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSave(cfg) })
	if _, ok := recovered.(exitCode); !ok {
		t.Fatalf("expected fatal exit, got %v", recovered)
	}
	if !strings.Contains(stderr, "cannot save without an unambiguous project identity") {
		t.Fatalf("unexpected rejection: %q", stderr)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unresolvable project opened store or left state: %v", err)
	}
}

func TestCmdTimeline(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "s-1", "proj", "note", "first", "first content", "project")
	focusID := mustSeedObservation(t, cfg, "s-1", "proj", "note", "focus", "focus content", "project")
	mustSeedObservation(t, cfg, "s-1", "proj", "note", "third", "third content", "project")
	t.Setenv("ENGRAM_PROJECT", "proj")

	withArgs(t, "engram", "timeline", strconv.FormatInt(focusID, 10), "--before", "1", "--after", "1")
	stdout, stderr := captureOutput(t, func() { cmdTimeline(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Session:") || !strings.Contains(stdout, ">>> #"+strconv.FormatInt(focusID, 10)) {
		t.Fatalf("timeline output missing expected focus/session info: %q", stdout)
	}
	if !strings.Contains(stdout, "Before") || !strings.Contains(stdout, "After") {
		t.Fatalf("timeline output missing before/after sections: %q", stdout)
	}
}

func TestCmdContextAndStats(t *testing.T) {
	cfg := testConfig(t)

	withArgs(t, "engram", "context")
	emptyCtxOut, emptyCtxErr := captureOutput(t, func() { cmdContext(cfg) })
	if emptyCtxErr != "" {
		t.Fatalf("expected no stderr for empty context, got: %q", emptyCtxErr)
	}
	if !strings.Contains(emptyCtxOut, "No previous session memories found") {
		t.Fatalf("unexpected empty context output: %q", emptyCtxOut)
	}

	mustSeedObservation(t, cfg, "s-ctx", "project-x", "decision", "title", "content", "project")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	_, err = s.AddPrompt(store.AddPromptParams{SessionID: "s-ctx", Content: "user asked about context", Project: "project-x"})
	if err != nil {
		t.Fatalf("AddPrompt: %v", err)
	}
	_ = s.Close()

	withArgs(t, "engram", "context", "project-x")
	ctxOut, ctxErr := captureOutput(t, func() { cmdContext(cfg) })
	if ctxErr != "" {
		t.Fatalf("expected no stderr for populated context, got: %q", ctxErr)
	}
	if !strings.Contains(ctxOut, "## Memory from Previous Sessions") || !strings.Contains(ctxOut, "Recent Observations") {
		t.Fatalf("unexpected populated context output: %q", ctxOut)
	}

	withArgs(t, "engram", "stats", "--all")
	statsOut, statsErr := captureOutput(t, func() { cmdStats(cfg) })
	if statsErr != "" {
		t.Fatalf("expected no stderr from stats, got: %q", statsErr)
	}
	if !strings.Contains(statsOut, "Engram Memory Stats") || !strings.Contains(statsOut, "project-x") {
		t.Fatalf("unexpected stats output: %q", statsOut)
	}
}

func TestCmdExportAndImport(t *testing.T) {
	sourceCfg := testConfig(t)
	targetCfg := testConfig(t)

	mustSeedObservation(t, sourceCfg, "s-exp", "proj-exp", "pattern", "exported", "export me", "project")

	exportPath := filepath.Join(t.TempDir(), "memories.json")

	withArgs(t, "engram", "export", exportPath, "--all")
	exportOut, exportErr := captureOutput(t, func() { cmdExport(sourceCfg) })
	if exportErr != "" {
		t.Fatalf("expected no stderr from export, got: %q", exportErr)
	}
	if !strings.Contains(exportOut, "Exported to "+exportPath) {
		t.Fatalf("unexpected export output: %q", exportOut)
	}

	withArgs(t, "engram", "import", exportPath)
	importOut, importErr := captureOutput(t, func() { cmdImport(targetCfg) })
	if importErr != "" {
		t.Fatalf("expected no stderr from import, got: %q", importErr)
	}
	if !strings.Contains(importOut, "Imported from "+exportPath) {
		t.Fatalf("unexpected import output: %q", importOut)
	}
	for _, want := range []string{
		"  Sessions:",
		"  Observations: 1 imported, 0 updated, 0 skipped stale",
		"  Prompts:",
	} {
		if !strings.Contains(importOut, want) {
			t.Fatalf("import output missing %q: %q", want, importOut)
		}
	}

	s, err := store.New(targetCfg)
	if err != nil {
		t.Fatalf("store.New target: %v", err)
	}
	defer s.Close()

	results, err := s.Search("export", store.SearchOptions{Limit: 10, Project: "proj-exp"})
	if err != nil {
		t.Fatalf("Search after import: %v", err)
	}
	if len(results) == 0 {
		t.Fatalf("expected imported data to be searchable")
	}
}

func TestCmdSyncStatusExportAndImport(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)

	exportCfg := testConfig(t)
	importCfg := testConfig(t)

	mustSeedObservation(t, exportCfg, "s-sync", "sync-project", "note", "sync title", "sync content", "project")

	withArgs(t, "engram", "sync", "--status")
	statusOut, statusErr := captureOutput(t, func() { cmdSync(exportCfg) })
	if statusErr != "" {
		t.Fatalf("expected no stderr from status, got: %q", statusErr)
	}
	if !strings.Contains(statusOut, "Sync status:") {
		t.Fatalf("unexpected status output: %q", statusOut)
	}

	withArgs(t, "engram", "sync", "--all")
	exportOut, exportErr := captureOutput(t, func() { cmdSync(exportCfg) })
	if exportErr != "" {
		t.Fatalf("expected no stderr from sync export, got: %q", exportErr)
	}
	if !strings.Contains(exportOut, "Created chunk") {
		t.Fatalf("unexpected sync export output: %q", exportOut)
	}

	withArgs(t, "engram", "sync", "--import")
	importOut, importErr := captureOutput(t, func() { cmdSync(importCfg) })
	if importErr != "" {
		t.Fatalf("expected no stderr from sync import, got: %q", importErr)
	}
	if !strings.Contains(importOut, "Imported 1 new chunk(s)") {
		t.Fatalf("unexpected sync import output: %q", importOut)
	}

	withArgs(t, "engram", "sync", "--import")
	noopOut, noopErr := captureOutput(t, func() { cmdSync(importCfg) })
	if noopErr != "" {
		t.Fatalf("expected no stderr from second sync import, got: %q", noopErr)
	}
	if !strings.Contains(noopOut, "No new chunks to import") {
		t.Fatalf("unexpected second sync import output: %q", noopOut)
	}
}

func TestCmdSyncDefaultProjectNoData(t *testing.T) {
	t.Setenv(project.EnvProjectOverride, "")
	fixtureParent := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", fixtureParent)
	workDir := filepath.Join(fixtureParent, "repo-name")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	withCwd(t, workDir)

	cfg := testConfig(t)
	withArgs(t, "engram", "sync")
	stdout, stderr := captureOutput(t, func() { cmdSync(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, `Exporting memories for project "repo-name"`) {
		t.Fatalf("expected default project message, got: %q", stdout)
	}
	if !strings.Contains(stdout, `Nothing new to sync for project "repo-name"`) {
		t.Fatalf("expected no-data sync message, got: %q", stdout)
	}
}

func TestCmdSyncHonorsProcessProjectOverride(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)
	t.Setenv(project.EnvProjectOverride, "override-project")

	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "override-session", "override-project", "note", "override note", "override content", "project")
	withArgs(t, "engram", "sync")
	stdout, stderr := captureOutput(t, func() { cmdSync(cfg) })
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	if !strings.Contains(stdout, `Exporting memories for project "override-project"`) {
		t.Fatalf("sync did not use process override: %q", stdout)
	}
}

func TestMainExportImportHelp(t *testing.T) {
	for _, tc := range []struct {
		command  string
		trailing bool
		extra    bool
		present  bool
		want     []string
	}{
		{command: "export", want: []string{"Usage: engram export", "--project", "--all"}},
		{command: "export", present: true, want: []string{"Usage: engram export", "--project", "--all"}},
		{command: "export", trailing: true, want: []string{"Usage: engram export", "--project", "--all"}},
		{command: "export", trailing: true, present: true, want: []string{"Usage: engram export", "--project", "--all"}},
		{command: "export", trailing: true, extra: true, want: []string{"Usage: engram export", "--project", "--all"}},
		{command: "export", trailing: true, extra: true, present: true, want: []string{"Usage: engram export", "--project", "--all"}},
		{command: "import", want: []string{"Usage: engram import <file.json>", "Options:", "--help"}},
		{command: "import", present: true, want: []string{"Usage: engram import <file.json>", "Options:", "--help"}},
		{command: "import", trailing: true, want: []string{"Usage: engram import <file.json>", "Options:", "--help"}},
		{command: "import", trailing: true, present: true, want: []string{"Usage: engram import <file.json>", "Options:", "--help"}},
		{command: "import", trailing: true, extra: true, want: []string{"Usage: engram import <file.json>", "Options:", "--help"}},
		{command: "import", trailing: true, extra: true, present: true, want: []string{"Usage: engram import <file.json>", "Options:", "--help"}},
	} {
		name := tc.command + "/absent"
		if tc.present {
			name = tc.command + "/present"
		}
		if tc.trailing {
			name += "/trailing"
		}
		if tc.extra {
			name += "/extra"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			withCwd(t, dir)
			t.Setenv("ENGRAM_DATA_DIR", dir)
			db := filepath.Join(dir, "engram.db")
			if tc.present {
				if err := os.WriteFile(db, []byte("untouched database"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(dir, "backup.json")
			if tc.trailing && tc.present {
				if err := os.WriteFile(file, []byte("untouched file"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			oldUpdate, oldConfig, oldMigration, oldStore, oldExit := checkForUpdates, storeDefaultConfig, migrateOrphanedDatabase, storeNew, exitFunc
			checkForUpdates = func(string) versioncheck.CheckResult {
				calls = append(calls, "update")
				return versioncheck.CheckResult{}
			}
			storeDefaultConfig = func() (store.Config, error) {
				calls = append(calls, "config")
				return store.Config{DataDir: dir}, nil
			}
			migrateOrphanedDatabase = func(string) {
				calls = append(calls, "migration")
			}
			storeNew = func(store.Config) (*store.Store, error) {
				calls = append(calls, "store")
				return nil, errors.New("unexpected store")
			}
			exitFunc = func(code int) {
				calls = append(calls, fmt.Sprintf("exit:%d", code))
			}
			t.Cleanup(func() {
				checkForUpdates, storeDefaultConfig, migrateOrphanedDatabase, storeNew, exitFunc = oldUpdate, oldConfig, oldMigration, oldStore, oldExit
			})
			args := []string{"engram", tc.command, "--help"}
			if tc.trailing {
				args = []string{"engram", tc.command, file, "--help"}
				if tc.extra {
					extra := "--all"
					if tc.command == "import" {
						extra = "extra"
					}
					args = []string{"engram", tc.command, file, extra, "--help"}
				}
			}
			withArgs(t, args...)
			stdout, stderr := captureOutput(t, main)
			if stderr != "" {
				t.Errorf("stderr = %q", stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout %q missing %q", stdout, want)
				}
			}
			if len(calls) != 0 {
				t.Errorf("startup calls = %v, want none", calls)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			wantCount := 0
			if tc.present {
				wantCount = 1
				if tc.trailing {
					wantCount++
				}
			}
			if len(entries) != wantCount {
				t.Errorf("directory entries = %v, want %d", entries, wantCount)
			}
			if tc.present {
				content, err := os.ReadFile(db)
				if err != nil {
					t.Fatalf("read existing database: %v", err)
				}
				if string(content) != "untouched database" {
					t.Errorf("database content = %q, want untouched database", content)
				}
			}
			if tc.trailing {
				content, err := os.ReadFile(file)
				if tc.present {
					if err != nil || string(content) != "untouched file" {
						t.Errorf("file content = %q, error = %v; want untouched file", content, err)
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("absent file read error = %v, want os.ErrNotExist", err)
				}
			}
		})
	}
}

func TestVersionPublicCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the CLI")
	}
	binary := buildCompatibilityBinary(t)
	path, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	const plain = "engram " + compatibilityFixtureVersion + "\n"
	verbose := plain + "Executable: " + path + `
Update using the method that installed this executable:
  Desktop: use the app's Engram updater.
  Homebrew: brew update && brew upgrade engram
  Manual: replace this executable with the matching download from https://github.com/Gentleman-Programming/engram/releases/latest
  Go: go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest
`
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"version"}, plain},
		{[]string{"--version"}, plain},
		{[]string{"-v"}, plain},
		{[]string{"version", "--legacy"}, plain},
		{[]string{"version", "--verbose"}, verbose},
		{[]string{"--version", "--verbose"}, verbose},
		{[]string{"-v", "--verbose"}, verbose},
		{[]string{"VERSION", "--verbose"}, verbose},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got := runCompatibilityBinary(t, binary, nil, tc.args...)
			if got.exit != 0 || got.stderr != "" || got.stdout != tc.want {
				t.Fatalf("exit %d, stderr %q, stdout %q; want success with stdout %q only", got.exit, got.stderr, got.stdout, tc.want)
			}
		})
	}
	for _, args := range [][]string{
		{"version", "--verbose", "--verbose"},
		{"--version", "--verbose", "--bad"},
		{"-v", "extra", "--verbose"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			got := runCompatibilityBinary(t, binary, nil, args...)
			if got.exit != 2 || got.stdout != "" || got.stderr != "Usage: engram version [--verbose]\n" {
				t.Fatalf("expected usage error, got %+v", got)
			}
		})
	}
}

func TestMainVersionAndHelpAliases(t *testing.T) {
	oldVersion := version
	version = "9.9.9-test"
	t.Cleanup(func() { version = oldVersion })

	checks := 0
	oldCheckForUpdates := checkForUpdates
	checkForUpdates = func(string) versioncheck.CheckResult {
		checks++
		return versioncheck.CheckResult{Status: versioncheck.StatusUpToDate}
	}
	t.Cleanup(func() { checkForUpdates = oldCheckForUpdates })

	tests := []struct {
		name      string
		arg       string
		contains  string
		notStderr bool
	}{
		{name: "version", arg: "version", contains: "engram 9.9.9-test", notStderr: true},
		{name: "version short", arg: "-v", contains: "engram 9.9.9-test", notStderr: true},
		{name: "version long", arg: "--version", contains: "engram 9.9.9-test", notStderr: true},
		{name: "help", arg: "help", contains: "Usage:", notStderr: true},
		{name: "help short", arg: "-h", contains: "Commands:", notStderr: true},
		{name: "help long", arg: "--help", contains: "Environment:", notStderr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checks = 0
			withArgs(t, "engram", tc.arg)
			stdout, stderr := captureOutput(t, func() { main() })
			if tc.notStderr && stderr != "" {
				t.Fatalf("expected no stderr, got: %q", stderr)
			}
			if !strings.Contains(stdout, tc.contains) {
				t.Fatalf("stdout %q does not include %q", stdout, tc.contains)
			}
			if checks != 0 {
				t.Fatalf("update checks = %d, want 0", checks)
			}
		})
	}
}

func TestMainPrintsUpdateFailuresAndUpdates(t *testing.T) {
	t.Run("prints check failure", func(t *testing.T) {
		_, stderr := captureOutput(t, func() {
			printUpdateCheckResult(versioncheck.CheckResult{
				Status:  versioncheck.StatusCheckFailed,
				Message: "Could not check for updates: GitHub took too long to respond.",
			})
		})
		if !strings.Contains(stderr, "Could not check for updates") {
			t.Fatalf("stderr = %q", stderr)
		}
	})

	t.Run("prints available update", func(t *testing.T) {
		_, stderr := captureOutput(t, func() {
			printUpdateCheckResult(versioncheck.CheckResult{
				Status:  versioncheck.StatusUpdateAvailable,
				Message: "Update available: 1.10.7 -> 1.10.8",
			})
		})
		if !strings.Contains(stderr, "Update available") {
			t.Fatalf("stderr = %q", stderr)
		}
	})

	t.Run("prints nothing when up to date", func(t *testing.T) {
		_, stderr := captureOutput(t, func() {
			printUpdateCheckResult(versioncheck.CheckResult{Status: versioncheck.StatusUpToDate})
		})
		if stderr != "" {
			t.Fatalf("stderr = %q, want empty", stderr)
		}
	})
}

func TestMainExitPaths(t *testing.T) {
	tests := []struct {
		name            string
		helperCase      string
		expectedOutput  string
		expectedStderr  string
		expectedExitOne bool
	}{
		{name: "no args", helperCase: "no-args", expectedOutput: "Usage:", expectedExitOne: true},
		{name: "unknown command", helperCase: "unknown", expectedOutput: "Usage:", expectedStderr: "unknown command:", expectedExitOne: true},
		{name: "cloud missing subcommand", helperCase: "cloud-missing", expectedOutput: "usage: engram cloud", expectedExitOne: true},
		{name: "cloud unknown subcommand", helperCase: "cloud-unknown", expectedOutput: "supported subcommands", expectedStderr: "unknown cloud command", expectedExitOne: true},
		{name: "cloud enroll missing project", helperCase: "cloud-enroll-missing", expectedOutput: "usage: engram cloud enroll <project>", expectedExitOne: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestMainExitHelper")
			cmd.Env = append(os.Environ(),
				"GO_WANT_HELPER_PROCESS=1",
				"HELPER_CASE="+tc.helperCase,
			)

			out, err := cmd.CombinedOutput()
			if tc.expectedExitOne {
				exitErr, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatalf("expected exit error, got %T (%v)", err, err)
				}
				if exitErr.ExitCode() != 1 {
					t.Fatalf("expected exit code 1, got %d; output=%q", exitErr.ExitCode(), string(out))
				}
			}

			if !strings.Contains(string(out), tc.expectedOutput) {
				t.Fatalf("output missing %q: %q", tc.expectedOutput, string(out))
			}
			if tc.expectedStderr != "" && !strings.Contains(string(out), tc.expectedStderr) {
				t.Fatalf("output missing stderr text %q: %q", tc.expectedStderr, string(out))
			}
		})
	}
}

func TestMainExitHelper(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	switch os.Getenv("HELPER_CASE") {
	case "no-args":
		os.Args = []string{"engram"}
	case "unknown":
		os.Args = []string{"engram", "definitely-unknown-command"}
	case "cloud-missing":
		os.Args = []string{"engram", "cloud"}
	case "cloud-unknown":
		os.Args = []string{"engram", "cloud", "nope"}
	case "cloud-enroll-missing":
		os.Args = []string{"engram", "cloud", "enroll"}
	default:
		os.Args = []string{"engram", "--help"}
	}

	main()
}

func TestCmdSearchLocalMode(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "s-local", "proj-local", "note", "local-result", "local content for search", "project")

	withArgs(t, "engram", "search", "local", "--project", "proj-local")
	stdout, stderr := captureOutput(t, func() { cmdSearch(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Found") && !strings.Contains(stdout, "local-result") {
		t.Fatalf("expected local search results, got: %q", stdout)
	}
}

func TestUsageAdvertisesAllProjectReadSelectors(t *testing.T) {
	stdout, _ := captureOutput(t, func() { printUsage() })
	for _, want := range []string{
		"search <query>     Search memories [--type TYPE] [--project PROJECT|--all]",
		"timeline <obs_id>  Show chronological context around an observation [--before N] [--after N] [--project PROJECT|--all]",
		"stats [--project PROJECT|--all]",
		"export [file] [--project PROJECT|--all]",
		"obsidian-export [--project PROJECT|--all]",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("usage missing %q:\n%s", want, stdout)
		}
	}
}

func TestCmdStatsAndExportProjectScopeSkipGlobalLoads(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "scoped-load", "alpha", "note", "scoped", "scoped content", "project")

	oldStats := storeStats
	oldExport := storeExport
	storeStats = func(*store.Store) (*store.Stats, error) {
		return nil, errors.New("global stats should not run")
	}
	storeExport = func(*store.Store) (*store.ExportData, error) {
		return nil, errors.New("global export should not run")
	}
	t.Cleanup(func() {
		storeStats = oldStats
		storeExport = oldExport
	})

	withArgs(t, "engram", "stats", "--project", "alpha")
	stdout, stderr := captureOutput(t, func() { cmdStats(cfg) })
	if stderr != "" || !strings.Contains(stdout, "Observations: 1") {
		t.Fatalf("project stats must avoid the global loader: stdout=%q stderr=%q", stdout, stderr)
	}

	path := filepath.Join(workDir, "alpha.json")
	withArgs(t, "engram", "export", path, "--project", "alpha")
	_, stderr = captureOutput(t, func() { cmdExport(cfg) })
	if stderr != "" {
		t.Fatalf("project export must avoid the global loader: stderr=%q", stderr)
	}
}

func TestCmdTimelineStatsAndExportRejectInvalidProjectValues(t *testing.T) {
	commands := []struct {
		name string
		args []string
		run  func(store.Config)
	}{
		{name: "timeline", args: []string{"timeline", "1"}, run: cmdTimeline},
		{name: "stats", args: []string{"stats"}, run: cmdStats},
		{name: "export", args: []string{"export", "out.json"}, run: func(cfg store.Config) {
			if _, err := cmdExport(cfg); err != nil {
				fatal(err)
			}
		}},
	}
	values := []struct {
		name string
		args []string
	}{
		{name: "missing", args: []string{"--project"}},
		{name: "blank", args: []string{"--project", " "}},
		{name: "flag", args: []string{"--project", "--all"}},
	}
	for _, command := range commands {
		for _, value := range values {
			t.Run(command.name+"/"+value.name, func(t *testing.T) {
				stubExitWithPanic(t)
				args := append([]string{"engram"}, command.args...)
				args = append(args, value.args...)
				withArgs(t, args...)
				_, stderr, recovered := captureOutputAndRecover(t, func() { command.run(testConfig(t)) })
				if _, ok := recovered.(exitCode); !ok {
					t.Fatalf("expected invalid --project to exit, got %v", recovered)
				}
				if !strings.Contains(stderr, "--project requires a non-empty value") {
					t.Fatalf("invalid --project error = %q", stderr)
				}
			})
		}
	}
}

func TestProjectScopedCLIReadFamiliesUseCurrentAndExplicitAll(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)
	t.Setenv("ENGRAM_PROJECT", "alpha")
	cfg := testConfig(t)
	alphaID := mustSeedObservation(t, cfg, "scope-alpha", "alpha", "note", "alpha scoped", "shared scoped search", "project")
	betaID := mustSeedObservation(t, cfg, "scope-beta", "beta", "note", "beta scoped", "shared scoped search", "project")

	withArgs(t, "engram", "search", "shared", "--limit", "10")
	current, stderr := captureOutput(t, func() { cmdSearch(cfg) })
	if stderr != "" || !strings.Contains(current, "alpha scoped") || strings.Contains(current, "beta scoped") {
		t.Fatalf("current search must be alpha-only: stdout=%q stderr=%q", current, stderr)
	}
	withArgs(t, "engram", "search", "shared", "--all", "--limit", "10")
	all, stderr := captureOutput(t, func() { cmdSearch(cfg) })
	if stderr != "" || !strings.Contains(all, "alpha scoped") || !strings.Contains(all, "beta scoped") {
		t.Fatalf("explicit all search must include both projects: stdout=%q stderr=%q", all, stderr)
	}

	withArgs(t, "engram", "timeline", strconv.FormatInt(betaID, 10))
	stubExitWithPanic(t)
	_, _, recovered := captureOutputAndRecover(t, func() { cmdTimeline(cfg) })
	if recovered == nil {
		t.Fatal("current timeline must reject an observation from another project")
	}
	withArgs(t, "engram", "timeline", strconv.FormatInt(betaID, 10), "--all")
	timeline, stderr := captureOutput(t, func() { cmdTimeline(cfg) })
	if stderr != "" || !strings.Contains(timeline, "beta scoped") {
		t.Fatalf("all timeline must include beta observation: stdout=%q stderr=%q", timeline, stderr)
	}

	withArgs(t, "engram", "stats")
	stats, stderr := captureOutput(t, func() { cmdStats(cfg) })
	if stderr != "" || !strings.Contains(stats, "Observations: 1") || strings.Contains(stats, "beta") {
		t.Fatalf("current stats must be alpha-only: stdout=%q stderr=%q", stats, stderr)
	}
	withArgs(t, "engram", "stats", "--all")
	stats, stderr = captureOutput(t, func() { cmdStats(cfg) })
	if stderr != "" || !strings.Contains(stats, "Observations: 2") || !strings.Contains(stats, "beta") {
		t.Fatalf("all stats must include both projects: stdout=%q stderr=%q", stats, stderr)
	}

	withArgs(t, "engram", "context")
	contextCurrent, stderr := captureOutput(t, func() { cmdContext(cfg) })
	if stderr != "" || !strings.Contains(contextCurrent, "alpha scoped") || strings.Contains(contextCurrent, "beta scoped") {
		t.Fatalf("current context must be alpha-only: stdout=%q stderr=%q", contextCurrent, stderr)
	}
	withArgs(t, "engram", "context", "--project", "beta")
	contextExplicit, stderr := captureOutput(t, func() { cmdContext(cfg) })
	if stderr != "" || !strings.Contains(contextExplicit, "beta scoped") || strings.Contains(contextExplicit, "alpha scoped") {
		t.Fatalf("explicit context must be beta-only: stdout=%q stderr=%q", contextExplicit, stderr)
	}
	withArgs(t, "engram", "context", "beta")
	contextLegacy, stderr := captureOutput(t, func() { cmdContext(cfg) })
	if stderr != "" || !strings.Contains(contextLegacy, "beta scoped") || strings.Contains(contextLegacy, "alpha scoped") {
		t.Fatalf("legacy positional context must remain beta-only: stdout=%q stderr=%q", contextLegacy, stderr)
	}
	withArgs(t, "engram", "context", "--all")
	contextAll, stderr := captureOutput(t, func() { cmdContext(cfg) })
	if stderr != "" || !strings.Contains(contextAll, "alpha scoped") || !strings.Contains(contextAll, "beta scoped") {
		t.Fatalf("all context must include both projects: stdout=%q stderr=%q", contextAll, stderr)
	}

	currentExport := filepath.Join(workDir, "current.json")
	withArgs(t, "engram", "export", currentExport)
	_, stderr = captureOutput(t, func() { cmdExport(cfg) })
	if stderr != "" {
		t.Fatalf("current export stderr: %q", stderr)
	}
	var currentData store.ExportData
	bytes, err := os.ReadFile(currentExport)
	if err != nil || json.Unmarshal(bytes, &currentData) != nil || len(currentData.Observations) != 1 || currentData.Observations[0].ID != alphaID {
		t.Fatalf("current export must contain only alpha observation: err=%v data=%#v", err, currentData)
	}
	allExport := filepath.Join(workDir, "all.json")
	withArgs(t, "engram", "export", allExport, "--all")
	_, stderr = captureOutput(t, func() { cmdExport(cfg) })
	if stderr != "" {
		t.Fatalf("all export stderr: %q", stderr)
	}
	bytes, err = os.ReadFile(allExport)
	var allData store.ExportData
	if err != nil || json.Unmarshal(bytes, &allData) != nil || len(allData.Observations) != 2 {
		t.Fatalf("all export must contain both observations: err=%v data=%#v", err, allData)
	}

	vault := t.TempDir()
	withArgs(t, "engram", "obsidian-export", "--vault", vault)
	_, stderr = captureOutput(t, func() { cmdObsidianExport(cfg) })
	if stderr != "" {
		t.Fatalf("current Obsidian export stderr: %q", stderr)
	}
	if _, err := os.Stat(filepath.Join(vault, "engram", "alpha")); err != nil {
		t.Fatalf("current Obsidian export missing alpha data: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vault, "engram", "beta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current Obsidian export must not write beta data: %v", err)
	}
}

func TestCmdContextRejectsConflictingProjectSelectors(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "context-selectors", "alpha", "note", "alpha", "content", "project")
	stubExitWithPanic(t)

	for _, args := range [][]string{
		{"engram", "context", "alpha", "--project", "alpha"},
		{"engram", "context", "--project", "alpha", "--all"},
		{"engram", "context", "alpha", "beta"},
		{"engram", "context", "--project", "alpha", "--project", "alpha"},
	} {
		withArgs(t, args...)
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdContext(cfg) })
		if recovered == nil || !strings.Contains(stderr, "project selector") {
			t.Fatalf("args %v must reject conflicting selectors: stderr=%q panic=%v", args, stderr, recovered)
		}
	}
}

// ─── Projects command tests ───────────────────────────────────────────────────

func TestProjectsMergeDryRunAndApply(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "merge-session", "acmeapi", "note", "merge-note", "content", "project")
	for _, tc := range []struct {
		mode string
		want string
	}{{"--dry-run", "No changes made"}, {"--apply", "observations 1"}} {
		withArgs(t, "engram", "projects", "merge", "--from", "acmeapi", "--to", "acme-api", tc.mode)
		out, stderr := captureOutput(t, func() { cmdProjects(cfg) })
		if stderr != "" || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: stdout=%q stderr=%q", tc.mode, out, stderr)
		}
		s, err := store.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		source, err := s.PreviewExplicitProjectMerge("acmeapi", "acme-api")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if tc.mode == "--dry-run" && (err != nil || source.ObservationsUpdated != 1) {
			t.Fatalf("dry-run changed source: %+v %v", source, err)
		}
		if tc.mode == "--apply" && err == nil {
			t.Fatalf("apply left source: %+v", source)
		}
	}
}

func TestProjectsMergeRequiresExplicitMode(t *testing.T) {
	cfg := testConfig(t)
	oldExit := exitFunc
	exitFunc = func(code int) { panic("exit") }
	t.Cleanup(func() { exitFunc = oldExit })
	for _, args := range [][]string{
		{"engram", "projects", "merge", "--from", "acmeapi", "--to", "acme-api"},
		{"engram", "projects", "merge", "--from", "acmeapi", "--to", "acme-api", "--dry-run", "--apply"},
		{"engram", "projects", "merge", "--from", "acmeapi", "--to", "acme-api", "--apply", "--apply"},
	} {
		withArgs(t, args...)
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdProjects(cfg) })
		if recovered == nil || !strings.Contains(stderr, "usage:") {
			t.Fatalf("args %v: stderr=%q panic=%v", args, stderr, recovered)
		}
	}
}

func TestProjectsMergeRejectsInvalidPairsWithoutMutation(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"unrelated", "acmeapi", "other-project"},
		{"normalized equal", "acmeapi", "ACMEAPI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			mustSeedObservation(t, cfg, "invalid-session", "acmeapi", "note", "invalid-note", "content", "project")
			oldExit := exitFunc
			exitFunc = func(code int) { panic(exitCode(code)) }
			t.Cleanup(func() { exitFunc = oldExit })
			for _, mode := range []string{"--dry-run", "--apply"} {
				withArgs(t, "engram", "projects", "merge", "--from", tc.from, "--to", tc.to, mode)
				stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdProjects(cfg) })
				canonical, _ := store.NormalizeProject(tc.to)
				want := fmt.Sprintf("engram: source project %q must be a distinct legacy case, separator or Unicode normalization variant of canonical project %q\n", tc.from, canonical)
				if recovered != exitCode(1) || stdout != "" || stderr != want {
					t.Fatalf("%s: stdout=%q stderr=%q exit=%v", mode, stdout, stderr, recovered)
				}
				s, err := store.New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				var count int
				err = s.DB().QueryRow(`SELECT COUNT(*) FROM observations WHERE project = 'acmeapi'`).Scan(&count)
				if closeErr := s.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil || count != 1 {
					t.Fatalf("%s mutated source: count=%d err=%v", mode, count, err)
				}
			}
		})
	}
}

func TestProjectsMergeSyncOnly(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("foo-bar"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ mode, want string }{{"--dry-run", "Sync identity changes: true"}, {"--apply", "Sync identity may also change"}} {
		withArgs(t, "engram", "projects", "merge", "--from", "foo-bar", "--to", "foo_bar", tc.mode)
		out, stderr := captureOutput(t, func() { cmdProjects(cfg) })
		if stderr != "" || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: stdout=%q stderr=%q", tc.mode, out, stderr)
		}
		s, err := store.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		source, err := s.IsProjectEnrolled("foo-bar")
		if err != nil {
			t.Fatal(err)
		}
		target, err := s.IsProjectEnrolled("foo_bar")
		if closeErr := s.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if tc.mode == "--dry-run" && (!source || target) {
			t.Fatalf("dry-run changed enrollment: source=%t target=%t", source, target)
		}
		if tc.mode == "--apply" && (source || !target) {
			t.Fatalf("apply failed enrollment: source=%t target=%t", source, target)
		}
	}
}

func TestProjectsMergeInvalidFlagsDoNotWrite(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"no mode", []string{"--from", "acmeapi", "--to", "acme-api"}},
		{"conflicting modes", []string{"--from", "acmeapi", "--to", "acme-api", "--dry-run", "--apply"}},
		{"unknown", []string{"--from", "acmeapi", "--to", "acme-api", "--aplly"}},
		{"repeated source", []string{"--from", "acmeapi", "--from", "acmeapi", "--to", "acme-api", "--apply"}},
		{"repeated target", []string{"--from", "acmeapi", "--to", "acme-api", "--to", "acme-api", "--apply"}},
		{"repeated mode", []string{"--from", "acmeapi", "--to", "acme-api", "--apply", "--apply"}},
		{"missing from", []string{"--to", "acme-api", "--apply"}},
		{"missing to", []string{"--from", "acmeapi", "--apply"}},
		{"missing value", []string{"--from", "--to", "acme-api", "--apply"}},
		{"empty value", []string{"--from", " ", "--to", "acme-api", "--apply"}},
		{"extra position", []string{"--from", "acmeapi", "--to", "acme-api", "--apply", "extra"}},
		{"equals spelling", []string{"--from=acmeapi", "--to", "acme-api", "--apply"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			mustSeedObservation(t, cfg, "flag-session", "acmeapi", "note", "flag-note", "content", "project")
			oldExit := exitFunc
			exitFunc = func(code int) { panic("exit") }
			t.Cleanup(func() { exitFunc = oldExit })
			withArgs(t, append([]string{"engram", "projects", "merge"}, tc.args...)...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdProjects(cfg) })
			if recovered == nil || !strings.Contains(stderr, "usage:") {
				t.Fatalf("stderr=%q panic=%v", stderr, recovered)
			}
			s, err := store.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			var count int
			err = s.DB().QueryRow(`SELECT COUNT(*) FROM observations WHERE project = 'acmeapi'`).Scan(&count)
			if closeErr := s.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err != nil || count != 1 {
				t.Fatalf("source mutated: count=%d err=%v", count, err)
			}
		})
	}
}

func TestCmdProjectsListEmpty(t *testing.T) {
	cfg := testConfig(t)

	withArgs(t, "engram", "projects", "list")
	stdout, stderr := captureOutput(t, func() { cmdProjectsList(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "No projects found") {
		t.Fatalf("expected empty projects message, got: %q", stdout)
	}
}

func TestCmdProjectsList(t *testing.T) {
	cfg := testConfig(t)

	// Seed observations for two projects
	mustSeedObservation(t, cfg, "s-alpha", "alpha", "note", "alpha-note", "alpha content", "project")
	mustSeedObservation(t, cfg, "s-alpha", "alpha", "bugfix", "alpha-bug", "alpha bug", "project")
	mustSeedObservation(t, cfg, "s-beta", "beta", "decision", "beta-note", "beta content", "project")

	withArgs(t, "engram", "projects", "list")
	stdout, stderr := captureOutput(t, func() { cmdProjectsList(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Projects (2)") {
		t.Fatalf("expected 'Projects (2)', got: %q", stdout)
	}
	if !strings.Contains(stdout, "alpha") || !strings.Contains(stdout, "beta") {
		t.Fatalf("expected project names in output, got: %q", stdout)
	}
	// alpha has 2 observations, beta has 1 — alpha should appear first
	alphaIdx := strings.Index(stdout, "alpha")
	betaIdx := strings.Index(stdout, "beta")
	if alphaIdx > betaIdx {
		t.Fatalf("expected alpha (more obs) before beta, got: %q", stdout)
	}
}

func TestCmdProjectsRoutesSubcommands(t *testing.T) {
	cfg := testConfig(t)

	// "list" subcommand
	withArgs(t, "engram", "projects", "list")
	stdout, _ := captureOutput(t, func() { cmdProjects(cfg) })
	if !strings.Contains(stdout, "No projects found") && !strings.Contains(stdout, "Projects") {
		t.Fatalf("expected projects list output, got: %q", stdout)
	}

	// default (no subcommand) → list
	withArgs(t, "engram", "projects")
	stdout2, _ := captureOutput(t, func() { cmdProjects(cfg) })
	_ = stdout2 // just checking it doesn't crash
}

// seedLegacyNullableSession builds the shape an upgraded database has: a
// sessions table whose project column is still nullable, carrying rows that
// identify no project.
func seedLegacyNullableSession(t *testing.T, cfg store.Config, sessionID string) {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		project TEXT,
		directory TEXT NOT NULL,
		started_at TEXT NOT NULL DEFAULT (datetime('now')),
		ended_at TEXT,
		summary TEXT
	)`); err != nil {
		t.Fatalf("create legacy sessions: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, NULL, ?)`, sessionID, "/tmp"); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
}

// The repair for an unowned session must be reachable in a zero-config install,
// where ENGRAM_HTTP_TOKEN is unset and the HTTP rescue endpoint answers 503.
// This CLI path talks to the store directly and never needs server auth.
func TestCmdProjectsRescueOwnershipWorksWithoutServerToken(t *testing.T) {
	cfg := testConfig(t)
	seedLegacyNullableSession(t, cfg, "legacy-session")
	t.Setenv("ENGRAM_HTTP_TOKEN", "")

	withArgs(t, "engram", "projects", "rescue-ownership", "--project", "target", "--session", "legacy-session")
	stdout, stderr := captureOutput(t, func() { cmdProjects(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "target") {
		t.Fatalf("expected the target project in output, got: %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	sess, err := s.GetSession("legacy-session")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Project != "target" {
		t.Fatalf("session project = %q, want target", sess.Project)
	}
}

// A partial rescue must say exactly what it left behind, not just a counter.
func TestCmdProjectsRescueOwnershipReportsWhatWasLeftBehind(t *testing.T) {
	cfg := testConfig(t)
	seedLegacyNullableSession(t, cfg, "legacy-session")

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := s.DB().Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope) VALUES ('obs-foreign', 'legacy-session', 'note', 'foreign', 'content', 'other', 'project')`,
	); err != nil {
		t.Fatalf("seed foreign-owned observation: %v", err)
	}
	s.Close()

	withArgs(t, "engram", "projects", "rescue-ownership", "--project", "target", "--session", "legacy-session")
	stdout, _ := captureOutput(t, func() { cmdProjects(cfg) })
	if !strings.Contains(stdout, "left behind") {
		t.Fatalf("expected the partial outcome to be named, got: %q", stdout)
	}
	if !strings.Contains(stdout, "legacy-session") {
		t.Fatalf("expected the blocked session to be listed, got: %q", stdout)
	}
}

func TestCmdProjectsRescueOwnershipRequiresScope(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "projects", "rescue-ownership", "--project", "target")
	_, stderr := captureOutput(t, func() { cmdProjects(cfg) })
	if !strings.Contains(stderr, "usage:") {
		t.Fatalf("expected usage on missing scope, got: %q", stderr)
	}
	if !exited {
		t.Fatal("expected a non-zero exit when no records are selected")
	}
}

func TestCmdProjectsConsolidateNoSimilar(t *testing.T) {
	cfg := testConfig(t)

	// Seed a single unique project
	mustSeedObservation(t, cfg, "s-unique", "unique-project", "note", "unique note", "content", "project")

	// Set cwd to a temp dir named "unique-project" with no git
	workDir := filepath.Join(t.TempDir(), "unique-project")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	withCwd(t, workDir)

	// Stub detectProject to return the known canonical
	old := detectProject
	detectProject = func(string) string { return "unique-project" }
	t.Cleanup(func() { detectProject = old })

	withArgs(t, "engram", "projects", "consolidate")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "No similar") {
		t.Fatalf("expected no-similar message, got: %q", stdout)
	}
}

func TestCmdProjectsConsolidateRejectsWeakCandidates(t *testing.T) {
	tests := []struct {
		name      string
		canonical string
		candidate string
	}{
		{name: "shared directory", canonical: "alpha", candidate: "beta"},
		{name: "substring", canonical: "engram", candidate: "engram-memory"},
		{name: "levenshtein", canonical: "engram", candidate: "engramm"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			mustSeedObservation(t, cfg, "s-canonical", tt.canonical, "note", "canonical", "content", "project")
			mustSeedObservation(t, cfg, "s-candidate", tt.candidate, "note", "candidate", "content", "project")

			old := detectProject
			detectProject = func(string) string { return tt.canonical }
			t.Cleanup(func() { detectProject = old })

			withArgs(t, "engram", "projects", "consolidate")
			stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
			if stderr != "" {
				t.Fatalf("expected no stderr, got: %q", stderr)
			}
			if !strings.Contains(stdout, "No similar") {
				t.Fatalf("expected no-candidate message, got: %q", stdout)
			}
		})
	}
}

func TestCmdProjectsConsolidateDryRun(t *testing.T) {
	cfg := testConfig(t)

	// Seed a canonical name and rewrite a second project's records as a legacy case variant.
	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	mustSeedObservation(t, cfg, "s-padded", "padded-source", "note", "padded note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")
	rewriteLegacyProjectName(t, cfg, "padded-source", " ENGRAM ")

	old := detectProject
	detectProject = func(string) string { return "engram" }
	t.Cleanup(func() { detectProject = old })

	oldScan := scanInputLine
	scanInputLine = func(a ...any) (int, error) {
		*a[0].(*string) = "1"
		return 1, nil
	}
	t.Cleanup(func() { scanInputLine = oldScan })

	withArgs(t, "engram", "projects", "consolidate", "--dry-run")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "[dry-run] Would merge 1 project(s)") {
		t.Fatalf("expected selected dry-run plan, got: %q", stdout)
	}
	// Verify no actual merge happened.
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	names, err := s.ListProjectNames()
	if err != nil {
		t.Fatalf("ListProjectNames: %v", err)
	}
	// All three names remain because dry-run performs no merge.
	if len(names) != 3 || !slices.Contains(names, " ENGRAM ") || !slices.Contains(names, "ENGRAM") || !slices.Contains(names, "engram") {
		t.Fatalf("expected legacy and canonical names after dry-run, got: %v", names)
	}
}

func TestCmdProjectsConsolidateDryRunRequiresSelection(t *testing.T) {
	cfg := testConfig(t)

	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")

	oldDetect := detectProject
	detectProject = func(string) string { return "engram" }
	t.Cleanup(func() { detectProject = oldDetect })

	oldScan := scanInputLine
	scanInputLine = func(...any) (int, error) { return 0, io.EOF }
	t.Cleanup(func() { scanInputLine = oldScan })

	exitCode := 0
	oldExit := exitFunc
	exitFunc = func(code int) { exitCode = code }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "projects", "consolidate", "--dry-run")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}
	if !strings.Contains(stderr, "dry-run requires a confirmed selection") {
		t.Fatalf("expected selection error, got: %q", stderr)
	}
	if strings.Contains(stdout, "[dry-run] Would merge") {
		t.Fatalf("dry-run emitted an unselected merge plan: %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	names, err := s.ListProjectNames()
	if err != nil {
		t.Fatalf("ListProjectNames: %v", err)
	}
	if len(names) != 2 || names[0] != "ENGRAM" || names[1] != "engram" {
		t.Fatalf("dry-run without selection mutated projects: %v", names)
	}
}

func TestCmdProjectsConsolidateSingleProject(t *testing.T) {
	cfg := testConfig(t)

	// Seed canonical and normalization-equivalent legacy records.
	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")

	old := detectProject
	detectProject = func(string) string { return "engram" }
	t.Cleanup(func() { detectProject = old })

	// Stub scanInputLine to answer "all"
	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		if ptr, ok := a[0].(*string); ok {
			*ptr = "all"
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, `Merged 1 project(s) into "engram"`) {
		t.Fatalf("expected merge result, got: %q", stdout)
	}

	// Verify the legacy variant was merged into engram.
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	names, err := s.ListProjectNames()
	if err != nil {
		t.Fatalf("ListProjectNames: %v", err)
	}
	if len(names) != 1 || names[0] != "engram" {
		t.Fatalf("expected only 'engram' after merge, got: %v", names)
	}
}

func TestCmdProjectsConsolidateAllDryRun(t *testing.T) {
	cfg := testConfig(t)

	// Seed normalization-equivalent legacy project records.
	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")

	oldScan := scanInputLine
	scanInputLine = func(...any) (int, error) {
		t.Fatal("--all dry-run must not require a selection")
		return 0, nil
	}
	t.Cleanup(func() { scanInputLine = oldScan })

	withArgs(t, "engram", "projects", "consolidate", "--all", "--dry-run")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "dry-run") || !strings.Contains(stdout, "Group") {
		t.Fatalf("expected dry-run group output, got: %q", stdout)
	}
	if !strings.Contains(stdout, `Would merge into "engram"`) {
		t.Fatalf("expected normalized canonical in dry-run output, got: %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	names, err := s.ListProjectNames()
	if err != nil {
		t.Fatalf("ListProjectNames: %v", err)
	}
	if len(names) != 2 || names[0] != "ENGRAM" || names[1] != "engram" {
		t.Fatalf("--all dry-run mutated projects: %v", names)
	}
}

func TestCmdProjectsPrunePathsOnlyDryRun(t *testing.T) {
	cfg := testConfig(t)
	pathProject := `c:\workspace\orphan`
	mustSeedSession(t, cfg, "s-path", pathProject)
	mustSeedSession(t, cfg, "s-ordinary", "ordinary-empty")
	mustSeedObservation(t, cfg, "s-active", "active-project", "note", "active", "content", "project")

	withArgs(t, "engram", "projects", "prune", "--paths-only", "--dry-run")
	stdout, stderr := captureOutput(t, func() { cmdProjectsPrune(cfg) })
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	if !strings.Contains(stdout, pathProject) || strings.Contains(stdout, "ordinary-empty") || strings.Contains(stdout, "active-project") {
		t.Fatalf("paths-only candidates = %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	stats, err := s.ListProjectsWithStats("")
	if err != nil {
		t.Fatalf("ListProjectsWithStats: %v", err)
	}
	if len(stats) != 3 {
		t.Fatalf("dry-run mutated projects: %+v", stats)
	}
}

func TestCmdProjectsPrunePathsOnly(t *testing.T) {
	cfg := testConfig(t)
	forwardSlashProject := "/tmp/orphan"
	backslashProject := `c:\workspace\orphan`
	mustSeedPrompt(t, cfg, "s-forward-slash", forwardSlashProject)
	mustSeedPrompt(t, cfg, "s-backslash", backslashProject)
	mustSeedSession(t, cfg, "s-ordinary", "ordinary-empty")
	mustSeedObservation(t, cfg, "s-active", "active-project", "note", "active", "content", "project")

	oldScan := scanInputLine
	scanInputLine = func(a ...any) (int, error) {
		*a[0].(*string) = "all"
		return 1, nil
	}
	t.Cleanup(func() { scanInputLine = oldScan })

	withArgs(t, "engram", "projects", "prune", "--paths-only")
	stdout, stderr := captureOutput(t, func() { cmdProjectsPrune(cfg) })
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	for _, project := range []string{forwardSlashProject, backslashProject} {
		if !strings.Contains(stdout, project) {
			t.Fatalf("paths-only output missing %q: %q", project, stdout)
		}
	}
	if strings.Contains(stdout, "ordinary-empty") || strings.Contains(stdout, "active-project") {
		t.Fatalf("paths-only output included a retained project: %q", stdout)
	}
	if !strings.Contains(stdout, "Pruned 2 project(s): 2 sessions, 2 prompts removed.") {
		t.Fatalf("prune result = %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	for _, sessionID := range []string{"s-forward-slash", "s-backslash"} {
		if _, err := s.GetSession(sessionID); err == nil {
			t.Fatalf("pruned session %q still exists", sessionID)
		}
	}
	stats, err := s.ListProjectsWithStats("")
	if err != nil {
		t.Fatalf("ListProjectsWithStats: %v", err)
	}
	remaining := make(map[string]store.ProjectStats, len(stats))
	for _, ps := range stats {
		remaining[ps.Name] = ps
	}
	if _, ok := remaining[forwardSlashProject]; ok {
		t.Fatalf("pruned project %q still has data: %+v", forwardSlashProject, remaining[forwardSlashProject])
	}
	if _, ok := remaining[backslashProject]; ok {
		t.Fatalf("pruned project %q still has data: %+v", backslashProject, remaining[backslashProject])
	}
	if ordinary, ok := remaining["ordinary-empty"]; !ok || ordinary.SessionCount != 1 {
		t.Fatalf("ordinary empty project = %+v, want one retained session", ordinary)
	}
	if active, ok := remaining["active-project"]; !ok || active.ObservationCount != 1 || active.SessionCount != 1 {
		t.Fatalf("active project = %+v, want one retained observation and session", active)
	}
}

func TestCmdProjectsPruneWithoutPathsOnlyKeepsOrdinaryBehavior(t *testing.T) {
	cfg := testConfig(t)
	mustSeedSession(t, cfg, "s-path", `c:\workspace\orphan`)
	mustSeedSession(t, cfg, "s-ordinary", "ordinary-empty")

	withArgs(t, "engram", "projects", "prune", "--dry-run")
	stdout, stderr := captureOutput(t, func() { cmdProjectsPrune(cfg) })
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	if !strings.Contains(stdout, `c:\workspace\orphan`) || !strings.Contains(stdout, "ordinary-empty") {
		t.Fatalf("ordinary prune candidates = %q", stdout)
	}
}

func TestCmdProjectsPruneReportsOnlySuccessfulProjects(t *testing.T) {
	cfg := testConfig(t)
	mustSeedSession(t, cfg, "s-success", "success-empty")
	mustSeedSession(t, cfg, "s-failure", "failure-empty")

	oldPrune := storePruneProject
	storePruneProject = func(s *store.Store, project string) (*store.PruneResult, error) {
		if project == "failure-empty" {
			return nil, errors.New("forced failure")
		}
		return oldPrune(s, project)
	}
	t.Cleanup(func() { storePruneProject = oldPrune })
	oldScan := scanInputLine
	scanInputLine = func(a ...any) (int, error) {
		*a[0].(*string) = "all"
		return 1, nil
	}
	t.Cleanup(func() { scanInputLine = oldScan })

	withArgs(t, "engram", "projects", "prune")
	stdout, stderr := captureOutput(t, func() { cmdProjectsPrune(cfg) })
	if !strings.Contains(stderr, `Error pruning "failure-empty": forced failure`) {
		t.Fatalf("stderr = %q", stderr)
	}
	if !strings.Contains(stdout, "Pruned 1 project(s): 1 sessions, 0 prompts removed.") {
		t.Fatalf("stdout = %q", stdout)
	}
}

func TestCmdProjectsConsolidateAllRenameMigratesMergedIdentity(t *testing.T) {
	cfg := testConfig(t)

	// Seed a canonical project and a normalization-equivalent legacy variant.
	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")

	// Answer "rename" first, then provide the new canonical name.
	answers := []string{"rename", "Engram Core"}
	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		answer := ""
		if len(answers) > 0 {
			answer = answers[0]
			answers = answers[1:]
		}
		if ptr, ok := a[0].(*string); ok {
			*ptr = answer
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate", "--all")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Merged") {
		t.Fatalf("expected merge output, got: %q", stdout)
	}
	if !strings.Contains(stdout, `"engram core"`) {
		t.Fatalf("expected rename output mentioning new canonical, got: %q", stdout)
	}

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	names, err := s.ListProjectNames()
	if err != nil {
		t.Fatalf("ListProjectNames: %v", err)
	}
	if len(names) != 1 || names[0] != "engram core" {
		t.Fatalf("expected all records under renamed canonical, got: %v", names)
	}
}

func TestCmdProjectsAllRejectsWeakAndTransitiveGroups(t *testing.T) {
	cfg := testConfig(t)

	// These names form substring and Levenshtein weak edges and all share /tmp.
	mustSeedObservation(t, cfg, "s-client", "client", "note", "client", "content", "project")
	mustSeedObservation(t, cfg, "s-client-api", "client-api", "note", "client api", "content", "project")
	mustSeedObservation(t, cfg, "s-client-apj", "client-apj", "note", "client apj", "content", "project")

	withArgs(t, "engram", "projects", "consolidate", "--all")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "No similar") {
		t.Fatalf("expected no weak-edge group, got: %q", stdout)
	}
}

func TestGroupSimilarProjectsUsesNormalizationEquivalenceAndNormalizedCanonical(t *testing.T) {
	groups := groupSimilarProjects([]store.ProjectStats{
		{Name: "engram", ObservationCount: 1, Directories: []string{"/shared"}},
		{Name: "ENGRAM", ObservationCount: 1, Directories: []string{"/shared"}},
		{Name: "engram-memory", ObservationCount: 100, Directories: []string{"/shared"}},
		{Name: "engram memory", ObservationCount: 100, Directories: []string{"/shared"}},
	})

	if len(groups) != 1 {
		t.Fatalf("expected one normalization-equivalent group, got: %#v", groups)
	}
	if got, want := groups[0].Names, []string{"ENGRAM", "engram"}; !slices.Equal(got, want) {
		t.Fatalf("group names = %v, want %v", got, want)
	}
	if groups[0].Canonical != "engram" {
		t.Fatalf("canonical = %q, want normalized group key %q", groups[0].Canonical, "engram")
	}
}

// projectRecordCounts reports how many observations, sessions and prompts are
// stored under an exact project spelling, so tests can compare the counts the
// CLI printed against the records that actually moved.
func projectRecordCounts(t *testing.T, cfg store.Config, project string) (observations, sessions, prompts int) {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	queries := []struct {
		query string
		dest  *int
	}{
		{`SELECT COUNT(*) FROM observations WHERE project = ? AND deleted_at IS NULL`, &observations},
		{`SELECT COUNT(*) FROM sessions WHERE project = ?`, &sessions},
		{`SELECT COUNT(*) FROM user_prompts WHERE project = ?`, &prompts},
	}
	for _, q := range queries {
		if err := db.QueryRow(q.query, project).Scan(q.dest); err != nil {
			t.Fatalf("count %q rows: %v", project, err)
		}
	}
	return observations, sessions, prompts
}

func TestCmdProjectsConsolidateCaseOnlyVariantReportsMovedRecords(t *testing.T) {
	cfg := testConfig(t)

	// A case-only legacy spelling must actually move its records, and the
	// printed counts must match what moved.
	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	mustSeedPrompt(t, cfg, "s-legacy", "legacy-source")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")

	old := detectProject
	detectProject = func(string) string { return "engram" }
	t.Cleanup(func() { detectProject = old })

	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		if ptr, ok := a[0].(*string); ok {
			*ptr = "all"
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}

	for _, want := range []string{
		`Done! Merged 1 project(s) into "engram"`,
		"Observations: 1",
		"Sessions:     1",
		"Prompts:      1",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected %q in merge report, got: %q", want, stdout)
		}
	}

	// The reported counts must match the records that actually moved.
	if obs, sessions, prompts := projectRecordCounts(t, cfg, "ENGRAM"); obs+sessions+prompts != 0 {
		t.Fatalf("legacy spelling still holds records: obs=%d sessions=%d prompts=%d", obs, sessions, prompts)
	}
	obs, sessions, prompts := projectRecordCounts(t, cfg, "engram")
	if obs != 2 || sessions != 2 || prompts != 1 {
		t.Fatalf("canonical records = obs:%d sessions:%d prompts:%d, want 2/2/1", obs, sessions, prompts)
	}
}

func TestCmdProjectsConsolidateReportsNothingMergedWhenNoRecordsMove(t *testing.T) {
	cfg := testConfig(t)

	// " engram " normalizes to the canonical name, so it is offered as a
	// candidate, but the store fail-closes on it because its trimmed spelling
	// is the canonical name itself. The CLI must not announce completion.
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", " engram ")

	old := detectProject
	detectProject = func(string) string { return "engram" }
	t.Cleanup(func() { detectProject = old })

	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		if ptr, ok := a[0].(*string); ok {
			*ptr = "all"
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if strings.Contains(stdout, "Done!") {
		t.Fatalf("completion reported without moving records: %q", stdout)
	}
	if !strings.Contains(stdout, "Nothing merged") {
		t.Fatalf("expected an honest no-op report, got: %q", stdout)
	}

	// The records must still be reachable under their original spelling.
	if obs, sessions, _ := projectRecordCounts(t, cfg, " engram "); obs != 1 || sessions != 1 {
		t.Fatalf("legacy records lost: obs=%d sessions=%d", obs, sessions)
	}
}

func TestCmdProjectsConsolidateAllCaseOnlyVariantReportsMovedRecords(t *testing.T) {
	cfg := testConfig(t)

	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	mustSeedPrompt(t, cfg, "s-legacy", "legacy-source")
	rewriteLegacyProjectName(t, cfg, "legacy-source", "ENGRAM")

	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		if ptr, ok := a[0].(*string); ok {
			*ptr = "all"
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate", "--all")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Merged: 1 obs, 1 sessions, 1 prompts") {
		t.Fatalf("expected counts matching the moved records, got: %q", stdout)
	}
	if obs, sessions, prompts := projectRecordCounts(t, cfg, "ENGRAM"); obs+sessions+prompts != 0 {
		t.Fatalf("legacy spelling still holds records: obs=%d sessions=%d prompts=%d", obs, sessions, prompts)
	}
	obs, sessions, prompts := projectRecordCounts(t, cfg, "engram")
	if obs != 2 || sessions != 2 || prompts != 1 {
		t.Fatalf("canonical records = obs:%d sessions:%d prompts:%d, want 2/2/1", obs, sessions, prompts)
	}
}

func TestCmdProjectsConsolidateAllReportsNothingMergedWhenNoRecordsMove(t *testing.T) {
	cfg := testConfig(t)

	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-legacy", "legacy-source", "note", "legacy note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "legacy-source", " engram ")

	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		if ptr, ok := a[0].(*string); ok {
			*ptr = "all"
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate", "--all")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if strings.Contains(stdout, "Merged:") {
		t.Fatalf("merge reported without moving records: %q", stdout)
	}
	if !strings.Contains(stdout, "Nothing merged") {
		t.Fatalf("expected an honest no-op report, got: %q", stdout)
	}
	if obs, sessions, _ := projectRecordCounts(t, cfg, " engram "); obs != 1 || sessions != 1 {
		t.Fatalf("legacy records lost: obs=%d sessions=%d", obs, sessions)
	}
}

func TestCmdProjectsConsolidateAllNamesSourcesTheStoreLeftUntouched(t *testing.T) {
	cfg := testConfig(t)

	// "ENGRAM" moves; " engram " is fail-closed by the store because its
	// trimmed spelling is the canonical name. A partial merge must say so.
	mustSeedObservation(t, cfg, "s-eng", "engram", "note", "eng note", "content", "project")
	mustSeedObservation(t, cfg, "s-upper", "upper-source", "note", "upper note", "content", "project")
	mustSeedObservation(t, cfg, "s-padded", "padded-source", "note", "padded note", "content", "project")
	rewriteLegacyProjectName(t, cfg, "upper-source", "ENGRAM")
	rewriteLegacyProjectName(t, cfg, "padded-source", " engram ")

	oldScan := scanInputLine
	t.Cleanup(func() { scanInputLine = oldScan })
	scanInputLine = func(a ...any) (int, error) {
		if ptr, ok := a[0].(*string); ok {
			*ptr = "all"
		}
		return 1, nil
	}

	withArgs(t, "engram", "projects", "consolidate", "--all")
	stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "Merged: 1 obs, 1 sessions, 0 prompts") {
		t.Fatalf("expected counts for the single moved source, got: %q", stdout)
	}
	if !strings.Contains(stdout, "Not merged (no records moved):  engram ") {
		t.Fatalf("expected the untouched source to be named, got: %q", stdout)
	}
	if obs, sessions, _ := projectRecordCounts(t, cfg, " engram "); obs != 1 || sessions != 1 {
		t.Fatalf("untouched source lost records: obs=%d sessions=%d", obs, sessions)
	}
}

func TestCmdProjectsConsolidateLeavesFuzzyMatchesUnmerged(t *testing.T) {
	// Substring and Levenshtein neighbours are not normalization-equivalent, so
	// neither cleanup route may merge them or touch their records.
	tests := []struct {
		name      string
		canonical string
		candidate string
	}{
		{name: "substring", canonical: "engram", candidate: "engram-memory"},
		{name: "levenshtein", canonical: "engram", candidate: "engramm"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, args := range [][]string{
				{"engram", "projects", "consolidate"},
				{"engram", "projects", "consolidate", "--all"},
			} {
				cfg := testConfig(t)
				mustSeedObservation(t, cfg, "s-canonical", tt.canonical, "note", "canonical", "content", "project")
				mustSeedObservation(t, cfg, "s-candidate", tt.candidate, "note", "candidate", "content", "project")

				old := detectProject
				detectProject = func(string) string { return tt.canonical }
				t.Cleanup(func() { detectProject = old })

				oldScan := scanInputLine
				t.Cleanup(func() { scanInputLine = oldScan })
				scanInputLine = func(a ...any) (int, error) {
					if ptr, ok := a[0].(*string); ok {
						*ptr = "all"
					}
					return 1, nil
				}

				withArgs(t, args...)
				stdout, stderr := captureOutput(t, func() { cmdProjectsConsolidate(cfg) })
				if stderr != "" {
					t.Fatalf("%v: expected no stderr, got: %q", args, stderr)
				}
				if !strings.Contains(stdout, "No similar") {
					t.Fatalf("%v: fuzzy candidate offered for merge: %q", args, stdout)
				}
				for _, project := range []string{tt.canonical, tt.candidate} {
					if obs, sessions, _ := projectRecordCounts(t, cfg, project); obs != 1 || sessions != 1 {
						t.Fatalf("%v: %q records changed: obs=%d sessions=%d", args, project, obs, sessions)
					}
				}
			}
		})
	}
}

func TestCmdMCPDetectsProjectFromFlag(t *testing.T) {
	cfg := testConfig(t)

	var capturedCfg mcp.MCPConfig
	oldNew := newMCPServerWithConfig
	t.Cleanup(func() { newMCPServerWithConfig = oldNew })
	newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
		capturedCfg = mcpCfg
		// Return a valid server so serveMCP doesn't panic
		return oldNew(s, mcpCfg, allowlist)
	}

	oldServe := serveMCP
	t.Cleanup(func() { serveMCP = oldServe })
	// Prevent actual stdio serve — return immediately
	serveMCP = func(srv *mcpserver.MCPServer, opts ...mcpserver.StdioOption) error {
		return nil
	}

	withArgs(t, "engram", "mcp", "--project=myproject")
	_, _ = captureOutput(t, func() { cmdMCP(cfg) })

	if capturedCfg.DefaultProject != "myproject" {
		t.Fatalf("DefaultProject = %q; want myproject", capturedCfg.DefaultProject)
	}
}

func TestCmdMCPDetectsProjectFromEnv(t *testing.T) {
	cfg := testConfig(t)

	t.Setenv("ENGRAM_PROJECT", "env-project")

	var capturedCfg mcp.MCPConfig
	oldNew := newMCPServerWithConfig
	t.Cleanup(func() { newMCPServerWithConfig = oldNew })
	newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
		capturedCfg = mcpCfg
		return oldNew(s, mcpCfg, allowlist)
	}

	oldServe := serveMCP
	t.Cleanup(func() { serveMCP = oldServe })
	serveMCP = func(srv *mcpserver.MCPServer, opts ...mcpserver.StdioOption) error {
		return nil
	}

	withArgs(t, "engram", "mcp")
	_, _ = captureOutput(t, func() { cmdMCP(cfg) })

	if capturedCfg.DefaultProject != "env-project" {
		t.Fatalf("DefaultProject = %q; want env-project", capturedCfg.DefaultProject)
	}
}

func TestCmdMCPDetectsProjectFromGit(t *testing.T) {
	cfg := testConfig(t)

	// Stub detectProject to simulate git detection
	old := detectProject
	t.Cleanup(func() { detectProject = old })
	detectProject = func(string) string { return "detected-from-git" }

	var capturedCfg mcp.MCPConfig
	oldNew := newMCPServerWithConfig
	t.Cleanup(func() { newMCPServerWithConfig = oldNew })
	newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
		capturedCfg = mcpCfg
		return oldNew(s, mcpCfg, allowlist)
	}

	oldServe := serveMCP
	t.Cleanup(func() { serveMCP = oldServe })
	serveMCP = func(srv *mcpserver.MCPServer, opts ...mcpserver.StdioOption) error {
		return nil
	}

	withArgs(t, "engram", "mcp")
	_, _ = captureOutput(t, func() { cmdMCP(cfg) })

	if capturedCfg.DefaultProject != "" {
		t.Fatalf("DefaultProject = %q; want empty without flag/env", capturedCfg.DefaultProject)
	}
}

func TestCmdMCPServesBeforeDeferredEnrolledProjectRepair(t *testing.T) {
	cfg := testConfig(t)
	seed, err := store.New(cfg)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := seed.CreateSession("legacy-session", "legacy-project", t.TempDir()); err != nil {
		_ = seed.Close()
		t.Fatalf("seed session: %v", err)
	}
	if err := seed.EnrollProject("legacy-project"); err != nil {
		_ = seed.Close()
		t.Fatalf("enroll project: %v", err)
	}
	if _, err := seed.DB().Exec(`DELETE FROM sync_mutations WHERE project = ?`, "legacy-project"); err != nil {
		_ = seed.Close()
		t.Fatalf("remove journal entries: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	oldStoreNew := storeNew
	oldNewMCPServerWithConfig := newMCPServerWithConfig
	oldServeMCP := serveMCP
	t.Cleanup(func() {
		storeNew = oldStoreNew
		newMCPServerWithConfig = oldNewMCPServerWithConfig
		serveMCP = oldServeMCP
	})
	storeNew = store.New

	var mcpStore *store.Store
	newMCPServerWithConfig = func(s *store.Store, mcpCfg mcp.MCPConfig, allowlist map[string]bool) *mcpserver.MCPServer {
		mcpStore = s
		return oldNewMCPServerWithConfig(s, mcpCfg, allowlist)
	}
	serveMCP = func(_ *mcpserver.MCPServer, _ ...mcpserver.StdioOption) error {
		if mcpStore == nil {
			return errors.New("MCP server did not receive a store")
		}
		var mutations int
		if err := mcpStore.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ?`, "legacy-project").Scan(&mutations); err != nil {
			return fmt.Errorf("count journal entries at MCP readiness: %w", err)
		}
		if mutations != 0 {
			return fmt.Errorf("MCP readiness ran deferred repair: got %d mutations", mutations)
		}
		return nil
	}

	withArgs(t, "engram", "mcp")
	_, stderr := captureOutput(t, func() { cmdMCP(cfg) })
	if stderr != "" {
		t.Fatalf("MCP startup stderr = %q", stderr)
	}
}

func TestCmdSyncUsesFullProjectDetection(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)

	cfg := testConfig(t)

	// Stub full detection so sync preserves fail-closed automatic Git detection.
	old := detectProjectFull
	t.Cleanup(func() { detectProjectFull = old })
	detectProjectFull = func(dir string, _ project.DetectionOptions) project.DetectionResult {
		return project.DetectionResult{Project: "git-detected-project", Source: project.SourceGitRemote, Path: dir}
	}

	withArgs(t, "engram", "sync")
	stdout, stderr := captureOutput(t, func() { cmdSync(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "git-detected-project") {
		t.Fatalf("expected full detection result in output, got: %q", stdout)
	}
}

func TestCmdSyncFailsClosedWhenFullProjectDetectionFails(t *testing.T) {
	workDir := t.TempDir()
	withCwd(t, workDir)
	t.Setenv("ENGRAM_PROJECT", "")
	stubExitWithPanic(t)

	oldDetectProjectFull := detectProjectFull
	oldSyncExport := syncExport
	t.Cleanup(func() {
		detectProjectFull = oldDetectProjectFull
		syncExport = oldSyncExport
	})

	for _, tt := range []struct {
		name   string
		detect project.DetectionResult
		want   error
	}{
		{
			name:   "repository binding unavailable",
			detect: project.DetectionResult{Source: project.SourceGitRoot, Path: workDir, Error: fmt.Errorf("%w: test binding failure", project.ErrRepositoryBinding)},
			want:   project.ErrRepositoryBinding,
		},
		{
			name:   "invalid project config",
			detect: project.DetectionResult{Source: project.SourceConfig, Path: workDir, Error: fmt.Errorf("%w: test config failure", project.ErrInvalidConfig)},
			want:   project.ErrInvalidConfig,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			detectProjectFull = func(string, project.DetectionOptions) project.DetectionResult { return tt.detect }
			exportCalled := false
			syncExport = func(*engramsync.Syncer, string, string) (*engramsync.SyncResult, error) {
				exportCalled = true
				return nil, errors.New("syncExport must not run after project detection failure")
			}

			withArgs(t, "engram", "sync")
			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSync(testConfig(t)) })
			if _, ok := recovered.(exitCode); !ok {
				t.Fatalf("cmdSync recovery = %v, want exit code", recovered)
			}
			if !strings.Contains(stderr, tt.want.Error()) {
				t.Fatalf("stderr %q does not contain detection error %q", stderr, tt.want)
			}
			if exportCalled {
				t.Fatal("cmdSync invoked syncExport after project detection failed")
			}
			if strings.Contains(stdout, "Exporting memories") {
				t.Fatalf("cmdSync emitted export output after project detection failed: %q", stdout)
			}
		})
	}
}

// ─── obsidian-export command tests ───────────────────────────────────────────

// TestObsidianExportMissingVault verifies that omitting --vault exits with code 1
// and prints an error message to stderr (REQ-EXPORT-01: missing --vault scenario).
func TestObsidianExportMissingVault(t *testing.T) {
	cfg := testConfig(t)

	var exitCode int
	oldExit := exitFunc
	t.Cleanup(func() { exitFunc = oldExit })
	exitFunc = func(code int) { exitCode = code; panic("exit") }

	withArgs(t, "engram", "obsidian-export", "--project", "eng")

	// Capture stderr before the panic unwinds by closing pipes inside captureOutput.
	// We use a wrapper that recovers from the exitFunc panic and then still closes
	// the write-end pipes so ReadAll can drain them.
	oldOut := os.Stdout
	oldErr := os.Stderr
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	os.Stdout = outW
	os.Stderr = errW

	func() {
		defer func() {
			recover() //nolint:errcheck
		}()
		cmdObsidianExport(cfg)
	}()

	_ = outW.Close()
	_ = errW.Close()
	os.Stdout = oldOut
	os.Stderr = oldErr

	errBytes, _ := io.ReadAll(errR)
	_, _ = io.ReadAll(outR)
	stderr := string(errBytes)

	if exitCode != 1 {
		t.Fatalf("expected exit code 1, got %d", exitCode)
	}
	if !strings.Contains(stderr, "--vault") {
		t.Fatalf("expected '--vault' in stderr, got: %q", stderr)
	}
}

// TestObsidianExportCallsInjectedExporter verifies that when --vault is provided,
// the injected newObsidianExporter is called with the correct config
// (REQ-EXPORT-01: happy path with supported flags).
func TestObsidianExportCallsInjectedExporter(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()
	mustSeedObservation(t, cfg, "obsidian-eng", "eng", "note", "Known project", "content", "project")

	// Track the ExportConfig passed to the injected constructor
	var capturedCfg obsidian.ExportConfig
	exporterCalled := false

	oldNew := newObsidianExporter
	t.Cleanup(func() { newObsidianExporter = oldNew })
	newObsidianExporter = func(s obsidian.StoreReader, c obsidian.ExportConfig) *obsidian.Exporter {
		capturedCfg = c
		exporterCalled = true
		return obsidian.NewExporter(s, c)
	}

	withArgs(t, "engram", "obsidian-export",
		"--vault", vaultDir,
		"--project", "eng",
		"--since", "2026-01-01",
	)

	_, _ = captureOutput(t, func() { cmdObsidianExport(cfg) })

	if !exporterCalled {
		t.Fatalf("expected newObsidianExporter to be called")
	}
	if capturedCfg.VaultPath != vaultDir {
		t.Fatalf("expected VaultPath=%q, got %q", vaultDir, capturedCfg.VaultPath)
	}
	if capturedCfg.Project != "eng" {
		t.Fatalf("expected Project=%q, got %q", "eng", capturedCfg.Project)
	}
	if capturedCfg.Limit != 0 {
		t.Fatalf("expected unlimited export (Limit=0), got %d", capturedCfg.Limit)
	}
	if capturedCfg.Since.IsZero() {
		t.Fatalf("expected Since to be set from --since 2026-01-01, got zero")
	}
}

func TestObsidianExportReportErrorsExitNonzero(t *testing.T) {
	t.Run("completed export with a write error reports counts and exits nonzero", func(t *testing.T) {
		cfg := testConfig(t)
		vault := t.TempDir()
		id := mustSeedObservation(t, cfg, "obsidian-write-error", "obsidian-errors", "bugfix", "Blocked export", "content", "project")
		blockedPath := filepath.Join(vault, "engram", "obsidian-errors", "bugfix", fmt.Sprintf("blocked-export-%d.md", id))
		if err := os.MkdirAll(blockedPath, 0755); err != nil {
			t.Fatalf("setup blocked output directory: %v", err)
		}

		withArgs(t, "engram", "obsidian-export", "--vault", vault, "--project", "obsidian-errors")
		stdout, stderr, exitCode := captureExitPanic(t, func() { cmdObsidianExport(cfg) })

		if exitCode != 1 {
			t.Fatalf("exit code = %d, want 1", exitCode)
		}
		for _, line := range []string{"Created: 0", "Updated: 0", "Deleted: 0", "Skipped: 0", "Hubs:    0"} {
			if !strings.Contains(stdout, line) {
				t.Fatalf("stdout missing %q: %q", line, stdout)
			}
		}
		if !strings.Contains(stderr, "Errors: 1") || !strings.Contains(stderr, "write") {
			t.Fatalf("stderr = %q, want one write error", stderr)
		}
	})

	t.Run("successful export keeps zero exit status and empty stderr", func(t *testing.T) {
		cfg := testConfig(t)
		vault := t.TempDir()
		mustSeedObservation(t, cfg, "obsidian-success", "obsidian-success", "bugfix", "Successful export", "content", "project")

		withArgs(t, "engram", "obsidian-export", "--vault", vault, "--project", "obsidian-success")
		stdout, stderr, exitCode := captureExitPanic(t, func() { cmdObsidianExport(cfg) })

		if exitCode != 0 {
			t.Fatalf("exit code = %d, want 0", exitCode)
		}
		if stderr != "" {
			t.Fatalf("stderr = %q, want empty", stderr)
		}
		if !strings.Contains(stdout, "Created: 1") || !strings.Contains(stdout, "Hubs:    1") {
			t.Fatalf("stdout = %q, want successful report counts", stdout)
		}
	})
}

// TestObsidianExportMinimalFlags verifies that --vault uses the current project.
func TestObsidianExportMinimalFlags(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()
	mustSeedObservation(t, cfg, "obsidian-default", "default-project", "note", "Known project", "content", "project")
	t.Setenv("ENGRAM_PROJECT", "default-project")

	var capturedCfg obsidian.ExportConfig
	oldNew := newObsidianExporter
	t.Cleanup(func() { newObsidianExporter = oldNew })
	newObsidianExporter = func(s obsidian.StoreReader, c obsidian.ExportConfig) *obsidian.Exporter {
		capturedCfg = c
		return obsidian.NewExporter(s, c)
	}

	withArgs(t, "engram", "obsidian-export", "--vault", vaultDir)

	_, _ = captureOutput(t, func() { cmdObsidianExport(cfg) })

	if capturedCfg.VaultPath != vaultDir {
		t.Fatalf("expected VaultPath=%q, got %q", vaultDir, capturedCfg.VaultPath)
	}
	if capturedCfg.Project != "default-project" {
		t.Fatalf("expected current project, got %q", capturedCfg.Project)
	}
	if capturedCfg.Limit != 0 {
		t.Fatalf("expected Limit=0, got %d", capturedCfg.Limit)
	}
	if !capturedCfg.Since.IsZero() {
		t.Fatalf("expected Since=zero, got %v", capturedCfg.Since)
	}
}

// TestObsidianExportInHelpText verifies that "obsidian-export" appears in printUsage output.
func TestObsidianExportInHelpText(t *testing.T) {
	stdout, _ := captureOutput(t, func() { printUsage() })
	if !strings.Contains(stdout, "obsidian-export") {
		t.Fatalf("expected 'obsidian-export' in help text, got: %q", stdout)
	}
}

// TestDoctorHelpNamesRepairSubcommand guards the top-level help against the
// #1940 gap: `doctor` itself is read-only, but `engram doctor repair --apply`
// writes, and a help line that lists only the flags of the base command hides a
// mutating subcommand behind a "read-only" description.
func TestDoctorHelpNamesRepairSubcommand(t *testing.T) {
	stdout, _ := captureOutput(t, func() { printUsage() })

	lines := strings.Split(stdout, "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "  doctor ") {
			start = i
			break
		}
	}
	if start == -1 {
		t.Fatalf("expected a 'doctor' line in help text, got: %q", stdout)
	}

	// Continuation lines of an entry are indented to the description column;
	// the next entry starts at the two-space command column and ends the block.
	var block strings.Builder
	block.WriteString(lines[start] + "\n")
	for _, line := range lines[start+1:] {
		if !strings.HasPrefix(line, "                     ") {
			break
		}
		block.WriteString(line + "\n")
	}

	blockText := block.String()
	for _, want := range []string{
		"Run read-only operational diagnostics [--json] [--project P] [--check CODE]",
		"repair --project P --check CODE (--plan|--dry-run|--apply)",
		"repair mutates state: only --apply writes.",
	} {
		if !strings.Contains(blockText, want) {
			t.Fatalf("expected doctor help block to mention %q, got: %q", want, blockText)
		}
	}
	if strings.Contains(blockText, "default --dry-run") ||
		strings.Contains(blockText, "default: --dry-run") {
		t.Fatalf("doctor help must not advertise a default mode for all repair checks: %q", blockText)
	}
}

// ─── obsidian-export Phase 4 tests (graph-config, watch, interval) ───────────

// captureExitPanic is a helper that runs fn inside a panic-recovering wrapper,
// captures stdout/stderr via os.Pipe, and returns the exit code (via exitFunc stub).
func captureExitPanic(t *testing.T, fn func()) (stdout, stderr string, exitCode int) {
	t.Helper()

	oldExit := exitFunc
	t.Cleanup(func() { exitFunc = oldExit })
	exitFunc = func(code int) { exitCode = code; panic("exit") }

	oldOut := os.Stdout
	oldErr := os.Stderr
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	os.Stdout = outW
	os.Stderr = errW

	func() {
		defer func() { recover() }() //nolint:errcheck
		fn()
	}()

	_ = outW.Close()
	_ = errW.Close()
	os.Stdout = oldOut
	os.Stderr = oldErr

	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	return string(outBytes), string(errBytes), exitCode
}

// TestObsidianExportGraphConfigInvalid verifies that --graph-config with an
// invalid value exits 1 and prints an error to stderr. (REQ-GRAPH-01)
func TestObsidianExportGraphConfigInvalid(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	withArgs(t, "engram", "obsidian-export",
		"--vault", vaultDir,
		"--graph-config", "bananas",
	)

	_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })

	if code != 1 {
		t.Fatalf("expected exit code 1, got %d", code)
	}
	if !strings.Contains(stderr, "graph-config") {
		t.Fatalf("expected 'graph-config' in stderr, got: %q", stderr)
	}
}

// TestObsidianExportRejectsInvalidOrgValue mirrors
// TestCmdSearchRejectsInvalidOrgValue for `engram obsidian-export --org`.
func TestObsidianExportRejectsInvalidOrgValue(t *testing.T) {
	t.Run("--org at end of args errors", func(t *testing.T) {
		cfg := testConfig(t)
		vaultDir := t.TempDir()
		withArgs(t, "engram", "obsidian-export", "--vault", vaultDir, "--org")
		_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })
		if code != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", code, stderr)
		}
	})

	t.Run("--org followed by another flag errors", func(t *testing.T) {
		cfg := testConfig(t)
		vaultDir := t.TempDir()
		withArgs(t, "engram", "obsidian-export", "--vault", vaultDir, "--org", "--all")
		_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })
		if code != 1 || !strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want exit 1 and a clear --org error", code, stderr)
		}
	})

	t.Run("--org with a real value still works", func(t *testing.T) {
		cfg := testConfig(t)
		vaultDir := t.TempDir()
		mustSeedObservation(t, cfg, "obsidian-org-flag", "obsidian-org-flag", "bugfix", "Org flag export", "content", "project")
		withArgs(t, "engram", "obsidian-export", "--vault", vaultDir, "--project", "obsidian-org-flag", "--org", "acme-corp")
		_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })
		if code != 0 || strings.Contains(stderr, "--org requires a value") {
			t.Fatalf("exitCode=%d stderr=%q, want a normal export run", code, stderr)
		}
	})
}

// TestObsidianExportGraphConfigDefaultsToPreserve verifies that when --graph-config
// is not set, the exporter is called with GraphConfigPreserve. (REQ-GRAPH-01)
func TestObsidianExportGraphConfigDefaultsToPreserve(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	var capturedCfg obsidian.ExportConfig
	oldNew := newObsidianExporter
	t.Cleanup(func() { newObsidianExporter = oldNew })
	newObsidianExporter = func(s obsidian.StoreReader, c obsidian.ExportConfig) *obsidian.Exporter {
		capturedCfg = c
		return obsidian.NewExporter(s, c)
	}

	withArgs(t, "engram", "obsidian-export", "--vault", vaultDir)

	_, _ = captureOutput(t, func() { cmdObsidianExport(cfg) })

	if capturedCfg.GraphConfig != obsidian.GraphConfigPreserve {
		t.Fatalf("expected GraphConfig=%q (preserve), got %q", obsidian.GraphConfigPreserve, capturedCfg.GraphConfig)
	}
}

// TestObsidianExportWatchRequiresInterval verifies that --watch alone uses
// the default 10m interval and does NOT exit with an error. (REQ-WATCH-02)
func TestObsidianExportWatchRequiresInterval(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	// Inject a fake watcher that records the call and returns immediately.
	var watcherCalled bool
	var capturedInterval time.Duration
	oldWatcher := newObsidianWatcher
	t.Cleanup(func() { newObsidianWatcher = oldWatcher })
	newObsidianWatcher = func(wc obsidian.WatcherConfig) *obsidian.Watcher {
		watcherCalled = true
		capturedInterval = wc.Interval
		return nil // nil signals the CLI to skip watcher.Run()
	}

	withArgs(t, "engram", "obsidian-export", "--vault", vaultDir, "--watch")

	// --watch with nil watcher should not panic and should not exit 1
	var exitCode int
	oldExit := exitFunc
	t.Cleanup(func() { exitFunc = oldExit })
	exitFunc = func(code int) { exitCode = code; panic("exit") }

	func() {
		defer func() { recover() }() //nolint:errcheck
		_, _ = captureOutput(t, func() { cmdObsidianExport(cfg) })
	}()

	// Exit code should be 0 (clean exit after watcher returns nil)
	if exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", exitCode)
	}
	if !watcherCalled {
		t.Fatalf("expected newObsidianWatcher to be called")
	}
	if capturedInterval != 10*time.Minute {
		t.Fatalf("expected default interval 10m, got %v", capturedInterval)
	}
}

// TestObsidianExportIntervalWithoutWatchErrors verifies that --interval without
// --watch exits 1. (REQ-WATCH-07)
func TestObsidianExportIntervalWithoutWatchErrors(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	withArgs(t, "engram", "obsidian-export",
		"--vault", vaultDir,
		"--interval", "5m",
	)

	_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })

	if code != 1 {
		t.Fatalf("expected exit code 1, got %d", code)
	}
	if !strings.Contains(stderr, "--interval") && !strings.Contains(stderr, "watch") {
		t.Fatalf("expected '--interval' or 'watch' in stderr, got: %q", stderr)
	}
}

// TestObsidianExportIntervalBelowMinimumErrors verifies that --watch --interval 30s
// exits 1 because the interval is below the 1-minute minimum. (REQ-WATCH-07)
func TestObsidianExportIntervalBelowMinimumErrors(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	withArgs(t, "engram", "obsidian-export",
		"--vault", vaultDir,
		"--watch",
		"--interval", "30s",
	)

	_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })

	if code != 1 {
		t.Fatalf("expected exit code 1, got %d", code)
	}
	if !strings.Contains(stderr, "1m") && !strings.Contains(stderr, "minimum") {
		t.Fatalf("expected minimum interval message in stderr, got: %q", stderr)
	}
}

// TestObsidianExportIntervalUnparseableErrors verifies that --watch --interval banana
// exits 1 with a parse error. (REQ-WATCH-07)
func TestObsidianExportIntervalUnparseableErrors(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	withArgs(t, "engram", "obsidian-export",
		"--vault", vaultDir,
		"--watch",
		"--interval", "banana",
	)

	_, stderr, code := captureExitPanic(t, func() { cmdObsidianExport(cfg) })

	if code != 1 {
		t.Fatalf("expected exit code 1, got %d", code)
	}
	if !strings.Contains(stderr, "interval") {
		t.Fatalf("expected 'interval' in stderr, got: %q", stderr)
	}
}

// TestObsidianExportWatchModeCallsInjectedWatcher verifies that with --watch,
// the injected newObsidianWatcher is called with the correct WatcherConfig.
// Uses a fake that records the call. (REQ-WATCH-01)
func TestObsidianExportWatchModeCallsInjectedWatcher(t *testing.T) {
	cfg := testConfig(t)
	vaultDir := t.TempDir()

	var watcherCfg obsidian.WatcherConfig
	watcherCalled := false
	oldWatcher := newObsidianWatcher
	t.Cleanup(func() { newObsidianWatcher = oldWatcher })
	newObsidianWatcher = func(wc obsidian.WatcherConfig) *obsidian.Watcher {
		watcherCalled = true
		watcherCfg = wc
		return nil // nil means Run() is skipped; clean exit
	}

	withArgs(t, "engram", "obsidian-export",
		"--vault", vaultDir,
		"--watch",
		"--interval", "2m",
	)

	var exitCode int
	oldExit := exitFunc
	t.Cleanup(func() { exitFunc = oldExit })
	exitFunc = func(code int) { exitCode = code; panic("exit") }

	func() {
		defer func() { recover() }() //nolint:errcheck
		_, _ = captureOutput(t, func() { cmdObsidianExport(cfg) })
	}()

	if exitCode != 0 {
		t.Fatalf("expected clean exit (0), got %d", exitCode)
	}
	if !watcherCalled {
		t.Fatalf("expected newObsidianWatcher to be called")
	}
	if watcherCfg.Interval != 2*time.Minute {
		t.Fatalf("expected interval 2m, got %v", watcherCfg.Interval)
	}
	if watcherCfg.Exporter == nil {
		t.Fatalf("expected non-nil Exporter in WatcherConfig")
	}
	if watcherCfg.Logf == nil {
		t.Fatalf("expected non-nil Logf in WatcherConfig")
	}
}

// ─── Delete command tests ─────────────────────────────────────────────────────

func TestCmdDeleteSoftDeleteSuccess(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedObservation(t, cfg, "s-del", "proj-del", "decision", "to-delete", "delete me", "project")

	withArgs(t, "engram", "delete", strconv.FormatInt(id, 10))
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation, got: %q", stdout)
	}
	if !strings.Contains(stdout, strconv.FormatInt(id, 10)) {
		t.Fatalf("expected id in output, got: %q", stdout)
	}
}

func TestCmdDeleteHardDeleteSuccess(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedObservation(t, cfg, "s-del2", "proj-del2", "decision", "hard-delete", "hard delete me", "project")

	withArgs(t, "engram", "delete", strconv.FormatInt(id, 10), "--hard")
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation, got: %q", stdout)
	}
	if !strings.Contains(stdout, strconv.FormatInt(id, 10)) {
		t.Fatalf("expected id in output, got: %q", stdout)
	}
}

func TestCmdDeleteNonExistentID(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "999999")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })

	if !exited {
		t.Fatalf("expected exitFunc to be called for non-existent observation")
	}
	if !strings.Contains(stderr, "not found") && !strings.Contains(stderr, "observation") {
		t.Fatalf("expected not-found error in stderr, got: %q", stderr)
	}
}

func TestCmdDeleteMissingIDArg(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })

	if !exited {
		t.Fatalf("expected exitFunc to be called when no ID arg provided")
	}
	if !strings.Contains(stderr, "usage") {
		t.Fatalf("expected usage message in stderr, got: %q", stderr)
	}
}

func TestCmdDeleteInvalidIDArg(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "not-a-number")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })

	if !exited {
		t.Fatalf("expected exitFunc to be called for invalid id")
	}
	if !strings.Contains(stderr, "invalid") {
		t.Fatalf("expected invalid id error in stderr, got: %q", stderr)
	}
}

func TestCmdDeleteInUsage(t *testing.T) {
	stdout, _ := captureOutput(t, func() { printUsage() })
	if !strings.Contains(stdout, "delete") {
		t.Fatalf("expected 'delete' in usage output, got: %q", stdout)
	}
}

// ─── delete session sub-command tests ─────────────────────────────────────────

func mustSeedSession(t *testing.T, cfg store.Config, sessionID, project string) {
	t.Helper()
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	if err := s.CreateSession(sessionID, project, "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
}

func mustSeedPrompt(t *testing.T, cfg store.Config, sessionID, project string) int64 {
	t.Helper()
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	if err := s.CreateSession(sessionID, project, "/tmp"); err != nil {
		// ignore if already exists
		_ = err
	}
	id, err := s.AddPrompt(store.AddPromptParams{SessionID: sessionID, Content: "test prompt", Project: project})
	if err != nil {
		t.Fatalf("AddPrompt: %v", err)
	}
	return id
}

func TestCmdDeleteSessionSuccess(t *testing.T) {
	cfg := testConfig(t)
	mustSeedSession(t, cfg, "sess-to-delete", "proj-del-sess")

	withArgs(t, "engram", "delete", "session", "sess-to-delete")
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation in stdout, got: %q", stdout)
	}
}

func TestCmdDeleteSessionNotFound(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "session", "no-such-session")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called for not-found session")
	}
	if !strings.Contains(stderr, "not found") && !strings.Contains(stderr, "session") {
		t.Fatalf("expected not-found error in stderr, got: %q", stderr)
	}
}

func TestCmdDeleteSessionMissingID(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "session")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called when session id is missing")
	}
	if !strings.Contains(stderr, "usage") {
		t.Fatalf("expected usage message in stderr, got: %q", stderr)
	}
}

// ─── delete prompt sub-command tests ──────────────────────────────────────────

func TestCmdDeletePromptSuccess(t *testing.T) {
	cfg := testConfig(t)
	promptID := mustSeedPrompt(t, cfg, "sess-prompt-del", "proj-del-prompt")

	withArgs(t, "engram", "delete", "prompt", strconv.FormatInt(promptID, 10))
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation in stdout, got: %q", stdout)
	}
}

func TestCmdDeletePromptNotFound(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "prompt", "999999")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called for not-found prompt")
	}
	if !strings.Contains(stderr, "not found") && !strings.Contains(stderr, "prompt") {
		t.Fatalf("expected not-found error in stderr, got: %q", stderr)
	}
}

func TestCmdDeletePromptMissingID(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "prompt")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called when prompt id is missing")
	}
	if !strings.Contains(stderr, "usage") {
		t.Fatalf("expected usage message in stderr, got: %q", stderr)
	}
}

func TestCmdDeletePromptInvalidID(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "prompt", "not-a-number")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called for invalid prompt id")
	}
	if !strings.Contains(stderr, "invalid") {
		t.Fatalf("expected invalid id error in stderr, got: %q", stderr)
	}
}

// ─── delete project sub-command tests ─────────────────────────────────────────

func TestCmdDeleteProjectSuccess(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "sess-proj-del", "proj-cascade", "decision", "title", "content", "project")

	withArgs(t, "engram", "delete", "project", "proj-cascade", "--hard")
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation in stdout, got: %q", stdout)
	}
}

func TestCmdDeleteProjectSoftDefault(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "sess-proj-soft", "proj-soft", "decision", "title", "content", "project")

	withArgs(t, "engram", "delete", "project", "proj-soft")
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr (soft), got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation in stdout, got: %q", stdout)
	}
}

func TestCmdDeleteProjectNotFound(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "project", "no-such-project-xyz")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called for not-found project")
	}
	if !strings.Contains(stderr, "not found") && !strings.Contains(stderr, "project") {
		t.Fatalf("expected not-found error in stderr, got: %q", stderr)
	}
}

func TestCmdDeleteProjectMissingName(t *testing.T) {
	cfg := testConfig(t)

	exited := false
	oldExit := exitFunc
	exitFunc = func(code int) { exited = true }
	t.Cleanup(func() { exitFunc = oldExit })

	withArgs(t, "engram", "delete", "project")
	_, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if !exited {
		t.Fatal("expected exitFunc to be called when project name is missing")
	}
	if !strings.Contains(stderr, "usage") {
		t.Fatalf("expected usage message in stderr, got: %q", stderr)
	}
}

// ─── backward-compat: delete <obs_id> still works ─────────────────────────────

func TestCmdDeleteObservationBackwardCompat(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedObservation(t, cfg, "s-compat", "proj-compat", "decision", "compat-title", "compat-content", "project")

	withArgs(t, "engram", "delete", strconv.FormatInt(id, 10))
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got: %q", stderr)
	}
	if !strings.Contains(stdout, "deleted") {
		t.Fatalf("expected deletion confirmation, got: %q", stdout)
	}
}

// ─── usage shows new sub-commands ─────────────────────────────────────────────

func TestCmdDeleteSubCommandsInUsage(t *testing.T) {
	stdout, _ := captureOutput(t, func() { printUsage() })
	for _, want := range []string{"delete session", "delete prompt", "delete project"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("expected %q in usage output, got:\n%s", want, stdout)
		}
	}
}
