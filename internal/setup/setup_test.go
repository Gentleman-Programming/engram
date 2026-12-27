package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEmbeddedOpenCodePluginMatchesSourceByteForByte(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "plugin", "opencode", "engram.ts"))
	if err != nil {
		t.Fatalf("read OpenCode source plugin: %v", err)
	}
	embedded, err := os.ReadFile(filepath.Join("plugins", "opencode", "engram.ts"))
	if err != nil {
		t.Fatalf("read embedded OpenCode plugin: %v", err)
	}
	if !bytes.Equal(source, embedded) {
		t.Fatal("embedded OpenCode plugin drifted from plugin/opencode/engram.ts; regenerate the embedded copy")
	}
}

// resetSetupSeams saves every package-level seam this file overrides and
// registers a t.Cleanup that restores each to its pre-test value.
func resetSetupSeams(t *testing.T) {
	t.Helper()
	// Isolate tests from an ambient CLAUDE_CONFIG_DIR.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	oldRuntimeGOOS := runtimeGOOS
	oldUserHomeDir := userHomeDir
	oldLookPathFn := lookPathFn
	oldRunCommand := runCommand
	oldRunCommandWithContext := runCommandWithContext
	oldRunClaudeProfileCommand := runClaudeProfileCommand
	runClaudeProfileCommand = func(_ time.Duration, name string, args ...string) ([]byte, error) { return runCommand(name, args...) }
	oldStatFn := statFn
	oldLstatFn := lstatFn
	oldOpenCodeReadFile := openCodeReadFile
	oldOpenCodeWriteFileFn := openCodeWriteFileFn
	oldReadFileFn := readFileFn
	oldWriteFileFn := writeFileFn
	oldWriteMCPOnlyTemp := writeMCPOnlyTemp
	oldJSONMarshalFn := jsonMarshalFn
	oldJSONMarshalIndentFn := jsonMarshalIndentFn
	oldInjectOpenCodeMCPFn := injectOpenCodeMCPFn
	oldInjectOpenCodeTUIPluginFn := injectOpenCodeTUIPluginFn
	oldInjectGeminiMCPFn := injectGeminiMCPFn
	oldWriteGeminiSystemPromptFn := writeGeminiSystemPromptFn
	oldWriteCodexMemoryInstructionFilesFn := writeCodexMemoryInstructionFilesFn
	oldInjectCodexMCPFn := injectCodexMCPFn
	oldInjectCodexMemoryConfigFn := injectCodexMemoryConfigFn
	oldAddClaudeCodeAllowlistFn := addClaudeCodeAllowlistFn
	oldOsExecutable := osExecutable
	oldWriteClaudeCodeUserMCPFn := writeClaudeCodeUserMCPFn
	oldCreateClaudeCodeUserMCPFn := createClaudeCodeUserMCPFn
	oldResolveMiseNodeVersionFn := resolveMiseNodeVersionFn

	t.Cleanup(func() {
		runtimeGOOS = oldRuntimeGOOS
		userHomeDir = oldUserHomeDir
		lookPathFn = oldLookPathFn
		runCommand = oldRunCommand
		runCommandWithContext = oldRunCommandWithContext
		runClaudeProfileCommand = oldRunClaudeProfileCommand
		statFn = oldStatFn
		lstatFn = oldLstatFn
		openCodeReadFile = oldOpenCodeReadFile
		openCodeWriteFileFn = oldOpenCodeWriteFileFn
		readFileFn = oldReadFileFn
		writeFileFn = oldWriteFileFn
		writeMCPOnlyTemp = oldWriteMCPOnlyTemp
		jsonMarshalFn = oldJSONMarshalFn
		jsonMarshalIndentFn = oldJSONMarshalIndentFn
		injectOpenCodeMCPFn = oldInjectOpenCodeMCPFn
		injectOpenCodeTUIPluginFn = oldInjectOpenCodeTUIPluginFn
		injectGeminiMCPFn = oldInjectGeminiMCPFn
		writeGeminiSystemPromptFn = oldWriteGeminiSystemPromptFn
		writeCodexMemoryInstructionFilesFn = oldWriteCodexMemoryInstructionFilesFn
		injectCodexMCPFn = oldInjectCodexMCPFn
		injectCodexMemoryConfigFn = oldInjectCodexMemoryConfigFn
		addClaudeCodeAllowlistFn = oldAddClaudeCodeAllowlistFn
		osExecutable = oldOsExecutable
		writeClaudeCodeUserMCPFn = oldWriteClaudeCodeUserMCPFn
		createClaudeCodeUserMCPFn = oldCreateClaudeCodeUserMCPFn
		resolveMiseNodeVersionFn = oldResolveMiseNodeVersionFn
	})
}

func useTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", "")
	userHomeDir = func() (string, error) { return home, nil }
	return home
}

func TestUseTestHomeIgnoresAmbientCodexHome(t *testing.T) {
	ambient := t.TempDir()
	t.Setenv("CODEX_HOME", ambient)
	resetSetupSeams(t)
	home := useTestHome(t)
	want := filepath.Join(home, ".codex", "config.toml")
	if got := codexConfigPath(); got != want {
		t.Fatalf("codexConfigPath() = %q, want isolated %q instead of %q", got, want, ambient)
	}
}

// useIsolatedProfile keeps platform-resolved setup paths inside one disposable
// profile, including the Windows APPDATA path used by Gemini.
func useIsolatedProfile(t *testing.T) string {
	t.Helper()
	profile := t.TempDir()
	userHomeDir = func() (string, error) { return profile, nil }

	volume := filepath.VolumeName(profile)
	t.Setenv("APPDATA", filepath.Join(profile, "AppData", "Roaming"))
	t.Setenv("CODEX_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(profile, "AppData", "Local"))
	t.Setenv("USERPROFILE", profile)
	t.Setenv("HOMEDRIVE", volume)
	t.Setenv("HOMEPATH", strings.TrimPrefix(profile, volume))
	t.Setenv("HOME", profile)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(profile, ".config"))

	return profile
}

func TestWindowsCodexAndGeminiPathsStayWithinDisposableProfile(t *testing.T) {
	resetSetupSeams(t)
	profile := useIsolatedProfile(t)
	runtimeGOOS = "windows"

	for name, path := range map[string]string{
		"Gemini config":        geminiConfigPath(),
		"Gemini system prompt": geminiSystemPromptPath(),
		"Gemini environment":   geminiEnvPath(),
		"Codex config":         codexConfigPath(),
		"Codex instructions":   codexInstructionsPath(),
		"Codex compact prompt": codexCompactPromptPath(),
	} {
		rel, err := filepath.Rel(profile, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
			t.Fatalf("%s path %q escapes disposable profile %q", name, path, profile)
		}
	}
}

func TestSupportedAgentsIncludesGeminiAndCodex(t *testing.T) {
	agents := SupportedAgents()

	var hasGemini bool
	var hasCodex bool
	for _, agent := range agents {
		if agent.Name == "gemini-cli" {
			hasGemini = true
		}
		if agent.Name == "codex" {
			hasCodex = true
		}
	}

	if !hasGemini {
		t.Fatalf("expected gemini-cli in supported agents")
	}
	if !hasCodex {
		t.Fatalf("expected codex in supported agents")
	}
}

func TestInstallGeminiCLIInjectsMCPConfig(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)

	configPath := geminiConfigPath()
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}

	original := `{"theme":"dark","mcpServers":{"other":{"command":"foo","args":["bar"]}}}`
	if err := os.WriteFile(configPath, []byte(original), 0644); err != nil {
		t.Fatalf("write initial settings: %v", err)
	}

	result, err := Install("gemini-cli")
	if err != nil {
		t.Fatalf("install gemini-cli: %v", err)
	}

	if result.Agent != "gemini-cli" {
		t.Fatalf("unexpected agent in result: %q", result.Agent)
	}

	if result.Files != 2 {
		t.Fatalf("expected 2 files written, got %d", result.Files)
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}

	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse settings: %v", err)
	}

	mcpServers, ok := cfg["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcpServers object")
	}

	engram, ok := mcpServers["engram"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcpServers.engram object")
	}

	// Since resolveEngramCommand() uses os.Executable() on all platforms, the
	// command will be the real test binary path in integration tests (not bare
	// "engram"). Verify it is a non-empty absolute path.
	cmd, ok := engram["command"].(string)
	if !ok || cmd == "" {
		t.Fatalf("expected non-empty command string, got %#v", engram["command"])
	}
	if cmd == "engram" {
		t.Fatalf("expected absolute path from os.Executable(), got bare 'engram'")
	}

	args, ok := engram["args"].([]any)
	if !ok || len(args) != 2 || args[0] != "mcp" || args[1] != "--tools=agent" {
		t.Fatalf("expected args [mcp --tools=agent], got %#v", engram["args"])
	}

	if _, ok := mcpServers["other"]; !ok {
		t.Fatalf("expected existing mcp server to be preserved")
	}

	systemPath := geminiSystemPromptPath()
	systemRaw, err := os.ReadFile(systemPath)
	if err != nil {
		t.Fatalf("read system prompt: %v", err)
	}
	systemText := string(systemRaw)
	assertGeneratedDeliveryGuarantee(t, systemText)
	if !strings.Contains(systemText, "### AFTER COMPACTION") {
		t.Fatalf("expected AFTER COMPACTION section in system prompt")
	}
	if !strings.Contains(systemText, "FIRST ACTION REQUIRED") {
		t.Fatalf("expected FIRST ACTION REQUIRED guidance in system prompt")
	}
	summaryIndex := strings.Index(systemText, "After mem_session_summary succeeds")
	endIndex := strings.Index(systemText, "call mem_session_end before closing the session")
	if summaryIndex == -1 || endIndex == -1 || summaryIndex > endIndex {
		t.Fatalf("expected Gemini close instructions to require summary before end, got:\n%s", systemText)
	}

	// GEMINI_SYSTEM_MD should NOT be set (it breaks Gemini outside $HOME)
	envPath := geminiEnvPath()
	if _, err := os.Stat(envPath); err == nil {
		envRaw, _ := os.ReadFile(envPath)
		if strings.Contains(string(envRaw), "GEMINI_SYSTEM_MD") {
			t.Fatalf("GEMINI_SYSTEM_MD should not be present in .env, got:\n%s", string(envRaw))
		}
	}

	if _, err := Install("gemini-cli"); err != nil {
		t.Fatalf("second install should be idempotent: %v", err)
	}
}

func TestInstallGeminiCLISystemPromptOwnership(t *testing.T) {
	legacy := func(t *testing.T, version string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("testdata", "gemini-system-"+version+".md"))
		if err != nil {
			t.Fatalf("read legacy prompt: %v", err)
		}
		// Released binaries always wrote LF; undo a CRLF checkout on Windows.
		return strings.ReplaceAll(string(raw), "\r\n", "\n")
	}
	block := engramMarkerBegin + "\n\n" + memoryProtocolMarkdown + geminiSessionCloseInstruction + "\n" + engramMarkerEnd + "\n"

	tests := []struct {
		name     string
		existing string
		want     string
	}{
		{name: "no file", want: block},
		{name: "user content", existing: "# My rules\n", want: "# My rules\n\n" + block},
		{name: "user CRLF and trailing blank lines", existing: "# My rules\r\n\r\nkeep me\r\n\r\n\r\n", want: "# My rules\r\n\r\nkeep me\r\n\r\n\r\n\n" + block},
		{
			name:     "outdated managed block between user content",
			existing: "before\r\n" + engramMarkerBegin + "\nold protocol\n" + engramMarkerEnd + "\r\nafter\r\n",
			want:     "before\r\n" + strings.TrimSuffix(block, "\n") + "\r\nafter\r\n",
		},
		{
			name:     "begin marker without an end",
			existing: engramMarkerBegin + "\nmy rules\n",
			want:     engramMarkerBegin + "\nmy rules\n\n" + block,
		},
		{
			name:     "stray begin marker above the managed block",
			existing: "uses " + engramMarkerBegin + "\nmy rules\n" + engramMarkerBegin + "\nold protocol\n" + engramMarkerEnd + "\n",
			want:     "uses " + engramMarkerBegin + "\nmy rules\n" + block,
		},
		{
			name:     "stray end marker above the managed block",
			existing: engramMarkerEnd + "\nmy rules\n" + engramMarkerBegin + "\nold protocol\n" + engramMarkerEnd + "\n",
			want:     engramMarkerEnd + "\nmy rules\n" + block,
		},
		{name: "unmarked v1.0.0 prompt", existing: legacy(t, "v1.0.0"), want: block},
		{name: "unmarked v3.9.0 prompt", existing: legacy(t, "v3.9.0"), want: block},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetSetupSeams(t)
			useTestHome(t)
			runtimeGOOS = "linux"
			path := geminiSystemPromptPath()
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			if tt.existing != "" {
				if err := os.WriteFile(path, []byte(tt.existing), 0644); err != nil {
					t.Fatal(err)
				}
			}
			for run := 1; run <= 2; run++ {
				if _, err := Install("gemini-cli"); err != nil {
					t.Fatalf("install %d: %v", run, err)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tt.want {
					t.Fatalf("install %d: system.md = %q, want %q", run, got, tt.want)
				}
			}
		})
	}

	t.Run("failed migration keeps the unmarked prompt", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		runtimeGOOS = "linux"
		path := geminiSystemPromptPath()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		old := legacy(t, "v3.9.0")
		if err := os.WriteFile(path, []byte(old), 0644); err != nil {
			t.Fatal(err)
		}
		// Only a write that already holds the protocol may reach the file.
		writeFileFn = func(name string, data []byte, perm os.FileMode) error {
			if name == path && strings.Contains(string(data), memoryProtocolMarkdown) {
				return os.ErrPermission
			}
			return os.WriteFile(name, data, perm)
		}
		if _, err := Install("gemini-cli"); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Install error = %v, want permission error", err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != old {
			t.Fatalf("system.md = %q, %v; want the earlier prompt", got, err)
		}
	})

	t.Run("unreadable file is left untouched", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		runtimeGOOS = "linux"
		path := geminiSystemPromptPath()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("keep me"), 0644); err != nil {
			t.Fatal(err)
		}
		readFileFn = func(name string) ([]byte, error) {
			if name == path {
				return nil, os.ErrPermission
			}
			return os.ReadFile(name)
		}
		if _, err := Install("gemini-cli"); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Install error = %v, want permission error", err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "keep me" {
			t.Fatalf("system.md = %q, %v; want it untouched", got, err)
		}
	})
}

func TestInstallCodexFailsClosedForWindowsRuntimeWhenExecutableCannotResolve(t *testing.T) {
	tests := []struct {
		name string
		exe  string
		err  error
	}{
		{name: "executable lookup error", err: errors.New("unavailable")},
		{name: "bare command fallback", exe: "engram"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetSetupSeams(t)
			useIsolatedProfile(t)
			runtimeGOOS = "windows"

			configPath := codexConfigPath()
			if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
				t.Fatalf("create Codex config directory: %v", err)
			}
			original := "[profile]\nname = \"preserve\"\n"
			if err := os.WriteFile(configPath, []byte(original), 0644); err != nil {
				t.Fatalf("write existing Codex config: %v", err)
			}
			osExecutable = func() (string, error) { return tt.exe, tt.err }
			lookPathFn = func(string) (string, error) { return "", errors.New("not found") }

			result, err := Install("codex")
			if err == nil || result != nil {
				t.Fatalf("Install(codex) = %#v, %v; want fail-closed executable resolution error", result, err)
			}
			if !strings.Contains(err.Error(), "resolve") || !strings.Contains(err.Error(), "Codex") {
				t.Fatalf("expected actionable Codex executable resolution error, got %v", err)
			}
			got, readErr := os.ReadFile(configPath)
			if readErr != nil {
				t.Fatalf("read existing Codex config: %v", readErr)
			}
			if string(got) != original {
				t.Fatalf("Codex config changed after failed setup:\n%s", got)
			}
			if strings.Contains(string(got), windowsHookCommandMarkerPrefix) {
				t.Fatalf("fail-closed Codex setup wrote a Windows hook marker:\n%s", got)
			}
			for _, path := range []string{codexInstructionsPath(), codexCompactPromptPath()} {
				if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
					t.Fatalf("setup created %s before executable validation: %v", path, statErr)
				}
			}
		})
	}
}

func TestInstallCodexWindowsPreservesLeadingBOM(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)
	runtimeGOOS = "windows"
	lookPathFn = func(string) (string, error) { return "mock-codex", nil }
	runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }
	osExecutable = func() (string, error) { return `C:\Engram\engram.exe`, nil }
	configPath := codexConfigPath()
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatal(err)
	}
	const opaque = "[profile]\nname = \"preserve\"\n# opaque marker: engram-windows-hook-command = \"untouched\"\n"
	original := "\ufeff" + windowsHookCommandMarkerPrefix + strconv.Quote(`C:\old\engram.exe`) + "\n" + opaque
	if err := os.WriteFile(configPath, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := Install("codex"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if !strings.HasPrefix(text, "\ufeff"+windowsHookCommandMarkerPrefix+strconv.Quote(`C:\Engram\engram.exe`)+"\n") {
			t.Fatalf("run %d: BOM and marker must occupy first line: %q", i, text)
		}
		if strings.Contains(text, strconv.Quote(`C:\old\engram.exe`)) || !strings.Contains(text, opaque) || strings.Count(text, "\ufeff") != 1 {
			t.Fatalf("run %d: stale marker or opaque content damaged: %q", i, text)
		}
	}
}

func TestInstallCodexWindowsWritesOneCanonicalHookMarker(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)
	runtimeGOOS = "windows"
	lookPathFn = func(string) (string, error) { return "mock-codex", nil }
	runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }

	first := `C:\Program Files\Engram\工具\engram.exe`
	second := `C:\Program Files\Engram Next\工具\engram.exe`
	osExecutable = func() (string, error) { return first, nil }

	configPath := codexConfigPath()
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatalf("create Codex config directory: %v", err)
	}
	staleMarker := windowsHookCommandMarkerPrefix + strconv.Quote(`C:\stale\engram.exe`)
	duplicateMarker := windowsHookCommandMarkerPrefix + strconv.Quote(`C:\duplicate\engram.exe`)
	multilineMarker := windowsHookCommandMarkerPrefix + strconv.Quote(`C:\opaque\multiline.exe`)
	commentMarker := windowsHookCommandMarkerPrefix + strconv.Quote(`C:\opaque\comment.exe`)
	opaqueTOML := strings.Join([]string{
		"[profile]",
		`name = "preserve"`,
		`instructions = """`,
		multilineMarker,
		`"""`,
		commentMarker,
	}, "\n")
	original := strings.Join([]string{
		staleMarker,
		duplicateMarker,
		opaqueTOML,
		"",
		"[mcp_servers.engram]",
		`command = "wrong"`,
		`args = ["wrong"]`,
		"",
		"[mcp_servers.other]",
		`command = "other"`,
	}, "\n")
	if err := os.WriteFile(configPath, []byte(original), 0644); err != nil {
		t.Fatalf("write initial Codex config: %v", err)
	}

	assertMarkerAndCommand := func(want string) string {
		t.Helper()
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read Codex config: %v", err)
		}
		text := string(raw)
		lines := strings.Split(text, "\n")
		if len(lines) == 0 || !strings.HasPrefix(lines[0], windowsHookCommandMarkerPrefix) {
			t.Fatalf("expected one authoritative Windows hook marker at byte/line 1, got:\n%s", text)
		}
		if len(lines) > 1 && strings.HasPrefix(lines[1], windowsHookCommandMarkerPrefix) {
			t.Fatalf("expected repeated top-level markers to be removed, got:\n%s", text)
		}
		var markerCommand string
		if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[0], windowsHookCommandMarkerPrefix)), &markerCommand); err != nil {
			t.Fatalf("decode Windows hook marker as JSON: %v", err)
		}
		if markerCommand != want {
			t.Fatalf("marker command = %q, want %q", markerCommand, want)
		}
		section := strings.SplitN(text, "[mcp_servers.engram]\n", 2)
		if len(section) != 2 {
			t.Fatalf("missing Engram MCP section:\n%s", text)
		}
		var mcpCommand string
		for _, line := range strings.Split(section[1], "\n") {
			if value, ok := strings.CutPrefix(line, "command = "); ok {
				if err := json.Unmarshal([]byte(value), &mcpCommand); err != nil {
					t.Fatalf("decode MCP command as JSON: %v", err)
				}
				break
			}
		}
		if mcpCommand != markerCommand {
			t.Fatalf("marker command %q does not match MCP command %q", markerCommand, mcpCommand)
		}
		if !strings.Contains(text, opaqueTOML) {
			t.Fatalf("expected opaque TOML marker-like content to be preserved byte-for-byte:\n%s", text)
		}
		if !strings.Contains(text, "[mcp_servers.other]") {
			t.Fatalf("expected unrelated MCP content to be preserved:\n%s", text)
		}
		return text
	}

	if _, err := Install("codex"); err != nil {
		t.Fatalf("initial Windows Codex setup: %v", err)
	}
	installed := assertMarkerAndCommand(first)
	if strings.Contains(installed, staleMarker) || strings.Contains(installed, duplicateMarker) {
		t.Fatalf("expected stale first-line markers to be replaced, got:\n%s", installed)
	}

	osExecutable = func() (string, error) { return second, nil }
	if _, err := Install("codex"); err != nil {
		t.Fatalf("refresh Windows Codex setup after executable move: %v", err)
	}
	refreshed := assertMarkerAndCommand(second)
	if strings.Contains(refreshed, strconv.Quote(first)) {
		t.Fatalf("refreshed config retained moved executable %q:\n%s", first, refreshed)
	}

	if _, err := Install("codex"); err != nil {
		t.Fatalf("idempotent Windows Codex setup: %v", err)
	}
	if got := assertMarkerAndCommand(second); got != refreshed {
		t.Fatalf("idempotent setup changed config:\nfirst:\n%s\nsecond:\n%s", refreshed, got)
	}
}

func TestInstallCodexInjectsTOMLAndIsIdempotent(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)
	runtimeGOOS = "linux"
	lookPathFn = func(string) (string, error) { return "mock-codex", nil }
	runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }

	configPath := codexConfigPath()
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}

	original := strings.Join([]string{
		windowsHookCommandMarkerPrefix + strconv.Quote(`C:\stale\engram.exe`),
		"[profile]",
		"name = \"dev\"",
		"",
		"[mcp_servers.existing]",
		"command = \"existing\"",
		"args = [\"x\"]",
		"",
		"[mcp_servers.engram]",
		"command = \"wrong\"",
		"args = [\"wrong\"]",
	}, "\n")
	if err := os.WriteFile(configPath, []byte(original), 0644); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	result, err := Install("codex")
	if err != nil {
		t.Fatalf("install codex: %v", err)
	}

	if result.Agent != "codex" {
		t.Fatalf("unexpected agent in result: %q", result.Agent)
	}

	if result.Files != 3 {
		t.Fatalf("expected 3 files written, got %d", result.Files)
	}

	readAndAssert := func() string {
		t.Helper()
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read codex config: %v", err)
		}
		text := string(raw)

		if !strings.Contains(text, "[profile]") {
			t.Fatalf("expected existing profile section to be preserved")
		}
		if !strings.Contains(text, "[mcp_servers.existing]") {
			t.Fatalf("expected existing mcp server section to be preserved")
		}
		if strings.Count(text, "[mcp_servers.engram]") != 1 {
			t.Fatalf("expected exactly one engram section, got:\n%s", text)
		}
		lines := strings.Split(text, "\n")
		if len(lines) > 0 && strings.HasPrefix(lines[0], windowsHookCommandMarkerPrefix) {
			t.Fatalf("non-Windows Codex config must not retain a setup-owned first-line marker:\n%s", text)
		}
		// resolveEngramCommand() uses os.Executable() on all platforms — command
		// will be the real absolute path in tests, not bare "engram".
		if !strings.Contains(text, "command = ") || !strings.Contains(text, "engram") {
			t.Fatalf("expected engram command in config, got:\n%s", text)
		}
		if !strings.Contains(text, `args = ["mcp", "--tools=agent"]`) {
			t.Fatalf("expected engram args in config, got:\n%s", text)
		}
		if strings.Contains(text, "model_instructions_file") {
			t.Fatalf("did not expect model_instructions_file (it replaces Codex's built-in prompt), got:\n%s", text)
		}
		if strings.Contains(text, "experimental_compact_prompt_file") {
			t.Fatalf("did not expect experimental_compact_prompt_file, got:\n%s", text)
		}
		return text
	}

	first := readAndAssert()

	if _, err := Install("codex"); err != nil {
		t.Fatalf("second install should be idempotent: %v", err)
	}

	second := readAndAssert()
	if first != second {
		t.Fatalf("expected no changes on second install")
	}

	instructionsRaw, err := os.ReadFile(codexInstructionsPath())
	if err != nil {
		t.Fatalf("read codex instructions: %v", err)
	}
	assertGeneratedDeliveryGuarantee(t, string(instructionsRaw))
	if !strings.Contains(string(instructionsRaw), "### AFTER COMPACTION") {
		t.Fatalf("expected AFTER COMPACTION section in codex instructions")
	}

	compactRaw, err := os.ReadFile(codexCompactPromptPath())
	if err != nil {
		t.Fatalf("read codex compact prompt: %v", err)
	}
	if !strings.Contains(string(compactRaw), "FIRST ACTION REQUIRED") {
		t.Fatalf("expected FIRST ACTION REQUIRED text in compact prompt")
	}
}

// TestInstallCodexPluginCLIPresent verifies that when the codex CLI is in PATH,
// installCodex() runs marketplace add + plugin add with the correct arguments.
func assertCodexPluginSetupError(t *testing.T, result *Result, err error, reason string) {
	t.Helper()
	if result != nil || err == nil {
		t.Fatalf("expected nil result and partial setup error, got %#v, %v", result, err)
	}
	for _, want := range []string{reason, "MCP config and instruction files were written", "plugin was not installed", "codex plugin marketplace add " + codexMarketplace + " --ref main", "codex plugin add engram@engram"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	for _, path := range []string{codexConfigPath(), codexInstructionsPath(), codexCompactPromptPath()} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Errorf("partial setup file %s missing: %v", path, statErr)
		}
	}
}

func TestInstallCodexPluginFailures(t *testing.T) {
	for _, tt := range []struct {
		name     string
		failCall int
		want     string
	}{
		{"marketplace failure", 1, "marketplace add failed"},
		{"plugin failure", 2, "plugin add failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetSetupSeams(t)
			useIsolatedProfile(t)
			lookPathFn = func(string) (string, error) { return "mock-codex", nil }
			calls := 0
			failure := errors.New("mock command failure")
			runCommand = func(name string, args ...string) ([]byte, error) {
				calls++
				if calls == tt.failCall {
					return []byte("mock diagnostic"), failure
				}
				return []byte("ok"), nil
			}
			result, err := Install("codex")
			assertCodexPluginSetupError(t, result, err, tt.want)
			if err != nil && (!errors.Is(err, failure) || !strings.Contains(err.Error(), "mock diagnostic")) {
				t.Errorf("command cause/output missing: %v", err)
			}
			if calls != tt.failCall {
				t.Errorf("got %d commands, want %d", calls, tt.failCall)
			}
		})
	}
}

func TestRemoveTopLevelTOMLKeyWhitespace(t *testing.T) {
	for _, key := range []string{"model_instructions_file", "experimental_compact_prompt_file"} {
		for _, whitespace := range []string{"", " ", "\t", " \t "} {
			t.Run(key+strconv.Quote(whitespace), func(t *testing.T) {
				preserved := key + "_extra = \"keep\"\nother = \"keep\"\n[profile]\n" + key + "\t= \"table value\"\n"
				input := "\ufeff" + key + whitespace + "= \"legacy\"\n" + preserved
				want := "\ufeff" + preserved
				got, err := removeTopLevelTOMLKey(input, key)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
				if again, err := removeTopLevelTOMLKey(got, key); err != nil || again != got {
					t.Fatalf("not idempotent: %q", again)
				}
			})
		}
	}
}

func TestInstallCodexPluginCLIPresent(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)

	var commands [][]string
	lookPathFn = func(file string) (string, error) {
		if file == "codex" {
			return "/usr/local/bin/codex", nil
		}
		return "", errors.New("not found")
	}
	runCommand = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, append([]string{name}, args...))
		return []byte("ok"), nil
	}

	result, err := Install("codex")
	if err != nil {
		t.Fatalf("Install(codex) failed: %v", err)
	}
	if result.Agent != "codex" {
		t.Fatalf("unexpected agent: %q", result.Agent)
	}
	if result.Files != 3 {
		t.Fatalf("expected 3 files written, got %d", result.Files)
	}

	// Verify marketplace add was called with the right args.
	var foundMarketplace bool
	for _, cmd := range commands {
		if len(cmd) >= 7 &&
			cmd[0] == "/usr/local/bin/codex" &&
			cmd[1] == "plugin" && cmd[2] == "marketplace" && cmd[3] == "add" &&
			cmd[4] == codexMarketplace &&
			cmd[5] == "--ref" && cmd[6] == "main" {
			foundMarketplace = true
		}
	}
	if !foundMarketplace {
		t.Fatalf("expected 'codex plugin marketplace add %s --ref main' to be invoked, got: %v", codexMarketplace, commands)
	}

	// Verify plugin add was called with the right args.
	var foundPluginAdd bool
	for _, cmd := range commands {
		if len(cmd) >= 4 &&
			cmd[0] == "/usr/local/bin/codex" &&
			cmd[1] == "plugin" && cmd[2] == "add" && cmd[3] == "engram@engram" {
			foundPluginAdd = true
		}
	}
	if !foundPluginAdd {
		t.Fatalf("expected 'codex plugin add engram@engram' to be invoked, got: %v", commands)
	}
}

// TestInstallCodexPluginCLIAbsent verifies partial setup fails honestly when
// the Codex CLI is unavailable, while preserving the files already written.
func TestInstallCodexPluginCLIAbsent(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)

	lookPathFn = func(file string) (string, error) {
		return "", errors.New("not found")
	}
	runCommand = func(name string, args ...string) ([]byte, error) {
		t.Fatalf("runCommand should not be called when codex CLI is absent, got: %s %v", name, args)
		return nil, nil
	}

	result, err := Install("codex")
	assertCodexPluginSetupError(t, result, err, "codex CLI not found")

	// Verify the TOML config was still written.
	configPath := codexConfigPath()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("expected config.toml to be written: %v", err)
	}
	if !strings.Contains(string(raw), "[mcp_servers.engram]") {
		t.Fatalf("expected [mcp_servers.engram] in config, got:\n%s", raw)
	}
}

// TestInstallCodexPluginIdempotentAlreadyInOutput verifies that when
// marketplace add or plugin add returns an error whose output contains "already",
// the install is still treated as successful (idempotent).
func TestInstallCodexPluginIdempotentAlreadyInOutput(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)

	lookPathFn = func(file string) (string, error) {
		if file == "codex" {
			return "/usr/local/bin/codex", nil
		}
		return "", errors.New("not found")
	}
	calls := 0
	runCommand = func(name string, args ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			// marketplace add returns "already exists" with a non-zero exit
			return []byte("marketplace already added"), errors.New("exit 1")
		}
		if calls == 2 {
			// plugin add returns "already installed" with a non-zero exit
			return []byte("plugin already installed"), errors.New("exit 1")
		}
		return []byte("ok"), nil
	}

	result, err := Install("codex")
	if err != nil {
		t.Fatalf("Install(codex) should succeed on already-installed outputs, got: %v", err)
	}
	if result.Files != 3 {
		t.Fatalf("expected 3 files written, got %d", result.Files)
	}
	if calls < 2 {
		t.Fatalf("expected at least 2 codex CLI calls, got %d", calls)
	}
}

func TestInstallPiInstallsPackagesAndWritesConfig(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	prefix := t.TempDir()
	exe := filepath.Join(prefix, "Cellar", "engram", "1.16.1", "bin", "engram")
	if err := os.MkdirAll(filepath.Dir(exe), 0755); err != nil {
		t.Fatalf("create Cellar executable directory: %v", err)
	}
	if err := os.WriteFile(exe, []byte("engram"), 0755); err != nil {
		t.Fatalf("write Cellar executable: %v", err)
	}
	if !filepath.IsAbs(exe) {
		t.Fatalf("expected absolute Cellar executable, got %q", exe)
	}
	osExecutable = func() (string, error) { return exe, nil }

	var commands []string
	runCommand = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		return []byte("ok"), nil
	}

	result, err := Install("pi")
	if err != nil {
		t.Fatalf("Install(pi) failed: %v", err)
	}
	if result.Agent != "pi" || result.Destination != agentDir || result.Files != 1 {
		t.Fatalf("unexpected install result: %#v", result)
	}
	// Pi >= 0.99.0 ships built-in MCP and an installed pi-mcp-adapter replaces it,
	// so setup must never install the adapter.
	wantCommands := []string{"pi install npm:gentle-engram@0.10.0"}
	if !reflect.DeepEqual(commands, wantCommands) {
		t.Fatalf("unexpected pi install commands: got %#v want %#v", commands, wantCommands)
	}

	settingsRaw, err := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var settings struct {
		Packages []string `json:"packages"`
	}
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	if want := []string{"npm:gentle-engram@0.10.0"}; !reflect.DeepEqual(settings.Packages, want) {
		t.Fatalf("expected fresh settings packages %#v without pi-mcp-adapter, got %#v", want, settings.Packages)
	}

	if _, err := os.Stat(filepath.Join(agentDir, "mcp.json")); !os.IsNotExist(err) {
		t.Fatalf("fresh setup created mcp.json: %v", err)
	}
}

func TestInstallPiPreservesExistingEngramMCPServer(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }
	lookPathFn = func(string) (string, error) { return "", errors.New("not found") }

	settingsPath := filepath.Join(agentDir, "settings.json")
	mcpPath := filepath.Join(agentDir, "mcp.json")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("mkdir agent dir: %v", err)
	}
	if err := os.WriteFile(settingsPath, []byte(`{"packages":["npm:existing","npm:gentle-engram@0.1.8","npm:gentle-engram@0.1.11","npm:gentle-engram@0.1.12","npm:gentle-engram@0.1.14","npm:gentle-engram@0.2.0","npm:gentle-engram@0.3.0","npm:gentle-engram@0.4.0","npm:gentle-engram@0.1.11","npm:pi-mcp-adapter"]}`), 0644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	originalMCP := `{"mcpServers":{"engram":{"command":"custom-engram","args":["mcp"],"lifecycle":"eager"},"other":{"command":"other"}}}`
	if err := os.WriteFile(mcpPath, []byte(originalMCP), 0644); err != nil {
		t.Fatalf("write mcp: %v", err)
	}

	result, err := Install("pi")
	if err != nil {
		t.Fatalf("Install(pi) failed: %v", err)
	}
	if result.Files != 1 {
		t.Fatalf("expected only settings to change, got files=%d", result.Files)
	}
	mcpAfter, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatalf("read mcp after install: %v", err)
	}
	if string(mcpAfter) != originalMCP {
		t.Fatalf("expected existing mcp server to be preserved, got %s", mcpAfter)
	}

	settingsRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings after install: %v", err)
	}
	var settings struct {
		Packages []string `json:"packages"`
	}
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		t.Fatalf("parse settings after install: %v", err)
	}
	wantPackages := []string{"npm:existing", "npm:pi-mcp-adapter", "npm:gentle-engram@0.10.0"}
	if !reflect.DeepEqual(settings.Packages, wantPackages) {
		t.Fatalf("expected settings packages to preserve unrelated entries and migrate legacy pins: got %#v want %#v", settings.Packages, wantPackages)
	}

	settingsAfterMigration := string(settingsRaw)
	result, err = Install("pi")
	if err != nil {
		t.Fatalf("repeat Install(pi) failed: %v", err)
	}
	if result.Files != 0 {
		t.Fatalf("expected repeated install to leave config unchanged, got files=%d", result.Files)
	}
	settingsRaw, err = os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings after repeated install: %v", err)
	}
	if string(settingsRaw) != settingsAfterMigration {
		t.Fatalf("expected repeated install to preserve settings, got %s", settingsRaw)
	}
}

// Existing Pi MCP entries remain byte-identical, and absent entries are not created.
func TestWarnPiMCPConfigPreservesExistingAndDoesNotCreate(t *testing.T) {
	cases := []struct {
		name, original string
	}{
		{"absent", ""},
		{"unrelated server", `{"mcpServers":{"other":{"command":"other"}}}`},
		{"existing Engram and unrelated server", `{"mcpServers":{"engram":{"command":"/missing/engram"},"other":{"command":"other"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			if tc.original != "" {
				if err := os.WriteFile(path, []byte(tc.original), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if err := warnPiMCPConfig(path); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if tc.original == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("created mcp.json: %v", err)
				}
				return
			}
			if err != nil || string(data) != tc.original {
				t.Fatalf("changed config: %s, %v", data, err)
			}
		})
	}
}

func TestWarnPiMCPConfigRejectsMalformedConfig(t *testing.T) {
	for _, contents := range []string{`{`, `{"mcpServers":[]}`} {
		path := filepath.Join(t.TempDir(), "mcp.json")
		if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
		if err := warnPiMCPConfig(path); err == nil {
			t.Fatalf("expected malformed config error for %q", contents)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != contents {
			t.Fatalf("malformed config modified: %s, %v", data, err)
		}
	}
}

func TestEnsurePiPackageSettingsMigratesLegacyPackageIdempotently(t *testing.T) {
	resetSetupSeams(t)
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"packages":["npm:existing","npm:gentle-engram@0.1.8","npm:gentle-engram@0.1.11","npm:gentle-engram@0.1.12","npm:gentle-engram@0.1.14","npm:gentle-engram@0.1.15","npm:gentle-engram@0.1.16","npm:gentle-engram@0.1.8","npm:gentle-engram@0.4.1","npm:gentle-engram@0.7.1","npm:gentle-engram@0.8.0","npm:gentle-engram@0.9.0","npm:pi-mcp-adapter"]}`), 0644); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	changed, err := ensurePiPackageSettings(settingsPath)
	if err != nil {
		t.Fatalf("migrate Pi packages: %v", err)
	}
	if !changed {
		t.Fatal("expected legacy package migration to change settings")
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read migrated settings: %v", err)
	}
	var settings struct {
		Packages []string `json:"packages"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatalf("parse migrated settings: %v", err)
	}
	wantPackages := []string{"npm:existing", "npm:pi-mcp-adapter", "npm:gentle-engram@0.10.0"}
	if !reflect.DeepEqual(settings.Packages, wantPackages) {
		t.Fatalf("unexpected migrated packages: got %#v want %#v", settings.Packages, wantPackages)
	}

	changed, err = ensurePiPackageSettings(settingsPath)
	if err != nil {
		t.Fatalf("repeat Pi package migration: %v", err)
	}
	if changed {
		t.Fatal("expected repeated package migration to leave settings unchanged")
	}
}

func TestEnsurePiPackageSettingsDoesNotAddMCPAdapter(t *testing.T) {
	resetSetupSeams(t)
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"packages":["npm:existing","npm:gentle-engram@0.10.0"]}`), 0644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	original, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}

	changed, err := ensurePiPackageSettings(settingsPath)
	if err != nil {
		t.Fatalf("ensure Pi packages: %v", err)
	}
	if changed {
		t.Fatal("expected settings without pi-mcp-adapter to stay unchanged")
	}
	after, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings after ensure: %v", err)
	}
	if string(after) != string(original) {
		t.Fatalf("expected settings to stay byte-identical, got %s", after)
	}
}

func TestInstallPiCommandFailure(t *testing.T) {
	resetSetupSeams(t)
	runCommand = func(name string, args ...string) ([]byte, error) {
		return []byte("boom"), errors.New("exit 1")
	}
	_, err := Install("pi")
	if err == nil || !strings.Contains(err.Error(), "install npm:gentle-engram@0.10.0") {
		t.Fatalf("expected pi install error, got %v", err)
	}
}

// TestEnsurePiNpmCommandWritesMiseCommand verifies that when mise is detected
// and no npmCommand exists in settings.json, a stable mise-pinned command is written.
func TestEnsurePiNpmCommandWritesMiseCommand(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	settingsPath := filepath.Join(agentDir, "settings.json")

	// mise is found in PATH
	lookPathFn = func(file string) (string, error) {
		if file == "mise" {
			return "/usr/local/bin/mise", nil
		}
		return "", errors.New("not found")
	}
	// mise current node returns a version
	resolveMiseNodeVersionFn = func() string { return "node@22.12.0" }

	changed, err := ensurePiNpmCommand(settingsPath)
	if err != nil {
		t.Fatalf("ensurePiNpmCommand failed: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true when mise detected and no npmCommand set")
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	npmCmdRaw, ok := settings["npmCommand"]
	if !ok {
		t.Fatalf("expected npmCommand in settings, got %s", raw)
	}
	var npmCmd []string
	if err := json.Unmarshal(npmCmdRaw, &npmCmd); err != nil {
		t.Fatalf("parse npmCommand: %v", err)
	}
	want := []string{"mise", "exec", "node@22.12.0", "--", "npm"}
	if !reflect.DeepEqual(npmCmd, want) {
		t.Fatalf("expected npmCommand %v, got %v", want, npmCmd)
	}
}

// TestEnsurePiNpmCommandPreservesExisting verifies that an existing npmCommand
// in settings.json is never overwritten (idempotent / user-override safe).
func TestEnsurePiNpmCommandPreservesExisting(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	settingsPath := filepath.Join(agentDir, "settings.json")

	existing := `{"npmCommand":["mise","exec","node@20.0.0","--","npm"]}`
	if err := os.WriteFile(settingsPath, []byte(existing), 0644); err != nil {
		t.Fatalf("write settings: %v", err)
	}

	// mise is found — but should NOT overwrite the user's existing command
	lookPathFn = func(file string) (string, error) {
		if file == "mise" {
			return "/usr/local/bin/mise", nil
		}
		return "", errors.New("not found")
	}
	resolveMiseNodeVersionFn = func() string { return "node@25.9.0" }

	changed, err := ensurePiNpmCommand(settingsPath)
	if err != nil {
		t.Fatalf("ensurePiNpmCommand failed: %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when npmCommand already set")
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	if string(raw) != existing {
		t.Fatalf("expected settings to be unchanged, got %s", raw)
	}
}

// TestEnsurePiNpmCommandNoMise verifies that when mise is not found,
// no npmCommand is written.
func TestEnsurePiNpmCommandNoMise(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	settingsPath := filepath.Join(agentDir, "settings.json")

	// mise not found
	lookPathFn = func(file string) (string, error) {
		return "", errors.New("not found")
	}

	changed, err := ensurePiNpmCommand(settingsPath)
	if err != nil {
		t.Fatalf("ensurePiNpmCommand failed: %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when mise is not detected")
	}

	// settings.json should not have been created
	if _, err := os.Stat(settingsPath); err == nil {
		t.Fatalf("expected settings.json not to be created when mise is absent")
	}
}

// TestEnsurePiNpmCommandMiseVersionFallback verifies that when mise is found
// but the version cannot be resolved, "node" is used as the spec fallback.
func TestEnsurePiNpmCommandMiseVersionFallback(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	settingsPath := filepath.Join(agentDir, "settings.json")

	lookPathFn = func(file string) (string, error) {
		if file == "mise" {
			return "/usr/local/bin/mise", nil
		}
		return "", errors.New("not found")
	}
	// version resolution fails — returns empty string
	resolveMiseNodeVersionFn = func() string { return "" }

	changed, err := ensurePiNpmCommand(settingsPath)
	if err != nil {
		t.Fatalf("ensurePiNpmCommand failed: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true even when version resolution fails")
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	var npmCmd []string
	if err := json.Unmarshal(settings["npmCommand"], &npmCmd); err != nil {
		t.Fatalf("parse npmCommand: %v", err)
	}
	// Fallback: mise exec node -- npm (no version specifier)
	want := []string{"mise", "exec", "node", "--", "npm"}
	if !reflect.DeepEqual(npmCmd, want) {
		t.Fatalf("expected fallback npmCommand %v, got %v", want, npmCmd)
	}
}

// TestInstallPiWritesNpmCommandWhenMiseDetected verifies that the full
// installPi() flow writes npmCommand to settings.json when mise is available.
func TestInstallPiWritesNpmCommandWhenMiseDetected(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	osExecutable = func() (string, error) { return "/opt/engram/bin/engram", nil }
	runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }

	lookPathFn = func(file string) (string, error) {
		if file == "mise" {
			return "/usr/local/bin/mise", nil
		}
		return "", errors.New("not found")
	}
	resolveMiseNodeVersionFn = func() string { return "node@25.9.0" }

	result, err := Install("pi")
	if err != nil {
		t.Fatalf("Install(pi) failed: %v", err)
	}
	// Only settings.json changed (packages + npmCommand).
	if result.Files != 1 {
		t.Fatalf("expected 1 file written, got %d", result.Files)
	}

	raw, err := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	var npmCmd []string
	if err := json.Unmarshal(settings["npmCommand"], &npmCmd); err != nil {
		t.Fatalf("parse npmCommand: %v", err)
	}
	want := []string{"mise", "exec", "node@25.9.0", "--", "npm"}
	if !reflect.DeepEqual(npmCmd, want) {
		t.Fatalf("expected npmCommand %v, got %v", want, npmCmd)
	}
}

// TestInstallPiNoNpmCommandWhenNoMise verifies that installPi() does not write
// npmCommand when mise is absent.
func TestInstallPiNoNpmCommandWhenNoMise(t *testing.T) {
	resetSetupSeams(t)
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	osExecutable = func() (string, error) { return "/opt/engram/bin/engram", nil }
	runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }

	lookPathFn = func(file string) (string, error) {
		return "", errors.New("not found")
	}

	_, err := Install("pi")
	if err != nil {
		t.Fatalf("Install(pi) failed: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	if _, ok := settings["npmCommand"]; ok {
		t.Fatalf("expected no npmCommand when mise is absent, got %s", raw)
	}
}

func TestInstallUnknownAgent(t *testing.T) {
	resetSetupSeams(t)
	_, err := Install("unknown")
	if err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Fatalf("expected unknown agent error, got %v", err)
	}
}

func TestInstallOpenCodeSuccessAndMCPRegistered(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	xdg := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)

	result, err := installOpenCode()
	if err != nil {
		t.Fatalf("installOpenCode failed: %v", err)
	}
	if result.Files != 3 {
		t.Fatalf("expected 3 files after MCP + TUI registration, got %d", result.Files)
	}
	if !result.MCPConfigured {
		t.Fatal("expected successful OpenCode install to report MCP configuration")
	}

	pluginPath := filepath.Join(xdg, "opencode", "plugins", "engram.ts")
	if _, err := os.Stat(pluginPath); err != nil {
		t.Fatalf("expected plugin file to exist: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(xdg, "opencode", "opencode.json"))
	if err != nil {
		t.Fatalf("read opencode config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse opencode config: %v", err)
	}
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcp object in opencode.json")
	}
	if _, ok := mcp["engram"]; !ok {
		t.Fatalf("expected mcp.engram registration")
	}

	tuiRaw, err := os.ReadFile(filepath.Join(xdg, "opencode", "tui.json"))
	if err != nil {
		t.Fatalf("read opencode tui config: %v", err)
	}
	var tuiCfg map[string]any
	if err := json.Unmarshal(tuiRaw, &tuiCfg); err != nil {
		t.Fatalf("parse opencode tui config: %v", err)
	}
	plugins, ok := tuiCfg["plugin"].([]any)
	if !ok {
		t.Fatalf("expected plugin array in tui.json")
	}
	var found bool
	for _, plugin := range plugins {
		if plugin == openCodeSubagentStatuslinePlugin {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q plugin registration", openCodeSubagentStatuslinePlugin)
	}
}

func TestInstallOpenCodeReadEmbeddedError(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	openCodeReadFile = func(string) ([]byte, error) {
		return nil, errors.New("boom")
	}

	_, err := installOpenCode()
	if err == nil || !strings.Contains(err.Error(), "read embedded engram.ts") {
		t.Fatalf("expected read embedded error, got %v", err)
	}
}

func TestInstallOpenCodeWriteError(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	openCodeWriteFileFn = func(string, []byte, os.FileMode) error {
		return errors.New("write boom")
	}

	_, err := installOpenCode()
	if err == nil || !strings.Contains(err.Error(), "write ") {
		t.Fatalf("expected write error, got %v", err)
	}
}

func TestInstallOpenCodeMCPInjectionFailureIsNonFatal(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	injectOpenCodeMCPFn = func() error {
		return errors.New("cannot write config")
	}

	result, err := installOpenCode()
	if err != nil {
		t.Fatalf("expected non-fatal MCP injection failure, got %v", err)
	}
	if result.Files != 2 {
		t.Fatalf("expected plugin file + TUI config when MCP injection fails, got %d", result.Files)
	}
	if result.MCPConfigured {
		t.Fatal("expected failed OpenCode MCP injection to remain unconfigured")
	}
}

func TestInstallOpenCodeTUIInjectionFailureIsNonFatal(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	injectOpenCodeTUIPluginFn = func() error {
		return errors.New("cannot write tui config")
	}

	result, err := installOpenCode()
	if err != nil {
		t.Fatalf("expected non-fatal TUI injection failure, got %v", err)
	}
	if result.Files != 2 {
		t.Fatalf("expected plugin file + MCP config when TUI injection fails, got %d", result.Files)
	}
	if !result.MCPConfigured {
		t.Fatal("expected successful OpenCode MCP injection to report configuration")
	}
	if result.TUIPluginEnabled {
		t.Fatal("expected failed OpenCode TUI injection to remain disabled")
	}
}

func TestInstallOpenCodeBothInjectionFailuresAreNonFatal(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	injectOpenCodeMCPFn = func() error {
		return errors.New("cannot write config")
	}
	injectOpenCodeTUIPluginFn = func() error {
		return errors.New("cannot write tui config")
	}

	result, err := installOpenCode()
	if err != nil {
		t.Fatalf("expected both injection failures to be non-fatal, got %v", err)
	}
	if result.Files != 1 {
		t.Fatalf("expected only the plugin file when both injections fail, got %d", result.Files)
	}
	if result.MCPConfigured {
		t.Fatal("expected failed OpenCode MCP injection to remain unconfigured")
	}
	if result.TUIPluginEnabled {
		t.Fatal("expected failed OpenCode TUI injection to remain disabled")
	}
}

func TestOpenCodeJSONCCharacterization(t *testing.T) {
	for _, agent := range []struct {
		name, file, section, noop string
		inject                    func() error
	}{
		{"MCP", "opencode.jsonc", "mcp", `{"mcp":{"engram":{"command":["custom"],"enabled":false}}}`, injectOpenCodeMCP},
		{"TUI", "tui.jsonc", "plugin", `{"plugin":["existing","opencode-subagent-statusline"]}`, injectOpenCodeTUIPlugin},
	} {
		t.Run(agent.name, func(t *testing.T) {
			scenarios := []string{"noop", "precision", "read", "parse", "section", "entry", "write", "root null", "section null"}
			if agent.name == "TUI" {
				scenarios = append(scenarios, "block", "marshal")
			}
			for _, scenario := range scenarios {
				t.Run(scenario, func(t *testing.T) {
					if agent.name == "TUI" && scenario == "entry" {
						t.Skip("TUI has no entry serialization")
					}
					resetSetupSeams(t)
					useIsolatedProfile(t)
					path := filepath.Join(openCodeConfigDir(), agent.file)
					if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
						t.Fatal(err)
					}
					original := `{/* keep */ "opaque":9007199254740993}`
					switch scenario {
					case "noop":
						original = "// preserve bytes\n" + agent.noop
					case "parse":
						original = "{"
					case "section":
						original = `{"` + agent.section + `":42}`
					case "root null":
						original = "null"
					case "section null":
						original = `{"` + agent.section + `":null}`
					}
					if err := os.WriteFile(path, []byte(original), 0644); err != nil {
						t.Fatal(err)
					}
					before, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					cause := &os.PathError{Op: "characterize", Path: path, Err: os.ErrPermission}
					prefix := ""
					marshals, indents, writes, resolutions := 0, 0, 0, 0
					osExecutable = func() (string, error) {
						resolutions++
						return "", errors.New("use bare fallback")
					}
					readFileFn = func(got string) ([]byte, error) {
						if got != path {
							t.Fatalf("read destination %q, want %q", got, path)
						}
						if scenario == "read" {
							return nil, cause
						}
						return os.ReadFile(got)
					}
					jsonMarshalFn = func(v any) ([]byte, error) {
						marshals++
						if scenario == "entry" || scenario == "block" && (agent.name == "TUI" || marshals == 2) {
							return nil, cause
						}
						return json.Marshal(v)
					}
					jsonMarshalIndentFn = func(v any, p, indent string) ([]byte, error) {
						indents++
						if p != "" || indent != "  " {
							t.Fatalf("unexpected indentation %q %q", p, indent)
						}
						if scenario == "marshal" {
							return nil, cause
						}
						return json.MarshalIndent(v, p, indent)
					}
					writeFileFn = func(got string, data []byte, mode os.FileMode) error {
						writes++
						if got != path || mode != 0644 || bytes.HasSuffix(data, []byte("\n")) {
							t.Fatalf("unexpected persistence: %q %o %q", got, mode, data)
						}
						if scenario == "write" {
							return cause
						}
						return os.WriteFile(got, data, mode)
					}
					panicked := false
					func() {
						defer func() { panicked = recover() != nil }()
						err = agent.inject()
					}()
					wantPanic := scenario == "root null" && agent.name == "TUI"
					if panicked != wantPanic {
						t.Fatalf("panic = %v, want %v", panicked, wantPanic)
					}
					switch scenario {
					case "root null":
						if agent.name == "MCP" {
							prefix = "parse config: "
						}
					case "section null":
						if agent.name == "MCP" {
							prefix = "parse mcp block: "
						}
					case "read", "parse", "marshal", "write":
						prefix = scenario + " config: "
					case "section":
						prefix = "parse " + agent.section + " block: "
					case "entry":
						prefix = "marshal engram entry: "
					case "block":
						prefix = "marshal " + agent.section + " block: "
					}
					if prefix != "" {
						if err == nil || !strings.HasPrefix(err.Error(), prefix) || strings.Count(err.Error(), prefix) != 1 {
							t.Fatalf("want once-only %q, got %v", prefix, err)
						}
						switch scenario {
						case "parse":
							var typed *json.SyntaxError
							if !errors.As(err, &typed) {
								t.Fatalf("syntax cause lost: %v", err)
							}
						case "section":
							var typed *json.UnmarshalTypeError
							if agent.name == "TUI" && !errors.As(err, &typed) {
								t.Fatalf("type cause lost: %v", err)
							}
						case "root null", "section null":
							// MCP rejects non-object documents before serialization.
						default:
							var typed *os.PathError
							if !errors.Is(err, cause) || !errors.Is(err, os.ErrPermission) || !errors.As(err, &typed) || typed != cause {
								t.Fatalf("wrapped cause lost: %v", err)
							}
						}
					} else if err != nil {
						t.Fatal(err)
					}
					data, readErr := os.ReadFile(path)
					if readErr != nil {
						t.Fatal(readErr)
					}
					changed := scenario == "precision" || scenario == "section null" && agent.name == "TUI"
					if !changed {
						after, statErr := os.Stat(path)
						if statErr != nil || !os.SameFile(before, after) || string(data) != original {
							t.Fatalf("pre-persistence file changed: %q, %v", data, statErr)
						}
					}
					if scenario == "noop" && (marshals != 0 || indents != 0 || writes != 0 || resolutions != 0) {
						t.Fatalf("noop work: marshal=%d indent=%d write=%d resolve=%d", marshals, indents, writes, resolutions)
					}
					if scenario == "precision" {
						var config map[string]json.RawMessage
						if err := json.Unmarshal(stripJSONC(data), &config); err != nil {
							t.Fatal(err)
						}
						if string(config["opaque"]) != "9007199254740993" || writes != 1 {
							t.Fatalf("opaque integer/persistence lost: %s writes=%d", data, writes)
						}
						if agent.name == "MCP" {
							var servers map[string]json.RawMessage
							if err := json.Unmarshal(config["mcp"], &servers); err != nil {
								t.Fatal(err)
							}
							var compact bytes.Buffer
							if err := json.Compact(&compact, servers["engram"]); err != nil {
								t.Fatal(err)
							}
							if compact.String() != `{"command":["engram","mcp","--tools=agent"],"enabled":true,"type":"local"}` || resolutions != 1 {
								t.Fatalf("builder payload/resolution changed: %s calls=%d", servers["engram"], resolutions)
							}
						}
					}
				})
			}
		})
	}
}

func TestInjectOpenCodeMCPPreservesExistingAndIsIdempotent(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	xdg := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)

	configPath := filepath.Join(xdg, "opencode", "opencode.json")
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	initial := `{"theme":"kanagawa","mcp":{"other":{"type":"local","command":["foo"]}}}`
	if err := os.WriteFile(configPath, []byte(initial), 0644); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	if err := injectOpenCodeMCP(); err != nil {
		t.Fatalf("injectOpenCodeMCP failed: %v", err)
	}
	if err := injectOpenCodeMCP(); err != nil {
		t.Fatalf("injectOpenCodeMCP should be idempotent: %v", err)
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read updated config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse updated config: %v", err)
	}
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcp object")
	}
	if _, ok := mcp["other"]; !ok {
		t.Fatalf("expected existing mcp entry to be preserved")
	}
	engram, ok := mcp["engram"].(map[string]any)
	if !ok {
		t.Fatalf("expected engram object")
	}
	if engram["enabled"] != true {
		t.Fatalf("expected engram.enabled=true")
	}
}

func TestInjectOpenCodeTUIPluginPreservesExistingAndIsIdempotent(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	xdg := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)

	configPath := filepath.Join(xdg, "opencode", "tui.json")
	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	initial := `{"$schema":"https://opencode.ai/tui.json","plugin":["existing-plugin"]}`
	if err := os.WriteFile(configPath, []byte(initial), 0644); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	if err := injectOpenCodeTUIPlugin(); err != nil {
		t.Fatalf("injectOpenCodeTUIPlugin failed: %v", err)
	}
	if err := injectOpenCodeTUIPlugin(); err != nil {
		t.Fatalf("injectOpenCodeTUIPlugin should be idempotent: %v", err)
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read updated config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse updated config: %v", err)
	}
	plugins, ok := cfg["plugin"].([]any)
	if !ok {
		t.Fatalf("expected plugin array")
	}
	if len(plugins) != 2 {
		t.Fatalf("expected 2 plugins, got %v", plugins)
	}
	if plugins[0] != "existing-plugin" {
		t.Fatalf("expected existing plugin to be preserved, got %v", plugins)
	}
	if plugins[1] != openCodeSubagentStatuslinePlugin {
		t.Fatalf("expected %q to be appended, got %v", openCodeSubagentStatuslinePlugin, plugins)
	}
}

func TestInjectOpenCodeTUIPluginConfigErrors(t *testing.T) {
	t.Run("invalid root json", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		xdg := filepath.Join(home, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)

		configPath := filepath.Join(xdg, "opencode", "tui.json")
		if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		if err := os.WriteFile(configPath, []byte("{"), 0644); err != nil {
			t.Fatalf("write config: %v", err)
		}

		err := injectOpenCodeTUIPlugin()
		if err == nil || !strings.Contains(err.Error(), "parse config") {
			t.Fatalf("expected parse config error, got %v", err)
		}
	})

	t.Run("invalid plugin block", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		xdg := filepath.Join(home, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)

		configPath := filepath.Join(xdg, "opencode", "tui.json")
		if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		if err := os.WriteFile(configPath, []byte(`{"plugin":{"bad":true}}`), 0644); err != nil {
			t.Fatalf("write config: %v", err)
		}

		err := injectOpenCodeTUIPlugin()
		if err == nil || !strings.Contains(err.Error(), "parse plugin block") {
			t.Fatalf("expected parse plugin block error, got %v", err)
		}
	})
}

func TestInjectOpenCodeMCPConfigErrors(t *testing.T) {
	t.Run("invalid root json", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		xdg := filepath.Join(home, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)

		configPath := filepath.Join(xdg, "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		if err := os.WriteFile(configPath, []byte("{"), 0644); err != nil {
			t.Fatalf("write config: %v", err)
		}

		err := injectOpenCodeMCP()
		if err == nil || !strings.Contains(err.Error(), "parse config") {
			t.Fatalf("expected parse config error, got %v", err)
		}
	})

	t.Run("invalid mcp block", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		xdg := filepath.Join(home, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)

		configPath := filepath.Join(xdg, "opencode", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		if err := os.WriteFile(configPath, []byte(`{"mcp":"nope"}`), 0644); err != nil {
			t.Fatalf("write config: %v", err)
		}

		err := injectOpenCodeMCP()
		if err == nil || !strings.Contains(err.Error(), "parse mcp block") {
			t.Fatalf("expected parse mcp block error, got %v", err)
		}
	})

	t.Run("read error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		xdg := filepath.Join(home, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)

		configPath := filepath.Join(xdg, "opencode", "opencode.json")
		if err := os.MkdirAll(configPath, 0755); err != nil {
			t.Fatalf("create directory at config path: %v", err)
		}

		err := injectOpenCodeMCP()
		if err == nil || !strings.Contains(err.Error(), "read config") {
			t.Fatalf("expected read config error, got %v", err)
		}
	})

	t.Run("marshal engram entry error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		xdg := filepath.Join(home, "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)

		jsonMarshalFn = func(any) ([]byte, error) {
			return nil, errors.New("marshal entry boom")
		}

		err := injectOpenCodeMCP()
		if err == nil || !strings.Contains(err.Error(), "marshal engram entry") {
			t.Fatalf("expected marshal engram entry error, got %v", err)
		}
	})

	t.Run("only entry is serialized", func(t *testing.T) {
		resetSetupSeams(t)
		useIsolatedProfile(t)
		configPath := openCodeConfigPath()
		if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
			t.Fatal(err)
		}
		calls := 0
		jsonMarshalFn = func(v any) ([]byte, error) {
			calls++
			if calls > 1 {
				return nil, errors.New("must not serialize existing settings")
			}
			return json.Marshal(v)
		}
		jsonMarshalIndentFn = func(any, string, string) ([]byte, error) {
			return nil, errors.New("must not reformat config")
		}
		if err := injectOpenCodeMCP(); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatalf("entry marshals = %d, want 1", calls)
		}
	})
}

func TestDefaultRunCommandExecutes(t *testing.T) {
	resetSetupSeams(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	out, err := runCommand(executable, "-test.run=^TestRunCommandHelperProcess$", "--", "setup-command-helper", "ok")
	if err != nil {
		t.Fatalf("expected default runCommand to execute, got %v", err)
	}
	if string(out) != "ok" {
		t.Fatalf("unexpected output: %q", string(out))
	}
}

func TestRunCommandHelperProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "setup-command-helper" && i+1 < len(os.Args) {
			fmt.Print(os.Args[i+1])
			os.Exit(0)
		}
	}
}

func TestInstallClaudeCodeRequiresHookDependencies(t *testing.T) {
	tests := []struct {
		name    string
		missing string
	}{
		{name: "jq missing", missing: "jq"},
		{name: "curl missing", missing: "curl"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetSetupSeams(t)
			lookPathFn = func(file string) (string, error) {
				if file == tt.missing {
					return "", errors.New("not found")
				}
				return "/test/" + file, nil
			}
			runCommand = func(string, ...string) ([]byte, error) {
				t.Fatal("Claude plugin installation must not run when a hook dependency is unavailable")
				return nil, nil
			}

			_, err := installClaudeCode()
			if err == nil {
				t.Fatalf("expected missing %s error", tt.missing)
			}
			if !strings.Contains(err.Error(), tt.missing) || !strings.Contains(err.Error(), "PATH") || !strings.Contains(err.Error(), "rerun") {
				t.Fatalf("expected actionable missing %s error, got %v", tt.missing, err)
			}
		})
	}
}

func TestInstallClaudeCodeBranches(t *testing.T) {
	t.Run("cli missing", func(t *testing.T) {
		resetSetupSeams(t)
		lookPathFn = func(string) (string, error) {
			return "", errors.New("not found")
		}

		_, err := installClaudeCode()
		if err == nil || !strings.Contains(err.Error(), "claude CLI not found") {
			t.Fatalf("expected not found error, got %v", err)
		}
	})

	t.Run("marketplace add hard failure", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		lookPathFn = func(string) (string, error) { return "claude", nil }
		runCommand = func(string, ...string) ([]byte, error) {
			return []byte("permission denied"), errors.New("exit 1")
		}

		_, err := installClaudeCode()
		if err == nil || !strings.Contains(err.Error(), "marketplace add failed") {
			t.Fatalf("expected marketplace add failure, got %v", err)
		}
	})

	t.Run("marketplace already then install success", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		lookPathFn = func(string) (string, error) { return "claude", nil }
		writeClaudeCodeUserMCPFn = func(claudeSetupRunner) error { return nil }
		calls := 0
		runCommand = func(_ string, args ...string) ([]byte, error) {
			calls++
			if calls == 1 {
				if strings.Join(args, " ") != "plugin marketplace add "+claudeCodeMarketplace {
					t.Fatalf("unexpected first command args: %q", strings.Join(args, " "))
				}
				return []byte("already added"), errors.New("exit 1")
			}
			if strings.Join(args, " ") != "plugin install engram" {
				t.Fatalf("unexpected second command args: %q", strings.Join(args, " "))
			}
			return []byte("installed"), nil
		}

		result, err := installClaudeCode()
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		if result.Agent != "claude-code" {
			t.Fatalf("unexpected agent: %q", result.Agent)
		}
		// Claude CLI owns the registration write, so setup reports no local files.
		if result.Files != 0 {
			t.Fatalf("expected 0 local files when Claude registration succeeds, got %d", result.Files)
		}
		if !result.MCPConfigured {
			t.Fatal("expected successful user MCP write to report MCP configuration")
		}
		// Destination should point to Claude's configuration directory, not be empty.
		expectedDir := filepath.Join(home, ".claude")
		if result.Destination != expectedDir {
			t.Fatalf("expected destination %q, got %q", expectedDir, result.Destination)
		}
	})

	t.Run("install hard failure", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		lookPathFn = func(string) (string, error) { return "claude", nil }
		writeClaudeCodeUserMCPFn = func(claudeSetupRunner) error { return nil }
		calls := 0
		runCommand = func(string, ...string) ([]byte, error) {
			calls++
			if calls == 1 {
				return []byte("ok"), nil
			}
			return []byte("network failure"), errors.New("exit 1")
		}

		_, err := installClaudeCode()
		if err == nil || !strings.Contains(err.Error(), "plugin install failed") {
			t.Fatalf("expected plugin install failure, got %v", err)
		}
	})

	for _, installErr := range []error{nil, errors.New("exit 1")} {
		t.Run(fmt.Sprintf("already installed updates exit=%v", installErr), func(t *testing.T) {
			resetSetupSeams(t)
			useTestHome(t)
			lookPathFn = func(string) (string, error) { return "claude", nil }
			mcpCalls := 0
			writeClaudeCodeUserMCPFn = func(claudeSetupRunner) error { mcpCalls++; return nil }
			var commands []string
			runCommand = func(_ string, args ...string) ([]byte, error) {
				commands = append(commands, strings.Join(args, " "))
				if len(commands) == 2 {
					return []byte("Plugin already installed"), installErr
				}
				return []byte("ok"), nil
			}
			result, err := installClaudeCode()
			if err != nil || result == nil || !result.MCPConfigured {
				t.Fatalf("expected configured success, got %#v, %v", result, err)
			}
			want := []string{"plugin marketplace add " + claudeCodeMarketplace, "plugin install engram", "plugin marketplace update engram", "plugin update engram@engram --scope user"}
			if !reflect.DeepEqual(commands, want) || mcpCalls != 1 {
				t.Fatalf("commands=%v MCP calls=%d, want %v and 1", commands, mcpCalls, want)
			}
		})
	}

	for _, failAt := range []int{3, 4} {
		t.Run(fmt.Sprintf("update failure command %d", failAt), func(t *testing.T) {
			resetSetupSeams(t)
			useTestHome(t)
			lookPathFn = func(string) (string, error) { return "claude", nil }
			writeClaudeCodeUserMCPFn = func(claudeSetupRunner) error {
				t.Fatal("MCP registration must not run after update failure")
				return nil
			}
			var commands []string
			runCommand = func(_ string, args ...string) ([]byte, error) {
				commands = append(commands, strings.Join(args, " "))
				if len(commands) == 2 {
					return []byte("already installed"), nil
				}
				if len(commands) == failAt {
					return []byte("already cached: network failure"), errors.New("exit 1")
				}
				return []byte("ok"), nil
			}
			result, err := installClaudeCode()
			wantError := "plugin update failed: already cached: network failure"
			if failAt == 3 {
				wantError = "marketplace update failed: already cached: network failure"
			}
			if result != nil || err == nil || err.Error() != wantError {
				t.Fatalf("result=%#v error=%v, want nil and %q", result, err, wantError)
			}
			want := []string{"plugin marketplace add " + claudeCodeMarketplace, "plugin install engram", "plugin marketplace update engram", "plugin update engram@engram --scope user"}
			if !reflect.DeepEqual(commands, want[:failAt]) {
				t.Fatalf("commands=%v, want %v", commands, want[:failAt])
			}
		})
	}

	t.Run("user mcp write failure is non-fatal", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		lookPathFn = func(string) (string, error) { return "claude", nil }
		runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }
		writeClaudeCodeUserMCPFn = func(claudeSetupRunner) error { return errors.New("disk full") }

		result, err := installClaudeCode()
		if err != nil {
			t.Fatalf("user MCP write failure should be non-fatal, got %v", err)
		}
		// files == 0 when writeClaudeCodeUserMCP fails
		if result.Files != 0 {
			t.Fatalf("expected 0 files when user MCP write fails, got %d", result.Files)
		}
		if result.MCPConfigured {
			t.Fatal("expected failed user MCP write to remain unconfigured")
		}
	})
}

func TestVerifyClaudeCodeSlimCapability(t *testing.T) {
	verified := `{"plugins":[{"name":"engram","version":"0.1.1","enabled":true,"marketplace":"engram"}]}`
	current := `[{"name":"engram@engram","version":"0.1.2","enabled":true,"marketplace":"Gentleman-Programming/engram"}]`

	tests := []struct {
		name    string
		output  string
		runErr  error
		wantErr bool
	}{
		{name: "supported floor", output: verified},
		{name: "supported current array", output: current},
		{name: "old version", output: `{"plugins":[{"name":"engram","version":"0.1.0","enabled":true,"marketplace":"engram"}]}`, wantErr: true},
		{name: "command failure", runErr: errors.New("unknown flag: --json"), wantErr: true},
		{name: "malformed JSON", output: `{`, wantErr: true},
		{name: "missing plugin", output: `{"plugins":[]}`, wantErr: true},
		{name: "unrelated plugin name", output: `{"plugins":[{"name":"other","version":"0.1.2","enabled":true,"marketplace":"engram"}]}`, wantErr: true},
		{name: "wrong marketplace", output: `{"plugins":[{"name":"engram","version":"0.1.2","enabled":true,"marketplace":"other"}]}`, wantErr: true},
		{name: "disabled plugin", output: `{"plugins":[{"name":"engram","version":"0.1.2","enabled":false,"marketplace":"engram"}]}`, wantErr: true},
		{name: "missing enabled", output: `{"plugins":[{"name":"engram","version":"0.1.2","marketplace":"engram"}]}`, wantErr: true},
		{name: "ambiguous plugins", output: `{"plugins":[{"name":"engram","version":"0.1.2","enabled":true,"marketplace":"engram"},{"name":"engram","version":"0.1.2","enabled":true,"marketplace":"engram"}]}`, wantErr: true},
		{name: "invalid version", output: `{"plugins":[{"name":"engram","version":"current","enabled":true,"marketplace":"engram"}]}`, wantErr: true},
		{name: "floor prerelease", output: `{"plugins":[{"name":"engram","version":"0.1.1-beta.1","enabled":true,"marketplace":"engram"}]}`, wantErr: true},
		{name: "malformed suffix", output: `{"plugins":[{"name":"engram","version":"0.1.1+","enabled":true,"marketplace":"engram"}]}`, wantErr: true},
		{name: "missing marketplace", output: `{"plugins":[{"name":"engram","version":"0.1.2","enabled":true}]}`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetSetupSeams(t)
			lookPathFn = func(string) (string, error) { return "/test/claude", nil }
			calls := 0
			runCommandWithContext = func(_ context.Context, name string, args ...string) ([]byte, error) {
				calls++
				if name != "/test/claude" || !reflect.DeepEqual(args, []string{"plugin", "list", "--json"}) {
					t.Fatalf("command = %q %q, want claude plugin list --json", name, args)
				}
				return []byte(tt.output), tt.runErr
			}

			err := VerifyClaudeCodeSlimCapability()
			if (err != nil) != tt.wantErr {
				t.Fatalf("VerifyClaudeCodeSlimCapability() error = %v, wantErr %v", err, tt.wantErr)
			}
			if calls != 1 {
				t.Fatalf("claude plugin list invocations = %d, want 1", calls)
			}
		})
	}
}

func TestVerifyClaudeCodeSlimCapabilityProbeBounds(t *testing.T) {
	resetSetupSeams(t)
	lookPathFn = func(string) (string, error) { return "", errors.New("not found") }
	runCommandWithContext = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("probe must not run")
		return nil, nil
	}
	if err := VerifyClaudeCodeSlimCapability(); err == nil {
		t.Fatal("expected missing Claude error")
	}
	lookPathFn = func(string) (string, error) { return "/test/claude", nil }
	runCommandWithContext = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("probe context has no deadline")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := VerifyClaudeCodeSlimCapability(); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want timeout", err)
	}
}

func TestParseClaudeCodePluginVersion(t *testing.T) {
	tests := []struct {
		version        string
		wantPrerelease bool
		wantValid      bool
		wantFloor      bool
	}{
		{version: "0.1.1", wantValid: true, wantFloor: true},
		{version: "0.1.1+build.7", wantValid: true, wantFloor: true},
		{version: "0.1.2-rc.1", wantPrerelease: true, wantValid: true, wantFloor: true},
		{version: "0.1.1-beta.1", wantPrerelease: true, wantValid: true},
		{version: "0.1.1-"},
		{version: "0.1.1+"},
		{version: "0.1.1+bad+extra"},
		{version: "0.1.1-beta..1"},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			_, prerelease, valid := parseClaudeCodePluginVersion(tt.version)
			if prerelease != tt.wantPrerelease || valid != tt.wantValid || meetsClaudeCodeSlimPluginFloor(tt.version) != tt.wantFloor {
				t.Fatalf("parseClaudeCodePluginVersion(%q) = prerelease %v, valid %v; floor %v", tt.version, prerelease, valid, meetsClaudeCodeSlimPluginFloor(tt.version))
			}
		})
	}
}

// ─── Issue #100: Windows PATH fix ────────────────────────────────────────────

func TestResolveEngramCommand(t *testing.T) {
	t.Run("unix returns absolute path from os.Executable", func(t *testing.T) {
		resetSetupSeams(t)
		runtimeGOOS = "linux"
		osExecutable = func() (string, error) { return "/usr/local/bin/engram", nil }

		got := resolveEngramCommand()
		// EvalSymlinks on a non-existent path returns an error, so the result
		// is the raw os.Executable() value.
		if got == "engram" {
			t.Fatalf("expected absolute path on unix, got bare 'engram'")
		}
		if !strings.Contains(got, "engram") {
			t.Fatalf("expected engram in path, got %q", got)
		}
	})

	t.Run("darwin returns absolute path from os.Executable", func(t *testing.T) {
		resetSetupSeams(t)
		runtimeGOOS = "darwin"
		osExecutable = func() (string, error) { return "/opt/homebrew/bin/engram", nil }

		got := resolveEngramCommand()
		if got == "engram" {
			t.Fatalf("expected absolute path on darwin, got bare 'engram'")
		}
		if !strings.Contains(got, "engram") {
			t.Fatalf("expected engram in path, got %q", got)
		}
	})

	t.Run("windows returns absolute path", func(t *testing.T) {
		resetSetupSeams(t)
		runtimeGOOS = "windows"
		osExecutable = func() (string, error) { return `C:\Users\user\bin\engram.exe`, nil }

		got := resolveEngramCommand()
		// EvalSymlinks may change the path on real OS but in tests it should
		// either equal the input or the resolved form — either way not bare "engram"
		if got == "engram" {
			t.Fatalf("expected absolute path on windows, got bare 'engram'")
		}
		if !strings.Contains(got, "engram") {
			t.Fatalf("expected engram in path, got %q", got)
		}
	})

	t.Run("executable error falls back to bare name on all platforms", func(t *testing.T) {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			t.Run(goos, func(t *testing.T) {
				resetSetupSeams(t)
				runtimeGOOS = goos
				osExecutable = func() (string, error) { return "", errors.New("no executable") }

				if got := resolveEngramCommand(); got != "engram" {
					t.Fatalf("expected fallback to bare 'engram', got %q", got)
				}
			})
		}
	})
}

// TestResolveEngramCommandHomebrewCellar guards against baking a versioned
// Homebrew/Linuxbrew Cellar path into MCP client configs. Such paths (e.g.
// .../Cellar/engram/1.16.1/bin/engram) are removed on `brew upgrade`, leaving
// OpenCode/Codex with a stale command that fails to spawn (ENOENT). The command
// must resolve to the stable <brew-prefix>/bin/engram symlink when present. When
// that launcher is absent but os.Executable() supplied an absolute executable,
// resolveEngramCommand preserves that original path to avoid a PATH-dependent
// command. canonicalEngramCommand retains its bare "engram" fallback; the shared
// resolver applies the absolute-path preservation policy.
func TestResolveEngramCommandHomebrewCellar(t *testing.T) {
	cases := []struct {
		name         string
		exe          string
		stableOnDisk string // stable symlink present on disk; "" means none
		want         string
	}{
		{
			name:         "linuxbrew cellar maps to stable bin symlink",
			exe:          "/home/linuxbrew/.linuxbrew/Cellar/engram/1.16.1/bin/engram",
			stableOnDisk: "/home/linuxbrew/.linuxbrew/bin/engram",
			want:         "/home/linuxbrew/.linuxbrew/bin/engram",
		},
		{
			name:         "macos arm cellar maps to stable bin symlink",
			exe:          "/opt/homebrew/Cellar/engram/1.16.1/bin/engram",
			stableOnDisk: "/opt/homebrew/bin/engram",
			want:         "/opt/homebrew/bin/engram",
		},
		{
			name:         "macos intel cellar maps to stable bin symlink",
			exe:          "/usr/local/Cellar/engram/1.16.1/bin/engram",
			stableOnDisk: "/usr/local/bin/engram",
			want:         "/usr/local/bin/engram",
		},
		{
			name:         "non-cellar absolute path is preserved",
			exe:          "/opt/engram/bin/engram",
			stableOnDisk: "",
			want:         "/opt/engram/bin/engram",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetSetupSeams(t)
			osExecutable = func() (string, error) { return tc.exe, nil }
			statFn = func(name string) (os.FileInfo, error) {
				if tc.stableOnDisk != "" && filepath.ToSlash(name) == tc.stableOnDisk {
					return nil, nil // exists
				}
				return nil, os.ErrNotExist
			}

			// Normalize separators so the comparison holds on Windows runners,
			// where resolveEngramCommand returns OS-native separators via
			// filepath.FromSlash while tc.want is written with forward slashes.
			if got := filepath.ToSlash(resolveEngramCommand()); got != tc.want {
				t.Fatalf("resolveEngramCommand() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("cellar path with missing stable symlink preserves absolute executable", func(t *testing.T) {
		resetSetupSeams(t)

		prefix := t.TempDir()
		exe := filepath.Join(prefix, "Cellar", "engram", "1.16.1", "bin", "engram")
		if err := os.MkdirAll(filepath.Dir(exe), 0755); err != nil {
			t.Fatalf("create Cellar executable directory: %v", err)
		}
		if err := os.WriteFile(exe, []byte("engram"), 0755); err != nil {
			t.Fatalf("write Cellar executable: %v", err)
		}
		if !filepath.IsAbs(exe) {
			t.Fatalf("expected absolute Cellar executable, got %q", exe)
		}
		osExecutable = func() (string, error) { return exe, nil }

		if got := resolveEngramCommand(); got != exe {
			t.Fatalf("resolveEngramCommand() = %q, want original absolute executable %q", got, exe)
		}
	})
}

// TestResolveEngramCommandMiseInstall guards against baking a versioned mise
// install path (<mise-data-dir>/installs/engram/<version>/engram) into MCP
// client configs. `mise up` plus `mise prune` removes superseded version
// directories, leaving a stale command that fails to spawn (ENOENT). The
// command must resolve to the stable <mise-data-dir>/shims/engram shim when
// present. When that launcher is absent but os.Executable() supplied an
// absolute executable, resolveEngramCommand preserves that original path to
// avoid a PATH-dependent command; canonicalEngramCommand retains its bare
// "engram" fallback, asserted in TestCanonicalEngramCommand.
func TestResolveEngramCommandMiseInstall(t *testing.T) {
	t.Setenv("MISE_SHIMS_DIR", "")
	cases := []struct {
		name       string
		exe        string
		shimOnDisk string // stable shim present on disk; "" means none
		want       string
	}{
		{
			name:       "default mise data dir maps to stable shim",
			exe:        "/home/u/.local/share/mise/installs/engram/2.1.0/engram",
			shimOnDisk: "/home/u/.local/share/mise/shims/engram",
			want:       "/home/u/.local/share/mise/shims/engram",
		},
		{
			name:       "custom mise data dir maps to stable shim",
			exe:        "/opt/mise-data/installs/engram/2.1.0/engram",
			shimOnDisk: "/opt/mise-data/shims/engram",
			want:       "/opt/mise-data/shims/engram",
		},
		{
			name:       "legacy home mise dir maps to stable shim",
			exe:        "/home/u/.mise/installs/engram/2.1.0/engram",
			shimOnDisk: "/home/u/.mise/shims/engram",
			want:       "/home/u/.mise/shims/engram",
		},
		{
			name:       "non-mise absolute path is preserved",
			exe:        "/opt/engram/bin/engram",
			shimOnDisk: "",
			want:       "/opt/engram/bin/engram",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetSetupSeams(t)
			if runtime.GOOS == "windows" {
				t.Skip("POSIX fixture; native Windows cases run separately")
			}
			osExecutable = func() (string, error) { return tc.exe, nil }
			statFn = func(name string) (os.FileInfo, error) {
				if tc.shimOnDisk != "" && filepath.ToSlash(name) == tc.shimOnDisk {
					return nil, nil // exists
				}
				return nil, os.ErrNotExist
			}

			// Normalize separators so the comparison holds on Windows runners,
			// where resolveEngramCommand returns OS-native separators via
			// filepath.FromSlash while tc.want is written with forward slashes.
			if got := filepath.ToSlash(resolveEngramCommand()); got != tc.want {
				t.Fatalf("resolveEngramCommand() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("configured shim and invalid settings", func(t *testing.T) {
		for _, tc := range []struct {
			name, output string
			err          error
			override     bool
			wantCustom   bool
		}{
			{"global setting", "custom", nil, false, true},
			{"relative setting", "relative/shims\n", nil, false, false},
			{"warning output", "warning\ncustom\n", nil, false, false},
			{"failed query", "custom", os.ErrNotExist, false, false},
			{"environment wins", "custom", nil, true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetSetupSeams(t)
				root := t.TempDir()
				exe := filepath.Join(root, "installs", "engram", "2.1.0", "engram")
				custom := filepath.Join(t.TempDir(), "shims")
				fallback := filepath.Join(root, "shims", "engram")
				if tc.override {
					t.Setenv("MISE_SHIMS_DIR", filepath.Join(t.TempDir(), "override"))
				}
				runCommand = func(name string, args ...string) ([]byte, error) {
					if name != "mise" || !reflect.DeepEqual(args, []string{"settings", "get", "shims_dir"}) {
						t.Fatalf("unexpected command: %s %v", name, args)
					}
					if tc.output == "custom" {
						return []byte(custom + "\n"), tc.err
					}
					if tc.output == "warning\ncustom\n" {
						return []byte("warning\n" + custom + "\n"), tc.err
					}
					return []byte(tc.output), tc.err
				}
				statFn = func(name string) (os.FileInfo, error) {
					if name == fallback || name == filepath.Join(custom, "engram") || name == filepath.Join(os.Getenv("MISE_SHIMS_DIR"), "engram") {
						return nil, nil
					}
					return nil, os.ErrNotExist
				}
				want := fallback
				if tc.wantCustom {
					want = filepath.Join(custom, "engram")
				}
				if tc.override {
					want = filepath.Join(os.Getenv("MISE_SHIMS_DIR"), "engram")
					runCommand = func(string, ...string) ([]byte, error) {
						t.Fatal("environment must bypass mise query")
						return nil, nil
					}
				}
				if got := canonicalEngramCommand(exe); got != want {
					t.Fatalf("canonicalEngramCommand() = %q, want %q", got, want)
				}
			})
		}
	})

	t.Run("absolute override selects relocated shim", func(t *testing.T) {
		resetSetupSeams(t)
		root := t.TempDir()
		exe := filepath.Join(root, "installs", "engram", "2.1.0", "engram")
		shim := filepath.Join(t.TempDir(), "engram")
		t.Setenv("MISE_SHIMS_DIR", filepath.Dir(shim))
		osExecutable = func() (string, error) { return exe, nil }
		statFn = func(name string) (os.FileInfo, error) {
			if name == shim {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}
		if got := resolveEngramCommand(); got != shim {
			t.Fatalf("resolveEngramCommand() = %q, want %q", got, shim)
		}
	})

	t.Run("mise install with absent shim preserves absolute executable", func(t *testing.T) {
		resetSetupSeams(t)

		prefix := t.TempDir()
		exe := filepath.Join(prefix, "installs", "engram", "2.1.0", "engram")
		if err := os.MkdirAll(filepath.Dir(exe), 0755); err != nil {
			t.Fatalf("create mise install directory: %v", err)
		}
		if err := os.WriteFile(exe, []byte("engram"), 0755); err != nil {
			t.Fatalf("write mise install executable: %v", err)
		}
		osExecutable = func() (string, error) { return exe, nil }

		if got := resolveEngramCommand(); got != exe {
			t.Fatalf("resolveEngramCommand() = %q, want original absolute executable %q", got, exe)
		}
	})
}

// TestCanonicalEngramCommand proves the canonicalization helper derives the
// command from an already-resolved executable path (no second osExecutable()
// call) and keeps Homebrew mapping behavior identical to resolveEngramCommand.
// This guards the atomic single-executable-result contract shared by
// writeClaudeCodeUserMCP after the issue #461 refactor.
func TestCanonicalEngramCommand(t *testing.T) {
	t.Setenv("MISE_SHIMS_DIR", "")
	t.Run("windows drive-rooted mise shim", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("requires native Windows paths")
		}
		resetSetupSeams(t)
		root := filepath.Join(t.TempDir(), "mise")
		exe := filepath.Join(root, "installs", "engram", "2.1.0", "engram.exe")
		shim := filepath.Join(root, "shims", "engram.exe")
		statFn = func(name string) (os.FileInfo, error) {
			if name == shim {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}
		if got := canonicalEngramCommand(exe); got != shim {
			t.Fatalf("canonicalEngramCommand(%q) = %q, want %q", exe, got, shim)
		}
		osExecutable = func() (string, error) { return exe, nil }
		if got := resolveEngramCommand(); got != shim {
			t.Fatalf("resolveEngramCommand() = %q, want %q", got, shim)
		}
		override := filepath.Join(t.TempDir(), "relocated")
		t.Setenv("MISE_SHIMS_DIR", override)
		custom := filepath.Join(override, "engram.exe")
		statFn = func(name string) (os.FileInfo, error) {
			if name == custom {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}
		if got := resolveEngramCommand(); got != custom {
			t.Fatalf("resolveEngramCommand() = %q, want override %q", got, custom)
		}
	})

	cases := []struct {
		name         string
		exe          string
		stableOnDisk string // stable symlink present on disk; "" means none
		want         string
	}{
		{
			name:         "linuxbrew cellar maps to stable bin symlink",
			exe:          "/home/linuxbrew/.linuxbrew/Cellar/engram/1.20.0/bin/engram",
			stableOnDisk: "/home/linuxbrew/.linuxbrew/bin/engram",
			want:         "/home/linuxbrew/.linuxbrew/bin/engram",
		},
		{
			name:         "macos arm cellar maps to stable bin symlink",
			exe:          "/opt/homebrew/Cellar/engram/1.20.0/bin/engram",
			stableOnDisk: "/opt/homebrew/bin/engram",
			want:         "/opt/homebrew/bin/engram",
		},
		{
			name:         "mise install maps to stable shim",
			exe:          "/home/u/.local/share/mise/installs/engram/2.1.0/engram",
			stableOnDisk: "/home/u/.local/share/mise/shims/engram",
			want:         "/home/u/.local/share/mise/shims/engram",
		},
		{
			name:         "custom mise data dir maps to stable shim",
			exe:          "/opt/mise-data/installs/engram/2.1.0/engram",
			stableOnDisk: "/opt/mise-data/shims/engram",
			want:         "/opt/mise-data/shims/engram",
		},
		{
			name:         "mise install with missing shim falls back to bare name",
			exe:          "/home/u/.local/share/mise/installs/engram/2.1.0/engram",
			stableOnDisk: "",
			want:         "engram",
		},
		{
			name:         "cellar with missing stable symlink falls back to bare name",
			exe:          "/opt/homebrew/Cellar/engram/1.20.0/bin/engram",
			stableOnDisk: "",
			want:         "engram",
		},
		{
			name:         "non-cellar absolute path is preserved",
			exe:          "/opt/engram/bin/engram",
			stableOnDisk: "",
			want:         "/opt/engram/bin/engram",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetSetupSeams(t)
			statFn = func(name string) (os.FileInfo, error) {
				if tc.stableOnDisk != "" && filepath.ToSlash(name) == tc.stableOnDisk {
					return nil, nil // exists
				}
				return nil, os.ErrNotExist
			}

			// canonicalEngramCommand must NOT call osExecutable: if it did,
			// the seam override below would make it return a sentinel path and
			// the assertion would fail. This proves the single-result contract.
			osExecutable = func() (string, error) {
				t.Fatal("canonicalEngramCommand must not call osExecutable")
				return "", nil
			}

			if runtime.GOOS == "windows" {
				t.Skip("POSIX fixture; native Windows cases run separately")
			}
			got := canonicalEngramCommand(tc.exe)
			if filepath.ToSlash(got) != tc.want {
				t.Fatalf("canonicalEngramCommand(%q) = %q, want %q", tc.exe, got, tc.want)
			}
		})
	}
}

// TestClaudeCodeConfigRootHonorsClaudeConfigDir verifies claudeCodeConfigRoot's CLAUDE_CONFIG_DIR override (issue #1081).
func TestClaudeCodeConfigRootHonorsClaudeConfigDir(t *testing.T) {
	const fakeHome = "/home/tester"

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	absDir := filepath.Join(t.TempDir(), "custom-config")

	tests := []struct {
		name   string
		envSet bool
		env    string
		want   string
	}{
		{name: "unset", envSet: false, want: filepath.Join(fakeHome, ".claude")},
		{name: "empty string", envSet: true, env: "", want: filepath.Join(fakeHome, ".claude")},
		{name: "whitespace only", envSet: true, env: "   \t  ", want: filepath.Join(fakeHome, ".claude")},
		{name: "absolute path", envSet: true, env: absDir, want: absDir},
		{name: "relative path", envSet: true, env: filepath.Join("relative", "claude-config"), want: filepath.Join(cwd, "relative", "claude-config")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envSet {
				t.Setenv("CLAUDE_CONFIG_DIR", tt.env)
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", "")
				if err := os.Unsetenv("CLAUDE_CONFIG_DIR"); err != nil {
					t.Fatalf("os.Unsetenv: %v", err)
				}
			}

			if got := claudeCodeConfigRoot(fakeHome); got != tt.want {
				t.Fatalf("claudeCodeConfigRoot(%q) = %q, want %q", fakeHome, got, tt.want)
			}
		})
	}
}

// assertClaudeCodeWritesUnderRoot verifies writeClaudeCodeUserMCP,
// EnsureClaudeCodeUserMCP, and AddClaudeCodeAllowlist all wrote under root
// (not under the stubbed HOME) with the expected content shape.
func assertClaudeCodeWritesUnderRoot(t *testing.T, root, executable string) {
	t.Helper()

	mcpRaw, err := os.ReadFile(filepath.Join(root, "mcp", "engram.json"))
	if err != nil {
		t.Fatalf("read mcp config under root: %v", err)
	}
	var mcpCfg map[string]any
	if err := json.Unmarshal(mcpRaw, &mcpCfg); err != nil {
		t.Fatalf("parse mcp config: %v", err)
	}
	if mcpCfg["command"] != executable {
		t.Fatalf("expected mcp command %q, got %#v", executable, mcpCfg["command"])
	}
	args, ok := mcpCfg["args"].([]any)
	if !ok || len(args) != 2 || args[0] != "mcp" || args[1] != "--tools=agent" {
		t.Fatalf("expected args [mcp --tools=agent], got %#v", mcpCfg["args"])
	}

	settingsRaw, err := os.ReadFile(filepath.Join(root, "settings.json"))
	if err != nil {
		t.Fatalf("read settings under root: %v", err)
	}
	var settingsCfg map[string]any
	if err := json.Unmarshal(settingsRaw, &settingsCfg); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	perms, ok := settingsCfg["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("expected permissions object in settings, got %#v", settingsCfg["permissions"])
	}
	allow, ok := perms["allow"].([]any)
	if !ok || len(allow) != len(claudeCodeMCPTools) {
		t.Fatalf("expected %d allowlisted tools, got %#v", len(claudeCodeMCPTools), perms["allow"])
	}
	for i, tool := range claudeCodeMCPTools {
		if allow[i] != tool {
			t.Fatalf("expected tool %q at index %d, got %q", tool, i, allow[i])
		}
	}
}

// TestGeminiInjectUsesAbsolutePath verifies that injectGeminiMCP writes the
// absolute binary path from os.Executable() on all platforms (issue #113).
func TestGeminiInjectUsesAbsolutePath(t *testing.T) {
	for _, tc := range []struct {
		goos string
		exe  string
	}{
		{"windows", `C:\Users\user\bin\engram.exe`},
		{"linux", "/usr/local/bin/engram"},
		{"darwin", "/opt/homebrew/bin/engram"},
	} {
		t.Run(tc.goos+" uses absolute path", func(t *testing.T) {
			resetSetupSeams(t)
			runtimeGOOS = tc.goos
			osExecutable = func() (string, error) { return tc.exe, nil }

			configPath := filepath.Join(t.TempDir(), "settings.json")
			if err := injectGeminiMCP(configPath); err != nil {
				t.Fatalf("injectGeminiMCP failed: %v", err)
			}

			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("read config: %v", err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatalf("parse config: %v", err)
			}
			mcpServers := cfg["mcpServers"].(map[string]any)
			engram := mcpServers["engram"].(map[string]any)
			cmd := engram["command"].(string)
			if cmd == "engram" {
				t.Fatalf("expected absolute path on %s, got bare 'engram'", tc.goos)
			}
			if !strings.Contains(cmd, "engram") {
				t.Fatalf("expected engram in command path, got %q", cmd)
			}
		})
	}

	t.Run("fallback to bare engram when os.Executable fails", func(t *testing.T) {
		resetSetupSeams(t)
		runtimeGOOS = "linux"
		osExecutable = func() (string, error) { return "", errors.New("no executable") }

		configPath := filepath.Join(t.TempDir(), "settings.json")
		if err := injectGeminiMCP(configPath); err != nil {
			t.Fatalf("injectGeminiMCP failed: %v", err)
		}

		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("parse config: %v", err)
		}
		mcpServers := cfg["mcpServers"].(map[string]any)
		engram := mcpServers["engram"].(map[string]any)
		if got := engram["command"]; got != "engram" {
			t.Fatalf("expected bare 'engram' fallback, got %#v", got)
		}
	})
}

// TestCodexBlockUsesAbsolutePath verifies codexEngramBlockStr() always bakes
// in the absolute binary path from os.Executable() (issue #113).
func TestCodexBlockUsesAbsolutePath(t *testing.T) {
	for _, tc := range []struct {
		goos string
		exe  string
		want string
	}{
		{"windows", `C:\Users\user\bin\engram.exe`, `C:\Users\user\bin\engram.exe`},
		{"linux", "/usr/local/bin/engram", "/usr/local/bin/engram"},
		{"darwin", "/opt/homebrew/bin/engram", "/opt/homebrew/bin/engram"},
	} {
		t.Run(tc.goos+" uses absolute path in codex block", func(t *testing.T) {
			resetSetupSeams(t)
			runtimeGOOS = tc.goos
			osExecutable = func() (string, error) { return tc.exe, nil }

			command, err := codexEngramCommand()
			if err != nil {
				t.Fatalf("resolve Codex command: %v", err)
			}
			block := codexEngramBlockStr(command)
			if !strings.Contains(block, "[mcp_servers.engram]") {
				t.Fatalf("expected mcp_servers.engram header, got:\n%s", block)
			}
			if !strings.Contains(block, `args = ["mcp", "--tools=agent"]`) {
				t.Fatalf("expected args in codex block, got:\n%s", block)
			}
			if block == codexEngramBlock {
				t.Fatalf("expected absolute path, got bare-engram fallback block:\n%s", block)
			}
		})
	}

	t.Run("falls back to bare engram when os.Executable fails", func(t *testing.T) {
		resetSetupSeams(t)
		runtimeGOOS = "linux"
		osExecutable = func() (string, error) { return "", errors.New("no executable") }

		command, err := codexEngramCommand()
		if err != nil {
			t.Fatalf("resolve non-Windows Codex fallback: %v", err)
		}
		block := codexEngramBlockStr(command)
		if !strings.Contains(block, `command = "engram"`) {
			t.Fatalf("expected bare engram fallback in codex block, got:\n%s", block)
		}
	})
}

func TestPathHelpersAcrossOSVariants(t *testing.T) {
	resetSetupSeams(t)
	userHomeDir = func() (string, error) { return "/home/tester", nil }
	codexWant := ""
	if filepath.IsAbs("/home/tester") {
		codexWant = filepath.Join("/home/tester", ".codex", "config.toml")
	}

	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", "")
	t.Setenv("CODEX_HOME", "")

	runtimeGOOS = "linux"
	if got := openCodeConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "opencode.json") {
		t.Fatalf("unexpected linux openCodeConfigPath: %s", got)
	}
	if got := openCodeTUIConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "tui.json") {
		t.Fatalf("unexpected linux openCodeTUIConfigPath: %s", got)
	}
	if got := openCodePluginDir(); got != filepath.Join("/home/tester", ".config", "opencode", "plugins") {
		t.Fatalf("unexpected linux openCodePluginDir: %s", got)
	}
	if got := geminiConfigPath(); got != filepath.Join("/home/tester", ".gemini", "settings.json") {
		t.Fatalf("unexpected linux geminiConfigPath: %s", got)
	}
	if got := codexConfigPath(); got != codexWant {
		t.Fatalf("unexpected linux codexConfigPath: %s", got)
	}

	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got := openCodeConfigPath(); got != filepath.Join("/xdg", "opencode", "opencode.json") {
		t.Fatalf("unexpected linux xdg openCodeConfigPath: %s", got)
	}
	if got := openCodeTUIConfigPath(); got != filepath.Join("/xdg", "opencode", "tui.json") {
		t.Fatalf("unexpected linux xdg openCodeTUIConfigPath: %s", got)
	}
	if got := openCodePluginDir(); got != filepath.Join("/xdg", "opencode", "plugins") {
		t.Fatalf("unexpected linux xdg openCodePluginDir: %s", got)
	}

	runtimeGOOS = "windows"
	t.Setenv("APPDATA", "C:/AppData/Roaming")
	t.Setenv("XDG_CONFIG_HOME", "")
	// OpenCode uses ~/.config/opencode/ on ALL platforms, ignoring %APPDATA%
	if got := openCodeConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "opencode.json") {
		t.Fatalf("unexpected windows openCodeConfigPath: %s", got)
	}
	if got := openCodeTUIConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "tui.json") {
		t.Fatalf("unexpected windows openCodeTUIConfigPath: %s", got)
	}
	if got := openCodePluginDir(); got != filepath.Join("/home/tester", ".config", "opencode", "plugins") {
		t.Fatalf("unexpected windows openCodePluginDir: %s", got)
	}
	if got := geminiConfigPath(); got != filepath.Join("C:/AppData/Roaming", "gemini", "settings.json") {
		t.Fatalf("unexpected windows geminiConfigPath: %s", got)
	}
	if got := codexConfigPath(); got != codexWant {
		t.Fatalf("unexpected windows codexConfigPath: %s", got)
	}

	t.Setenv("APPDATA", "")
	// OpenCode still uses ~/.config/opencode/ even without APPDATA
	if got := openCodeConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "opencode.json") {
		t.Fatalf("unexpected windows fallback openCodeConfigPath: %s", got)
	}
	if got := openCodeTUIConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "tui.json") {
		t.Fatalf("unexpected windows fallback openCodeTUIConfigPath: %s", got)
	}
	if got := openCodePluginDir(); got != filepath.Join("/home/tester", ".config", "opencode", "plugins") {
		t.Fatalf("unexpected windows fallback openCodePluginDir: %s", got)
	}
	if got := geminiConfigPath(); got != filepath.Join("/home/tester", "AppData", "Roaming", "gemini", "settings.json") {
		t.Fatalf("unexpected windows fallback geminiConfigPath: %s", got)
	}
	if got := codexConfigPath(); got != codexWant {
		t.Fatalf("unexpected windows fallback codexConfigPath: %s", got)
	}

	runtimeGOOS = "plan9"
	if got := openCodeConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "opencode.json") {
		t.Fatalf("unexpected default openCodeConfigPath: %s", got)
	}
	if got := openCodeTUIConfigPath(); got != filepath.Join("/home/tester", ".config", "opencode", "tui.json") {
		t.Fatalf("unexpected default openCodeTUIConfigPath: %s", got)
	}
	if got := openCodePluginDir(); got != filepath.Join("/home/tester", ".config", "opencode", "plugins") {
		t.Fatalf("unexpected default openCodePluginDir: %s", got)
	}

	if got := geminiSystemPromptPath(); got != filepath.Join(filepath.Dir(geminiConfigPath()), "system.md") {
		t.Fatalf("unexpected gemini system prompt path: %s", got)
	}
	if got := geminiEnvPath(); got != filepath.Join(filepath.Dir(geminiConfigPath()), ".env") {
		t.Fatalf("unexpected gemini env path: %s", got)
	}
	if got := codexInstructionsPath(); got != filepath.Join(filepath.Dir(codexConfigPath()), "engram-instructions.md") {
		t.Fatalf("unexpected codex instructions path: %s", got)
	}
	if got := codexCompactPromptPath(); got != filepath.Join(filepath.Dir(codexConfigPath()), "engram-compact-prompt.md") {
		t.Fatalf("unexpected codex compact prompt path: %s", got)
	}
}

func TestCodexConfigPathPreservesUnixDefaultsAndOverride(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	t.Setenv("APPDATA", filepath.Join(t.TempDir(), "irrelevant"))
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			runtimeGOOS = goos
			for _, tt := range []struct{ name, value, want string }{
				{"default", "", filepath.Join(home, ".codex", "config.toml")},
				{"absolute override", t.TempDir(), ""},
				{"relative ignored", "relative-home", filepath.Join(home, ".codex", "config.toml")},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Setenv("CODEX_HOME", tt.value)
					want := tt.want
					if want == "" {
						want = filepath.Join(tt.value, "config.toml")
					}
					if got := codexConfigPath(); got != want {
						t.Fatalf("codexConfigPath() = %q, want %q", got, want)
					}
				})
			}
		})
	}
}

func TestInstallGeminiCLIErrorPropagation(t *testing.T) {
	t.Run("inject mcp fails", func(t *testing.T) {
		resetSetupSeams(t)
		injectGeminiMCPFn = func(string) error { return errors.New("inject failed") }

		_, err := installGeminiCLI()
		if err == nil || !strings.Contains(err.Error(), "inject failed") {
			t.Fatalf("expected inject failure, got %v", err)
		}
	})

	t.Run("write system prompt fails", func(t *testing.T) {
		resetSetupSeams(t)
		injectGeminiMCPFn = func(string) error { return nil }
		writeGeminiSystemPromptFn = func() error { return errors.New("prompt failed") }

		_, err := installGeminiCLI()
		if err == nil || !strings.Contains(err.Error(), "prompt failed") {
			t.Fatalf("expected system prompt failure, got %v", err)
		}
	})

}

func TestInstallCodexErrorPropagation(t *testing.T) {
	t.Run("write instruction files fails", func(t *testing.T) {
		resetSetupSeams(t)
		writeCodexMemoryInstructionFilesFn = func() (string, error) {
			return "", errors.New("instructions failed")
		}

		_, err := installCodex()
		if err == nil || !strings.Contains(err.Error(), "instructions failed") {
			t.Fatalf("expected instructions failure, got %v", err)
		}
	})

	t.Run("inject mcp fails", func(t *testing.T) {
		resetSetupSeams(t)
		writeCodexMemoryInstructionFilesFn = func() (string, error) { return "/tmp/instructions", nil }
		injectCodexMCPFn = func(string, string) error { return errors.New("mcp failed") }

		_, err := installCodex()
		if err == nil || !strings.Contains(err.Error(), "mcp failed") {
			t.Fatalf("expected mcp failure, got %v", err)
		}
	})

	t.Run("inject memory config fails", func(t *testing.T) {
		resetSetupSeams(t)
		writeCodexMemoryInstructionFilesFn = func() (string, error) { return "/tmp/instructions", nil }
		injectCodexMCPFn = func(string, string) error { return nil }
		injectCodexMemoryConfigFn = func(string) error { return errors.New("memory config failed") }

		_, err := installCodex()
		if err == nil || !strings.Contains(err.Error(), "memory config failed") {
			t.Fatalf("expected memory config failure, got %v", err)
		}
	})
}

func TestGeminiAndCodexHelpersErrorPaths(t *testing.T) {
	t.Run("injectGeminiMCP creates file from missing config", func(t *testing.T) {
		resetSetupSeams(t)
		// Force a known absolute path so the test is deterministic.
		osExecutable = func() (string, error) { return "/usr/local/bin/engram", nil }
		configPath := filepath.Join(t.TempDir(), "settings.json")

		if err := injectGeminiMCP(configPath); err != nil {
			t.Fatalf("injectGeminiMCP failed: %v", err)
		}

		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}

		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("parse config: %v", err)
		}

		mcpServers, ok := cfg["mcpServers"].(map[string]any)
		if !ok {
			t.Fatalf("expected mcpServers object")
		}
		engram, ok := mcpServers["engram"].(map[string]any)
		if !ok {
			t.Fatalf("expected engram server object")
		}
		// resolveEngramCommand() now returns absolute path on all platforms.
		cmd, ok := engram["command"].(string)
		if !ok || !strings.Contains(cmd, "engram") {
			t.Fatalf("expected command containing 'engram', got %#v", engram["command"])
		}
	})

	t.Run("injectGeminiMCP marshal entry error", func(t *testing.T) {
		resetSetupSeams(t)
		configPath := filepath.Join(t.TempDir(), "settings.json")
		jsonMarshalFn = func(any) ([]byte, error) {
			return nil, errors.New("marshal boom")
		}

		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "marshal engram entry") {
			t.Fatalf("expected marshal engram entry error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP marshal indent error", func(t *testing.T) {
		resetSetupSeams(t)
		configPath := filepath.Join(t.TempDir(), "settings.json")
		jsonMarshalIndentFn = func(any, string, string) ([]byte, error) {
			return nil, errors.New("indent boom")
		}

		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "marshal config") {
			t.Fatalf("expected marshal config error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP marshal mcpServers error", func(t *testing.T) {
		resetSetupSeams(t)
		configPath := filepath.Join(t.TempDir(), "settings.json")
		calls := 0
		jsonMarshalFn = func(v any) ([]byte, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("mcp marshal boom")
			}
			return json.Marshal(v)
		}

		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "marshal mcpServers block") {
			t.Fatalf("expected marshal mcpServers block error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP write error", func(t *testing.T) {
		resetSetupSeams(t)
		configPath := filepath.Join(t.TempDir(), "settings.json")
		writeFileFn = func(string, []byte, os.FileMode) error {
			return errors.New("write boom")
		}

		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "write config") {
			t.Fatalf("expected write config error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP parse error", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(configPath, []byte("{"), 0644); err != nil {
			t.Fatalf("write invalid json: %v", err)
		}
		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "parse config") {
			t.Fatalf("expected parse config error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP parse mcpServers error", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(configPath, []byte(`{"mcpServers":"bad"}`), 0644); err != nil {
			t.Fatalf("write invalid mcpServers: %v", err)
		}
		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "parse mcpServers block") {
			t.Fatalf("expected parse mcpServers error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP create config dir error", func(t *testing.T) {
		base := t.TempDir()
		parent := filepath.Join(base, "blocked")
		if err := os.WriteFile(parent, []byte("x"), 0644); err != nil {
			t.Fatalf("write blocking file: %v", err)
		}
		err := injectGeminiMCP(filepath.Join(parent, "settings.json"))
		if err == nil || !strings.Contains(err.Error(), "create config dir") {
			t.Fatalf("expected create config dir error, got %v", err)
		}
	})

	t.Run("removeGeminiEnvOverride strips GEMINI_SYSTEM_MD line", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"

		envPath := filepath.Join(home, ".gemini", ".env")
		if err := os.MkdirAll(filepath.Dir(envPath), 0755); err != nil {
			t.Fatalf("mkdir env dir: %v", err)
		}
		if err := os.WriteFile(envPath, []byte("OTHER=1\r\nGEMINI_SYSTEM_MD=1\r\n"), 0644); err != nil {
			t.Fatalf("write env file: %v", err)
		}

		removeGeminiEnvOverride()

		raw, err := os.ReadFile(envPath)
		if err != nil {
			t.Fatalf("read env file: %v", err)
		}
		text := string(raw)
		if strings.Contains(text, "GEMINI_SYSTEM_MD") {
			t.Fatalf("expected GEMINI_SYSTEM_MD removed, got:\n%s", text)
		}
		if !strings.Contains(text, "OTHER=1") {
			t.Fatalf("expected OTHER=1 preserved, got:\n%s", text)
		}
	})

	t.Run("removeGeminiEnvOverride deletes empty env file", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"

		envPath := filepath.Join(home, ".gemini", ".env")
		if err := os.MkdirAll(filepath.Dir(envPath), 0755); err != nil {
			t.Fatalf("mkdir env dir: %v", err)
		}
		if err := os.WriteFile(envPath, []byte("GEMINI_SYSTEM_MD=1\n"), 0644); err != nil {
			t.Fatalf("write env file: %v", err)
		}

		removeGeminiEnvOverride()

		if _, err := os.Stat(envPath); !os.IsNotExist(err) {
			t.Fatalf("expected env file deleted when only GEMINI_SYSTEM_MD was present")
		}
	})

	t.Run("removeGeminiEnvOverride no-op when file missing", func(t *testing.T) {
		resetSetupSeams(t)
		_ = useTestHome(t)
		runtimeGOOS = "linux"

		// should not panic or error
		removeGeminiEnvOverride()
	})

	t.Run("writeGeminiSystemPrompt create dir error", func(t *testing.T) {
		resetSetupSeams(t)
		blocked := filepath.Join(t.TempDir(), "home-as-file")
		if err := os.WriteFile(blocked, []byte("x"), 0644); err != nil {
			t.Fatalf("write home file: %v", err)
		}
		userHomeDir = func() (string, error) { return blocked, nil }
		runtimeGOOS = "linux"

		err := writeGeminiSystemPrompt()
		if err == nil || !strings.Contains(err.Error(), "create dir for") {
			t.Fatalf("expected create dir error, got %v", err)
		}
	})

	t.Run("injectCodexMCP read error", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.MkdirAll(configPath, 0755); err != nil {
			t.Fatalf("make config path directory: %v", err)
		}

		err := injectCodexMCP(configPath, "/usr/local/bin/engram")
		if err == nil || !strings.Contains(err.Error(), "read config") {
			t.Fatalf("expected read config error, got %v", err)
		}
	})

	t.Run("injectCodexMemoryConfig read error", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.MkdirAll(configPath, 0755); err != nil {
			t.Fatalf("make config path directory: %v", err)
		}

		err := injectCodexMemoryConfig(configPath)
		if err == nil || !strings.Contains(err.Error(), "read config") {
			t.Fatalf("expected read config error, got %v", err)
		}
	})

	t.Run("injectCodexMemoryConfig creates missing config without override keys", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "config.toml")

		err := injectCodexMemoryConfig(configPath)
		if err != nil {
			t.Fatalf("injectCodexMemoryConfig failed: %v", err)
		}

		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		text := string(raw)
		if strings.Contains(text, "model_instructions_file") {
			t.Fatalf("did not expect model_instructions_file in config, got:\n%s", text)
		}
		if strings.Contains(text, "experimental_compact_prompt_file") {
			t.Fatalf("did not expect experimental_compact_prompt_file in config, got:\n%s", text)
		}
	})

	t.Run("injectCodexMemoryConfig strips legacy override keys", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "config.toml")
		legacy := "model = \"gpt-5\"\n" +
			"model_instructions_file = \"/home/u/.codex/engram-instructions.md\"\n" +
			"experimental_compact_prompt_file = \"/home/u/.codex/engram-compact-prompt.md\"\n" +
			"\n[projects.\"/tmp/x\"]\ntrust_level = \"trusted\"\n"
		if err := os.WriteFile(configPath, []byte(legacy), 0644); err != nil {
			t.Fatalf("seed config: %v", err)
		}

		if err := injectCodexMemoryConfig(configPath); err != nil {
			t.Fatalf("injectCodexMemoryConfig failed: %v", err)
		}

		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		text := string(raw)
		if strings.Contains(text, "model_instructions_file") || strings.Contains(text, "experimental_compact_prompt_file") {
			t.Fatalf("expected legacy override keys removed, got:\n%s", text)
		}
		if !strings.Contains(text, "model = \"gpt-5\"") {
			t.Fatalf("expected unrelated top-level key preserved, got:\n%s", text)
		}
		if !strings.Contains(text, "trust_level = \"trusted\"") {
			t.Fatalf("expected section content preserved, got:\n%s", text)
		}
	})

	t.Run("injectCodexMemoryConfig write error", func(t *testing.T) {
		resetSetupSeams(t)
		configPath := filepath.Join(t.TempDir(), "config.toml")
		writeFileFn = func(string, []byte, os.FileMode) error {
			return errors.New("write config boom")
		}

		err := injectCodexMemoryConfig(configPath)
		if err == nil || !strings.Contains(err.Error(), "write config") {
			t.Fatalf("expected write config error, got %v", err)
		}
	})

	t.Run("upsertCodexEngramBlock replaces section before another section", func(t *testing.T) {
		input := strings.Join([]string{
			"[mcp_servers.engram]",
			"command = \"wrong\"",
			"args = [\"wrong\"]",
			"",
			"[mcp_servers.other]",
			"command = \"other\"",
		}, "\n")

		output, err := upsertCodexEngramBlock(input, "/usr/local/bin/engram")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(output, "[mcp_servers.engram]") != 1 {
			t.Fatalf("expected one engram block, got:\n%s", output)
		}
		if !strings.Contains(output, "[mcp_servers.other]") {
			t.Fatalf("expected other section preserved, got:\n%s", output)
		}
	})

	t.Run("upsertCodexEngramBlock from empty content", func(t *testing.T) {
		resetSetupSeams(t)
		output, err := upsertCodexEngramBlock("\n\n", "engram")
		if err != nil {
			t.Fatal(err)
		}
		if output != codexEngramBlock+"\n" {
			t.Fatalf("unexpected output for empty content:\n%s", output)
		}
	})
}

func TestInstallRoutesForOpenCodeAndClaude(t *testing.T) {
	t.Run("opencode route", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

		result, err := Install("opencode")
		if err != nil {
			t.Fatalf("Install(opencode) failed: %v", err)
		}
		if result.Agent != "opencode" {
			t.Fatalf("expected opencode result, got %#v", result)
		}
	})

	t.Run("claude-code route", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		lookPathFn = func(string) (string, error) { return "claude", nil }
		runCommand = func(string, ...string) ([]byte, error) { return []byte("ok"), nil }
		writeClaudeCodeUserMCPFn = func(claudeSetupRunner) error { return nil }

		result, err := Install("claude-code")
		if err != nil {
			t.Fatalf("Install(claude-code) failed: %v", err)
		}
		if result.Agent != "claude-code" {
			t.Fatalf("expected claude-code result, got %#v", result)
		}
	})
}

func TestAdditionalHelperBranches(t *testing.T) {
	t.Run("installOpenCode mkdir error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"

		blocked := filepath.Join(home, "xdg-block")
		if err := os.WriteFile(blocked, []byte("x"), 0644); err != nil {
			t.Fatalf("write blocker file: %v", err)
		}
		t.Setenv("XDG_CONFIG_HOME", blocked)

		_, err := installOpenCode()
		if err == nil || !strings.Contains(err.Error(), "create plugin dir") {
			t.Fatalf("expected create plugin dir error, got %v", err)
		}
	})

	t.Run("injectOpenCodeMCP write error when parent missing", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

		err := injectOpenCodeMCP()
		if err == nil || !strings.Contains(err.Error(), "write config") {
			t.Fatalf("expected write config error, got %v", err)
		}
	})

	t.Run("injectCodexMCP create config dir error", func(t *testing.T) {
		base := t.TempDir()
		blocked := filepath.Join(base, "blocked")
		if err := os.WriteFile(blocked, []byte("x"), 0644); err != nil {
			t.Fatalf("write blocker: %v", err)
		}

		err := injectCodexMCP(filepath.Join(blocked, "config.toml"), "/usr/local/bin/engram")
		if err == nil || !strings.Contains(err.Error(), "create config dir") {
			t.Fatalf("expected create config dir error, got %v", err)
		}
	})

	t.Run("injectCodexMCP write error", func(t *testing.T) {
		resetSetupSeams(t)
		configPath := filepath.Join(t.TempDir(), "codex", "config.toml")
		writeFileFn = func(string, []byte, os.FileMode) error {
			return errors.New("write codex boom")
		}

		err := injectCodexMCP(configPath, "/usr/local/bin/engram")
		if err == nil || !strings.Contains(err.Error(), "write config") {
			t.Fatalf("expected write config error, got %v", err)
		}
	})

	t.Run("writeCodexMemoryInstructionFiles instructions write error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"

		instructionsPath := filepath.Join(home, ".codex", "engram-instructions.md")
		if err := os.MkdirAll(instructionsPath, 0755); err != nil {
			t.Fatalf("create instructions path as dir: %v", err)
		}

		_, err := writeCodexMemoryInstructionFiles()
		if err == nil || !strings.Contains(err.Error(), "write codex instructions") {
			t.Fatalf("expected instructions write error, got %v", err)
		}
	})

	t.Run("writeCodexMemoryInstructionFiles compact write error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"

		compactPath := filepath.Join(home, ".codex", "engram-compact-prompt.md")
		if err := os.MkdirAll(compactPath, 0755); err != nil {
			t.Fatalf("create compact path as dir: %v", err)
		}

		_, err := writeCodexMemoryInstructionFiles()
		if err == nil || !strings.Contains(err.Error(), "write codex compact prompt") {
			t.Fatalf("expected compact prompt write error, got %v", err)
		}
	})

	t.Run("injectGeminiMCP read error", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "settings.json")
		if err := os.MkdirAll(configPath, 0755); err != nil {
			t.Fatalf("create config path as dir: %v", err)
		}

		err := injectGeminiMCP(configPath)
		if err == nil || !strings.Contains(err.Error(), "read config") {
			t.Fatalf("expected read config error, got %v", err)
		}
	})

	t.Run("writeGeminiSystemPrompt write error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"

		systemPath := filepath.Join(home, ".gemini", "system.md")
		if err := os.MkdirAll(systemPath, 0755); err != nil {
			t.Fatalf("create system path as dir: %v", err)
		}

		err := writeGeminiSystemPrompt()
		if err == nil || !strings.Contains(err.Error(), "write gemini system prompt") {
			t.Fatalf("expected write system prompt error, got %v", err)
		}
	})

	t.Run("writeCodexMemoryInstructionFiles create dir error", func(t *testing.T) {
		resetSetupSeams(t)
		blocked := filepath.Join(t.TempDir(), "home-as-file")
		if err := os.WriteFile(blocked, []byte("x"), 0644); err != nil {
			t.Fatalf("write home file: %v", err)
		}
		t.Setenv("CODEX_HOME", "")
		userHomeDir = func() (string, error) { return blocked, nil }
		runtimeGOOS = "linux"

		_, err := writeCodexMemoryInstructionFiles()
		if err == nil || !strings.Contains(err.Error(), "create codex instructions dir") {
			t.Fatalf("expected create instructions dir error, got %v", err)
		}
	})
}

func TestClaudeCodePermissionTools(t *testing.T) {
	tools := claudeCodePermissionTools(map[string]bool{
		"mem_search":          true,
		"mem_current_project": true,
		"mem_stats":           false,
	})

	want := []string{
		"mcp__engram__mem_current_project",
		"mcp__engram__mem_search",
		"mcp__plugin_engram_engram__mem_current_project",
		"mcp__plugin_engram_engram__mem_search",
	}
	if !reflect.DeepEqual(tools, want) {
		t.Fatalf("unexpected permissions:\nwant %#v\n got %#v", want, tools)
	}

	for _, tool := range []string{
		"mcp__engram__mem_current_project",
		"mcp__engram__mem_judge",
		"mcp__plugin_engram_engram__mem_current_project",
		"mcp__plugin_engram_engram__mem_judge",
	} {
		if !slices.Contains(claudeCodeMCPTools, tool) {
			t.Fatalf("claudeCodeMCPTools missing current agent permission %q", tool)
		}
	}
}

func TestClaudeCodeMemorySkillDoesNotHardcodePluginScopedToolSearch(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "skills", "memory", "SKILL.md"))
	if err != nil {
		t.Fatalf("read memory skill: %v", err)
	}
	text := string(data)
	if strings.Contains(text, "select:mcp__plugin_engram_engram__") {
		t.Fatalf("memory skill must not hardcode plugin-scoped ToolSearch names")
	}
	if !strings.Contains(text, "engram setup claude-code") {
		t.Fatalf("memory skill fallback should direct users to repair Claude Code setup")
	}
}

func TestClaudeCodeUserPromptHookDefersProjectDetectionUntilNeeded(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.sh"))
	if err != nil {
		t.Fatalf("read user prompt hook: %v", err)
	}
	text := string(data)

	if strings.Contains(text, "detect_project") {
		t.Fatal("user prompt hook must not use Git/basename project detection")
	}

	if !strings.Contains(text, "SESSION_KEY=\"engram-claude-unknown-$$-tools-loaded\"") {
		t.Fatal("user prompt hook must use a process-local fallback key when session_id is absent")
	}

	subsequentMarker := strings.Index(text, "# SUBSEQUENT MESSAGES")
	if subsequentMarker < 0 {
		t.Fatalf("user prompt hook missing subsequent-message section")
	}
	if !strings.Contains(text[subsequentMarker:], "PROJECT=$(resolve_project \"$CWD\") || PROJECT=\"\"") {
		t.Fatal("user prompt hook must resolve the nudge project canonically after first-message handling")
	}
}

func TestClaudeCodeUserPromptHookHasWindowsGitBashSafePath(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.sh"))
	if err != nil {
		t.Fatalf("read user prompt hook: %v", err)
	}
	text := string(data)

	safePath := strings.Index(text, "if is_windows_bash &&")
	scriptDir := strings.Index(text, "SCRIPT_DIR=\"$(cd")
	if safePath < 0 {
		t.Fatalf("user prompt hook missing Windows Git Bash safe path")
	}
	if scriptDir < 0 || scriptDir < safePath {
		t.Fatalf("Windows Git Bash safe path must run before dirname/pwd helper setup")
	}

	blockEnd := strings.Index(text[safePath:], "# Load shared helpers after the Windows-safe fast path")
	if blockEnd < 0 {
		t.Fatalf("Windows Git Bash safe path missing explicit end marker")
	}
	block := text[safePath : safePath+blockEnd]
	for _, forkHeavy := range []string{"jq", "curl", "git ", "date ", "dirname", "touch", "$("} {
		if strings.Contains(block, forkHeavy) {
			t.Fatalf("Windows Git Bash safe path should avoid fork-heavy %q", forkHeavy)
		}
	}
	if !strings.Contains(block, "printf '%s\\n' '{}'") {
		t.Fatalf("Windows Git Bash subsequent prompts should degrade to a fast empty response")
	}
}

func TestClaudeCodeUserPromptHookUsesCollisionResistantWindowsSafeSessionKey(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.sh"))
	if err != nil {
		t.Fatalf("read user prompt hook: %v", err)
	}
	text := string(data)
	helperStart := strings.Index(text, "session_state_key_part()")
	if helperStart < 0 {
		t.Fatal("user prompt hook missing session state-key helper")
	}
	helperEnd := strings.Index(text[helperStart:], "print_toolsearch_message()")
	if helperEnd < 0 {
		t.Fatal("user prompt hook missing session state-key helper boundary")
	}
	helper := text[helperStart : helperStart+helperEnd]
	for _, want := range []string{
		`local encoded="sid-"`,
		`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`,
		`printf -v byte '%02X' "'$char"`,
	} {
		if !strings.Contains(helper, want) {
			t.Fatalf("session state-key helper missing collision-resistant fragment %q", want)
		}
	}
	if strings.Contains(text, "sanitize_session_key_part") {
		t.Fatal("user prompt hook still references the removed lossy session-key sanitizer")
	}

	safePath := strings.Index(text, "if is_windows_bash &&")
	if safePath < 0 {
		t.Fatal("user prompt hook missing Windows Git Bash safe path")
	}
	blockEnd := strings.Index(text[safePath:], "# Load shared helpers after the Windows-safe fast path")
	if blockEnd < 0 {
		t.Fatal("user prompt hook missing Windows Git Bash safe path boundary")
	}
	windowsSafePath := text[safePath : safePath+blockEnd]
	for _, want := range []string{
		`session_state_key_part "$SESSION_ID"`,
		`SESSION_KEY="engram-claude-${JSON_VALUE}-tools-loaded"`,
	} {
		if !strings.Contains(windowsSafePath, want) {
			t.Fatalf("Windows-safe path does not build its state key through the collision-resistant helper: %q", want)
		}
	}
}

// TestClaudeCodeUserPromptHookWithoutJQPreservesSessionStateAndNudge verifies
// server-owned capture decisions without changing bootstrap or reminder state.
func TestClaudeCodeUserPromptHookWithoutJQPreservesSessionStateAndNudge(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the Claude Code shell hook as a child process")
	}

	bashPath, pathDirs := isolatedHookPath(t)

	type promptPayload struct {
		SessionID string `json:"session_id"`
		Project   string `json:"project"`
		Content   string `json:"content"`
	}
	type capturedPrompt struct {
		payload promptPayload
		err     error
	}
	projectCWDs := make(chan string, 16)
	decisions := make(chan string, 8)
	observationProjects := make(chan string, 16)
	prompts := make(chan capturedPrompt, 8)
	const cwd = "/workspace with space/mañana"
	const project = "hook test?mañana"
	var decisionRequests, promptRequests atomic.Int32
	var invocationOutput [][2]string
	defer func() {
		if !t.Failed() {
			return
		}
		t.Logf("no-jq fixture: OS=%s bash=%q controlled PATH=%q invocations=%d capture-decision requests=%d prompt POST requests=%d", runtime.GOOS, bashPath, pathDirs, len(invocationOutput), decisionRequests.Load(), promptRequests.Load())
		for i, output := range invocationOutput {
			for stream, text := range output {
				if len(text) > 4096 {
					text = text[:4096] + "…"
				}
				t.Logf("hook invocation %d %s: %q", i+1, []string{"stdout", "stderr"}[stream], text)
			}
		}
	}()
	const expectedPrompt = "quote \" slash \\ newline\nbmp Ω pair 😃 esc \x1b"
	input := `{"cwd":"/workspace with space/mañana","session_id":"session-677","prompt":"quote \" slash \\ newline\nbmp \u03a9 pair \uD83D\uDE03 esc \u001b"}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prompts/capture-decision":
			decisionRequests.Add(1)
			var request struct{ Source, Cwd, Content string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode capture decision: %v", err)
			}
			if r.Method != http.MethodPost || request.Source != "claude-code" || request.Content != expectedPrompt {
				t.Errorf("invalid capture decision request: %s %+v", r.Method, request)
			}
			decisions <- request.Cwd
			_ = json.NewEncoder(w).Encode(map[string]string{"decision": "capture", "project": project, "project_source": "config"})
		case "/project/current":
			projectCWDs <- r.URL.Query().Get("cwd")
			_ = json.NewEncoder(w).Encode(map[string]string{"project": project, "project_source": "config"})
		case "/sessions/session-677":
			_, _ = w.Write([]byte(`{"started_at":"2000-01-01T00:00:00Z"}`))
		case "/observations":
			observationProjects <- r.URL.Query().Get("project")
			_, _ = w.Write([]byte(`[{"created_at":"2000-01-01T00:00:00Z"}]`))
		case "/prompts":
			promptRequests.Add(1)
			body, err := io.ReadAll(r.Body)
			var payload promptPayload
			if err == nil {
				err = json.Unmarshal(body, &payload)
			}
			prompts <- capturedPrompt{payload: payload, err: err}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}

	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.sh"))
	if err != nil {
		t.Fatalf("resolve user prompt hook path: %v", err)
	}
	stateDir := t.TempDir()
	env := withoutEnv(os.Environ(), "PATH", "TMPDIR", "ENGRAM_PORT", "ENGRAM_CLAUDE_WINDOWS_BASH_SAFE_MODE", "ENGRAM_HOOK_MAX_TIME")
	env = append(env,
		"PATH="+strings.Join(pathDirs, string(os.PathListSeparator)),
		"TMPDIR="+stateDir,
		"ENGRAM_PORT="+serverURL.Port(),
		"ENGRAM_CLAUDE_WINDOWS_BASH_SAFE_MODE=0",
		"ENGRAM_HOOK_MAX_TIME=1",
	)

	runHook := func(input string, env []string) (string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bashPath, scriptPath)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(input)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		invocationOutput = append(invocationOutput, [2]string{stdout.String(), stderr.String()})
		if runErr != nil {
			stderrText := stderr.String()
			if len(stderrText) > 4096 {
				stderrText = stderrText[:4096] + "…"
			}
			if ctx.Err() != nil {
				t.Fatalf("user prompt hook timed out: %v\nstderr: %s", ctx.Err(), stderrText)
			}
			t.Fatalf("run user prompt hook without jq: %v\nstderr: %s", runErr, stderrText)
		}
		if strings.Contains(stderr.String(), "jq:") {
			t.Fatalf("user prompt hook invoked jq without jq on PATH: %s", stderr.String())
		}
		var response map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &response); err != nil {
			t.Fatalf("user prompt hook emitted invalid JSON %q: %v", stdout.String(), err)
		}
		return stdout.String(), stderr.String()
	}

	firstOutput, _ := runHook(input, env)
	if !strings.Contains(firstOutput, "CRITICAL FIRST ACTION") {
		t.Fatalf("first hook invocation = %q, want bootstrap response", firstOutput)
	}

	secondOutput, secondStderr := runHook(input, env)
	if !strings.Contains(secondOutput, "MEMORY REMINDER") {
		t.Fatalf("second hook invocation = %q, want save nudge; stderr: %s", secondOutput, secondStderr)
	}

	thirdOutput, _ := runHook(input, env)
	if strings.Contains(thirdOutput, "MEMORY REMINDER") || strings.Contains(thirdOutput, "CRITICAL FIRST ACTION") {
		t.Fatalf("third hook invocation = %q, want cooldown response", thirdOutput)
	}

	stateFiles, err := filepath.Glob(filepath.Join(stateDir, "engram-claude-*"))
	if err != nil {
		t.Fatalf("list hook state files: %v", err)
	}
	if len(stateFiles) != 2 {
		t.Fatalf("hook state files = %v, want one session and one cooldown file", stateFiles)
	}

	const hookRequestWaitTimeout = 5 * time.Second
	for range 3 {
		select {
		case captured := <-prompts:
			if captured.err != nil {
				t.Fatalf("decode prompt POST body: %v", captured.err)
			}
			if captured.payload != (promptPayload{SessionID: "session-677", Project: project, Content: expectedPrompt}) {
				t.Fatalf("prompt POST payload = %#v, want %#v", captured.payload, promptPayload{SessionID: "session-677", Project: project, Content: expectedPrompt})
			}
		case <-time.After(hookRequestWaitTimeout):
			t.Fatal("timed out waiting for prompt POST")
		}
	}
	for range 3 {
		select {
		case got := <-decisions:
			if got != cwd {
				t.Fatalf("capture-decision cwd = %q, want %q", got, cwd)
			}
		case <-time.After(hookRequestWaitTimeout):
			t.Fatal("timed out waiting for capture decision request")
		}
	}
	for range 2 {
		select {
		case got := <-projectCWDs:
			if got != cwd {
				t.Fatalf("/project/current cwd = %q, want %q", got, cwd)
			}
		case <-time.After(hookRequestWaitTimeout):
			t.Fatal("timed out waiting for /project/current request")
		}
	}
	for range 2 {
		select {
		case got := <-observationProjects:
			if got != project {
				t.Fatalf("/observations project = %q, want %q", got, project)
			}
		case <-time.After(hookRequestWaitTimeout):
			t.Fatal("timed out waiting for /observations request")
		}
	}

	negativeStateDir := t.TempDir()
	negativeEnv := withoutEnv(env, "TMPDIR")
	negativeEnv = append(negativeEnv, "TMPDIR="+negativeStateDir)
	for index, escapedPrompt := range []string{
		`\u12G4`,
		`\uD800`,
		`\uDC00`,
		`\u0000`,
	} {
		negativeInput := fmt.Sprintf(`{"cwd":"%s","session_id":"negative-%d","prompt":"invalid %s"}`, cwd, index, escapedPrompt)
		runHook(negativeInput, negativeEnv)
	}
	select {
	case captured := <-prompts:
		t.Fatalf("invalid JSON escape unexpectedly posted prompt payload %#v (decode error: %v)", captured.payload, captured.err)
	case <-time.After(time.Second):
	}

	collisionStateDir := t.TempDir()
	collisionEnv := withoutEnv(env, "TMPDIR")
	collisionEnv = append(collisionEnv, "TMPDIR="+collisionStateDir)
	for _, sessionID := range []string{"a/b", "a?b"} {
		collisionInput := fmt.Sprintf(`{"cwd":"%s","session_id":"%s","prompt":""}`, cwd, sessionID)
		output, _ := runHook(collisionInput, collisionEnv)
		if !strings.Contains(output, "CRITICAL FIRST ACTION") {
			t.Fatalf("first hook invocation for unsafe session %q = %q, want bootstrap response", sessionID, output)
		}
	}
	collisionStateFiles, err := filepath.Glob(filepath.Join(collisionStateDir, "engram-claude-*-tools-loaded"))
	if err != nil {
		t.Fatalf("list unsafe session state files: %v", err)
	}
	if len(collisionStateFiles) != 2 {
		t.Fatalf("unsafe session state files = %v, want distinct state files", collisionStateFiles)
	}
}

func TestClaudeCodeUserPromptHookWithoutJQValidatesObservationArraysAndFirstSaveThreshold(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the Claude Code shell hook as a child process")
	}

	bashPath, pathDirs := isolatedHookPath(t)
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.sh"))
	if err != nil {
		t.Fatalf("resolve user prompt hook path: %v", err)
	}

	now := time.Now().UTC()
	staleNaiveUTC := now.Add(-20 * time.Minute).Format(time.DateTime)
	recentNaiveUTC := now.Add(-5 * time.Minute).Format(time.DateTime)
	tests := []struct {
		name               string
		observations       string
		observationsStatus int
		sessionAge         time.Duration
		timezone           string
		wantNudge          bool
	}{
		{name: "first save before general gate", observations: "[]", sessionAge: 4 * time.Minute, wantNudge: false},
		{name: "first save before save threshold", observations: "[]", sessionAge: 10 * time.Minute, wantNudge: false},
		{name: "first save after save threshold", observations: "[]", sessionAge: 20 * time.Minute, wantNudge: true},
		{name: "whitespace empty array", observations: " \n\t[ \r\n ] \n", sessionAge: 20 * time.Minute, wantNudge: true},
		{name: "whitespace after object comma", observations: fmt.Sprintf("[{\"created_at\":%q, \n\t\"type\":\"bugfix\"}]", staleNaiveUTC), timezone: "EST5", wantNudge: true},
		{name: "timezone-less UTC timestamp under EST5", observations: fmt.Sprintf(`[{"created_at":%q}]`, staleNaiveUTC), timezone: "EST5", wantNudge: true},
		{name: "recent timezone-less UTC timestamp under JST-9", observations: fmt.Sprintf(`[{"created_at":%q}]`, recentNaiveUTC), timezone: "JST-9", wantNudge: false},
		{name: "observations non-success response", observations: "[]", observationsStatus: http.StatusInternalServerError, wantNudge: false},
		{name: "malformed payload", observations: "[{", wantNudge: false},
		{name: "non-array payload", observations: `{}`, wantNudge: false},
		{name: "non-empty array without timestamp", observations: `[{}]`, wantNudge: false},
		{name: "non-empty array with null timestamp", observations: `[{"created_at":null}]`, wantNudge: false},
		{name: "non-empty array with non-string timestamp", observations: `[{"created_at":42}]`, wantNudge: false},
		{name: "non-empty array with invalid timestamp", observations: `[{"created_at":"invalid"}]`, wantNudge: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/current":
					_, _ = w.Write([]byte(`{"project":"hook-test","project_source":"config"}`))
				case "/sessions/session-empty-array":
					startedAt := "2000-01-01T00:00:00Z"
					if tt.sessionAge != 0 {
						startedAt = time.Now().Add(-tt.sessionAge).UTC().Format(time.DateTime)
					}
					_, _ = fmt.Fprintf(w, `{"started_at":%q}`, startedAt)
				case "/observations":
					if tt.observationsStatus != 0 {
						w.WriteHeader(tt.observationsStatus)
					}
					_, _ = w.Write([]byte(tt.observations))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			serverURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse test server URL: %v", err)
			}

			env := withoutEnv(os.Environ(), "PATH", "TMPDIR", "TZ", "ENGRAM_PORT", "ENGRAM_CLAUDE_WINDOWS_BASH_SAFE_MODE", "ENGRAM_HOOK_MAX_TIME")
			env = append(env,
				"PATH="+strings.Join(pathDirs, string(os.PathListSeparator)),
				"TMPDIR="+t.TempDir(),
				"TZ="+tt.timezone,
				"ENGRAM_PORT="+serverURL.Port(),
				"ENGRAM_CLAUDE_WINDOWS_BASH_SAFE_MODE=0",
				"ENGRAM_HOOK_MAX_TIME=1",
			)

			runHook := func() string {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, bashPath, scriptPath)
				cmd.Env = env
				cmd.Stdin = strings.NewReader(`{"cwd":"/workspace","session_id":"session-empty-array"}`)
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("run user prompt hook without jq: %v\nstderr: %s", err, stderr.String())
				}
				var response map[string]any
				if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &response); err != nil {
					t.Fatalf("user prompt hook emitted invalid JSON %q: %v", stdout.String(), err)
				}
				return stdout.String()
			}

			runHook()
			output := runHook()
			gotNudge := strings.Contains(output, "MEMORY REMINDER")
			if gotNudge != tt.wantNudge {
				t.Fatalf("second hook invocation nudge = %t, want %t; output: %q", gotNudge, tt.wantNudge, output)
			}
		})
	}
}

func TestClaudeCodeUserPromptHookWithoutJQFirstSaveThresholdIsExact(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the Claude Code shell hook as a child process")
	}

	const sessionID = "session-first-save-boundary"
	fixedNow := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	bashEnvPath := filepath.Join(t.TempDir(), "fixed-date.sh")
	bashEnv := fmt.Sprintf(`if [ "${ENGRAM_TEST_STDERR_WARNING:-}" = "true" ]; then
  printf 'bash.exe: warning: could not find /tmp, please create!\n' >&2
fi
date() {
case "$*" in
  "+%%s") printf '%%d\n' %d ;;
  *"2024-12-31 23:45:01"*) printf '%%d\n' %d ;;
  *"2024-12-31 23:45:00"*) printf '%%d\n' %d ;;
  *) return 1 ;;
esac
}
`, fixedNow.Unix(), fixedNow.Add(-899*time.Second).Unix(), fixedNow.Add(-900*time.Second).Unix())
	if err := os.WriteFile(bashEnvPath, []byte(bashEnv), 0o600); err != nil {
		t.Fatalf("write fixed date environment: %v", err)
	}

	bashPath, pathDirs := isolatedHookPath(t)
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.sh"))
	if err != nil {
		t.Fatalf("resolve user prompt hook path: %v", err)
	}

	for _, tt := range []struct {
		name          string
		startedAt     string
		wantNudge     bool
		stderrWarning bool
	}{
		{name: "899 seconds", startedAt: "2024-12-31 23:45:01", wantNudge: false},
		{name: "900 seconds", startedAt: "2024-12-31 23:45:00", wantNudge: true},
		{name: "899 seconds with stderr warning", startedAt: "2024-12-31 23:45:01", wantNudge: false, stderrWarning: true},
		{name: "900 seconds with stderr warning", startedAt: "2024-12-31 23:45:00", wantNudge: true, stderrWarning: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/current":
					_, _ = io.WriteString(w, `{"project":"hook-test","project_source":"config"}`)
				case "/sessions/" + sessionID:
					_, _ = fmt.Fprintf(w, `{"started_at":%q}`, tt.startedAt)
				case "/observations":
					_, _ = io.WriteString(w, "[]")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			serverURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse test server URL: %v", err)
			}

			env := withoutEnv(os.Environ(), "PATH", "TMPDIR", "BASH_ENV", "ENGRAM_PORT", "ENGRAM_CLAUDE_WINDOWS_BASH_SAFE_MODE", "ENGRAM_HOOK_MAX_TIME", "ENGRAM_TEST_STDERR_WARNING")
			env = append(env,
				"PATH="+strings.Join(pathDirs, string(os.PathListSeparator)),
				"TMPDIR="+t.TempDir(),
				"BASH_ENV="+bashEnvPath,
				"ENGRAM_TEST_STDERR_WARNING="+strconv.FormatBool(tt.stderrWarning),
				"ENGRAM_PORT="+serverURL.Port(),
				"ENGRAM_CLAUDE_WINDOWS_BASH_SAFE_MODE=0",
				"ENGRAM_HOOK_MAX_TIME=1",
			)
			runHook := func() string {
				t.Helper()
				cmd := exec.Command(bashPath, scriptPath)
				cmd.Env = env
				cmd.Stdin = strings.NewReader(`{"cwd":"/workspace","session_id":"` + sessionID + `"}`)
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("run user prompt hook without jq: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
				}
				if !json.Valid(stdout.Bytes()) {
					t.Fatalf("user prompt hook emitted invalid JSON %q\nstderr: %s", stdout.String(), stderr.String())
				}
				if tt.stderrWarning && !strings.Contains(stderr.String(), "bash.exe: warning: could not find /tmp, please create!\n") {
					t.Fatalf("controlled warning missing from stderr: %q", stderr.String())
				}
				if stderr.Len() > 0 {
					t.Logf("user prompt hook stderr: %s", stderr.String())
				}
				return stdout.String()
			}

			runHook()
			output := runHook()
			if gotNudge := strings.Contains(output, "MEMORY REMINDER"); gotNudge != tt.wantNudge {
				t.Fatalf("second hook invocation nudge = %t, want %t; output: %q", gotNudge, tt.wantNudge, output)
			}
		})
	}
}

func TestExposeHookToolPreservesLookupName(t *testing.T) {
	binDir := t.TempDir()

	t.Run("regular file", func(t *testing.T) {
		toolPath := filepath.Join(t.TempDir(), "regular-tool")
		if err := os.WriteFile(toolPath, []byte("regular tool"), 0o755); err != nil {
			t.Fatalf("write regular tool: %v", err)
		}

		if err := exposeHookTool(binDir, toolPath); err != nil {
			t.Fatalf("expose regular tool: %v", err)
		}

		linkPath := filepath.Join(binDir, "regular-tool")
		if data, err := os.ReadFile(linkPath); err != nil {
			t.Fatalf("read exposed regular tool: %v", err)
		} else if string(data) != "regular tool" {
			t.Fatalf("exposed regular tool = %q, want %q", data, "regular tool")
		}
	})

	t.Run("symlink with different target name", func(t *testing.T) {
		toolDir := t.TempDir()
		targetDir := filepath.Join(toolDir, "target")
		if err := os.Mkdir(targetDir, 0o755); err != nil {
			t.Fatalf("create target directory: %v", err)
		}
		targetPath := filepath.Join(targetDir, "resolved-target")
		if err := os.WriteFile(targetPath, []byte("resolved target"), 0o755); err != nil {
			t.Fatalf("write resolved target: %v", err)
		}
		toolPath := filepath.Join(toolDir, "requested-command")
		if err := os.Symlink(filepath.Join("target", "resolved-target"), toolPath); err != nil {
			t.Skipf("create command symlink: %v", err)
		}

		if err := exposeHookTool(binDir, toolPath); err != nil {
			t.Fatalf("expose symlinked tool: %v", err)
		}

		linkPath := filepath.Join(binDir, "requested-command")
		if data, err := os.ReadFile(linkPath); err != nil {
			t.Fatalf("read exposed symlinked tool: %v", err)
		} else if string(data) != "resolved target" {
			t.Fatalf("exposed symlinked tool = %q, want %q", data, "resolved target")
		}
		if _, err := os.Stat(filepath.Join(binDir, "resolved-target")); !os.IsNotExist(err) {
			t.Fatalf("resolved target basename unexpectedly exposed: %v", err)
		}
	})

	t.Run("relative tool path falls back to absolute symlink target", func(t *testing.T) {
		fallbackBinDir := t.TempDir()
		rootDir := t.TempDir()
		toolDir := filepath.Join(rootDir, "tools")
		targetDir := filepath.Join(toolDir, "target")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatalf("create target directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(targetDir, "resolved-target"), []byte("resolved target"), 0o755); err != nil {
			t.Fatalf("write resolved target: %v", err)
		}
		if err := os.Symlink(filepath.Join("target", "resolved-target"), filepath.Join(toolDir, "requested-command")); err != nil {
			t.Skipf("create command symlink: %v", err)
		}
		fallbackProbe := filepath.Join(fallbackBinDir, "symlink-fallback-probe")
		if err := os.Symlink(filepath.Join(targetDir, "resolved-target"), fallbackProbe); err != nil {
			t.Skipf("symlink fallback unavailable: %v", err)
		}
		if err := os.Remove(fallbackProbe); err != nil {
			t.Fatalf("remove fallback symlink probe: %v", err)
		}

		t.Chdir(rootDir)
		if err := exposeHookToolWithLink(fallbackBinDir, filepath.Join("tools", "requested-command"), func(string, string) error {
			return fmt.Errorf("force symlink fallback")
		}); err != nil {
			t.Fatalf("expose symlinked tool with fallback: %v", err)
		}

		linkPath := filepath.Join(fallbackBinDir, "requested-command")
		linkTarget, err := os.Readlink(linkPath)
		if err != nil {
			t.Fatalf("read fallback symlink: %v", err)
		}
		if !filepath.IsAbs(linkTarget) {
			t.Fatalf("fallback symlink target = %q, want absolute path", linkTarget)
		}
		if data, err := os.ReadFile(linkPath); err != nil {
			t.Fatalf("read fallback symlink target: %v", err)
		} else if string(data) != "resolved target" {
			t.Fatalf("fallback symlink target = %q, want %q", data, "resolved target")
		}
	})

	t.Run("broken symlink", func(t *testing.T) {
		toolPath := filepath.Join(t.TempDir(), "broken-command")
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing-target"), toolPath); err != nil {
			t.Skipf("create broken command symlink: %v", err)
		}

		if err := exposeHookTool(binDir, toolPath); err == nil {
			t.Fatal("expose broken symlink succeeded, want resolution error")
		}
	})
}

func exposeHookTool(binDir, toolPath string) error {
	return exposeHookToolWithLink(binDir, toolPath, os.Link)
}

func exposeHookToolWithLink(binDir, toolPath string, link func(string, string) error) error {
	linkName := filepath.Base(toolPath)
	// Hardlink the resolved target, not the lookup path: link(2) does not follow
	// symlinks, so a Homebrew-style relative symlink (curl -> ../Cellar/curl/x/bin/curl)
	// would be hardlinked as-is and dangle once placed in the temp bin dir.
	resolved, err := filepath.EvalSymlinks(toolPath)
	if err != nil {
		return fmt.Errorf("resolve tool at %q: %w", toolPath, err)
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return fmt.Errorf("make resolved tool path absolute %q: %w", resolved, err)
	}
	linkPath := filepath.Join(binDir, linkName)
	if err := link(resolved, linkPath); err != nil {
		if err := os.Symlink(resolved, linkPath); err != nil {
			return fmt.Errorf("expose resolved tool %q as %q: %w", resolved, linkPath, err)
		}
	}
	return nil
}

func TestGitForWindowsRoot(t *testing.T) {
	root := `C:\Program Files\Git`
	tests := []struct {
		name string
		seed string
		want string
		ok   bool
	}{
		{name: "cmd git", seed: filepath.Join(root, "cmd", "git.exe"), want: root, ok: true},
		{name: "root bin git with mixed case", seed: filepath.Join(root, "BIN", "GIT.EXE"), want: root, ok: true},
		{name: "mingw64 bin git with mixed case", seed: filepath.Join(root, "MiNgW64", "BiN", "git.exe"), want: root, ok: true},
		{name: "usr bin git with mixed case", seed: filepath.Join(root, "UsR", "bIn", "git.exe"), want: root, ok: true},
		{name: "mingw64 git exec path with mixed case", seed: filepath.Join(root, "mInGw64", "LiBeXeC", "GiT-CoRe"), want: root, ok: true},
		{name: "unrelated shim", seed: `C:\Users\Test\scoop\shims\git.exe`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := gitForWindowsRoot(tt.seed)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("gitForWindowsRoot(%q) = (%q, %t), want (%q, %t)", tt.seed, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func gitForWindowsRoot(seed string) (string, bool) {
	path := filepath.Clean(seed)
	parent := filepath.Dir(path)

	if strings.EqualFold(filepath.Base(path), "git.exe") {
		if strings.EqualFold(filepath.Base(parent), "cmd") {
			return filepath.Dir(parent), true
		}
		if strings.EqualFold(filepath.Base(parent), "bin") {
			platformDir := filepath.Dir(parent)
			if strings.EqualFold(filepath.Base(platformDir), "mingw64") || strings.EqualFold(filepath.Base(platformDir), "usr") {
				return filepath.Dir(platformDir), true
			}
			return platformDir, true
		}
	}

	if strings.EqualFold(filepath.Base(path), "git-core") && strings.EqualFold(filepath.Base(parent), "libexec") {
		platformDir := filepath.Dir(parent)
		if strings.EqualFold(filepath.Base(platformDir), "mingw64") {
			return filepath.Dir(platformDir), true
		}
	}

	return "", false
}

func isolatedHookPath(t *testing.T) (string, []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Skipf("Git for Windows installation-root bin/bash.exe is required for Claude Code hook regression: git is not in PATH: %v", err)
		}

		seeds := []string{gitPath}
		if output, err := exec.Command(gitPath, "--exec-path").Output(); err == nil {
			if execPath := strings.TrimSpace(string(output)); execPath != "" {
				seeds = append(seeds, execPath)
			}
		}
		for _, seed := range seeds {
			gitRoot, ok := gitForWindowsRoot(seed)
			if !ok {
				continue
			}
			gitBash := filepath.Join(gitRoot, "bin", "bash.exe")
			if _, err := os.Stat(gitBash); err == nil {
				pathDirs := []string{filepath.Join(gitRoot, "usr", "bin"), filepath.Join(gitRoot, "bin"), os.Getenv("SystemRoot") + `\System32`}
				assertJQAbsent(t, pathDirs)
				return gitBash, pathDirs
			}
		}
		t.Skipf("Git for Windows installation-root bin/bash.exe is required for Claude Code hook regression: no root launcher was proven from git seed %q or its --exec-path", gitPath)
	}

	if gitPath, err := exec.LookPath("git"); err == nil {
		gitRoot := filepath.Dir(filepath.Dir(gitPath))
		gitBash := filepath.Join(gitRoot, "bin", "bash.exe")
		if _, err := os.Stat(gitBash); err == nil {
			pathDirs := []string{filepath.Join(gitRoot, "usr", "bin"), filepath.Join(gitRoot, "bin"), os.Getenv("SystemRoot") + `\System32`}
			assertJQAbsent(t, pathDirs)
			return gitBash, pathDirs
		}
	}

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash is required for Claude Code hook regression: %v", err)
	}

	binDir := t.TempDir()
	for _, tool := range []string{"cat", "curl", "date", "dirname", "touch"} {
		toolPath, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("required hook tool %q is unavailable: %v", tool, err)
		}
		if err := exposeHookTool(binDir, toolPath); err != nil {
			t.Fatalf("expose required hook tool %q without jq: %v", tool, err)
		}
	}
	assertJQAbsent(t, []string{binDir})
	return bashPath, []string{binDir}
}

func assertJQAbsent(t *testing.T, pathDirs []string) {
	t.Helper()
	for _, dir := range pathDirs {
		for _, name := range []string{"jq", "jq.exe"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				t.Fatalf("controlled hook PATH includes jq at %q", filepath.Join(dir, name))
			}
		}
	}
}

func withoutEnv(env []string, names ...string) []string {
	filtered := make([]string, 0, len(env))
	for _, item := range env {
		name, _, _ := strings.Cut(item, "=")
		if !slices.Contains(names, name) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func TestClaudeCodeUserPromptHookIncludesPowerShellFallback(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "scripts", "user-prompt-submit.ps1"))
	if err != nil {
		t.Fatalf("read PowerShell user prompt hook: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"[Console]::In.ReadToEnd()",
		"ConvertFrom-Json",
		"mcp__engram__mem_context",
		"Write-EmptyHookResponse",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("PowerShell user prompt hook missing %q", want)
		}
	}
}

func TestClaudePreToolUseHookUsesWindowsPortableCommand(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "hooks", "hooks.json"))
	if err != nil {
		t.Fatalf("read Claude Code hooks config: %v", err)
	}

	var cfg struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse Claude Code hooks config: %v", err)
	}

	for _, entry := range cfg.Hooks["PreToolUse"] {
		for _, hook := range entry.Hooks {
			if hook.Command != "engram" || !slices.Equal(hook.Args, []string{"hook", "claude-pre-tool-use"}) {
				continue
			}
			// Current manifest uses only JS-compatible literal alternatives and groups.
			if !strings.HasPrefix(entry.Matcher, "^") || !strings.HasSuffix(entry.Matcher, "$") {
				t.Fatalf("PreToolUse matcher must be anchored: %q", entry.Matcher)
			}
			matcher, err := regexp.Compile(entry.Matcher)
			if err != nil {
				t.Fatalf("invalid PreToolUse matcher %q: %v", entry.Matcher, err)
			}
			for _, prefix := range []string{"mcp__engram__", "mcp__plugin_engram_engram__"} {
				if !matcher.MatchString(prefix+"mem_session_end") || !matcher.MatchString(prefix+"mem_save") {
					t.Errorf("PreToolUse matcher %q misses representative writes for %s", entry.Matcher, prefix)
				}
				for _, tool := range []string{"mem_search", "mem_save_extra"} {
					if matcher.MatchString(prefix + tool) {
						t.Errorf("PreToolUse matcher %q accepts %s%s", entry.Matcher, prefix, tool)
					}
				}
			}
			if matcher.MatchString("mcp__other__mem_save") {
				t.Errorf("PreToolUse matcher %q accepts unrelated server", entry.Matcher)
			}
			return
		}
	}
	t.Fatal("Claude PreToolUse manifest is missing the exec-form core hook command")
}

func TestClaudeCodeUserPromptSubmitHookTimeout(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugin", "claude-code", "hooks", "hooks.json"))
	if err != nil {
		t.Fatalf("read Claude Code hooks config: %v", err)
	}

	var cfg struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse Claude Code hooks config: %v", err)
	}

	entries := cfg.Hooks["UserPromptSubmit"]
	if len(entries) != 1 || len(entries[0].Hooks) != 1 {
		t.Fatalf("expected one UserPromptSubmit command hook, got %#v", entries)
	}
	hook := entries[0].Hooks[0]
	if hook.Command != "\"${CLAUDE_PLUGIN_ROOT}/scripts/user-prompt-submit.sh\"" {
		t.Fatalf("unexpected UserPromptSubmit command %q", hook.Command)
	}
	if hook.Timeout != 10 {
		t.Fatalf("UserPromptSubmit timeout = %d, want 10", hook.Timeout)
	}
}

// TestAddClaudeCodeAllowlist verifies AddClaudeCodeAllowlist creates,
// merges into, and idempotently skips rewriting settings.json's
// permissions.allow list.
func TestAddClaudeCodeAllowlist(t *testing.T) {
	t.Run("creates file from scratch", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		if err := AddClaudeCodeAllowlist(); err != nil {
			t.Fatalf("AddClaudeCodeAllowlist() failed: %v", err)
		}

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatalf("read settings: %v", err)
		}

		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("parse settings: %v", err)
		}

		perms, ok := cfg["permissions"].(map[string]any)
		if !ok {
			t.Fatalf("expected permissions object")
		}

		allowRaw, ok := perms["allow"].([]any)
		if !ok {
			t.Fatalf("expected allow array")
		}

		if len(allowRaw) != len(claudeCodeMCPTools) {
			t.Fatalf("expected %d tools, got %d", len(claudeCodeMCPTools), len(allowRaw))
		}

		for i, tool := range claudeCodeMCPTools {
			if allowRaw[i] != tool {
				t.Fatalf("expected tool %q at index %d, got %q", tool, i, allowRaw[i])
			}
		}
	})

	t.Run("preserves existing entries", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		existing := `{"attribution":{"commit":""},"permissions":{"allow":["Read","Write","Glob"],"deny":["Read(.env)"]}}`
		if err := os.WriteFile(settingsPath, []byte(existing), 0644); err != nil {
			t.Fatalf("write initial settings: %v", err)
		}

		if err := AddClaudeCodeAllowlist(); err != nil {
			t.Fatalf("AddClaudeCodeAllowlist() failed: %v", err)
		}

		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatalf("read settings: %v", err)
		}

		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("parse settings: %v", err)
		}

		// Check attribution preserved
		if _, ok := cfg["attribution"]; !ok {
			t.Fatalf("expected attribution key to be preserved")
		}

		perms := cfg["permissions"].(map[string]any)

		// Check deny preserved
		deny, ok := perms["deny"].([]any)
		if !ok || len(deny) != 1 || deny[0] != "Read(.env)" {
			t.Fatalf("expected deny list preserved, got %#v", perms["deny"])
		}

		// Check allow has original + new entries
		allow := perms["allow"].([]any)
		expectedLen := 3 + len(claudeCodeMCPTools)
		if len(allow) != expectedLen {
			t.Fatalf("expected %d allow entries, got %d", expectedLen, len(allow))
		}

		// First 3 should be original
		if allow[0] != "Read" || allow[1] != "Write" || allow[2] != "Glob" {
			t.Fatalf("expected original entries preserved at start, got %v %v %v", allow[0], allow[1], allow[2])
		}
	})

	t.Run("idempotent when all tools present", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		// Write settings with all tools already present
		allowJSON, _ := json.Marshal(claudeCodeMCPTools)
		initial := `{"permissions":{"allow":` + string(allowJSON) + `}}`
		if err := os.WriteFile(settingsPath, []byte(initial), 0644); err != nil {
			t.Fatalf("write initial settings: %v", err)
		}

		beforeRaw, _ := os.ReadFile(settingsPath)

		if err := AddClaudeCodeAllowlist(); err != nil {
			t.Fatalf("AddClaudeCodeAllowlist() failed: %v", err)
		}

		afterRaw, _ := os.ReadFile(settingsPath)

		// File should not have been rewritten (early return)
		if string(afterRaw) != string(beforeRaw) {
			t.Fatalf("expected file unchanged when all tools present")
		}
	})

	t.Run("partial existing adds only missing", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		// Include 3 tools and verify only the missing permissions are appended.
		partial := []string{
			claudeCodeMCPTools[0],
			claudeCodeMCPTools[3],
			claudeCodeMCPTools[7],
		}
		allowJSON, _ := json.Marshal(partial)
		initial := `{"permissions":{"allow":` + string(allowJSON) + `}}`
		if err := os.WriteFile(settingsPath, []byte(initial), 0644); err != nil {
			t.Fatalf("write initial settings: %v", err)
		}

		if err := AddClaudeCodeAllowlist(); err != nil {
			t.Fatalf("AddClaudeCodeAllowlist() failed: %v", err)
		}

		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatalf("read settings: %v", err)
		}

		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("parse settings: %v", err)
		}

		allow := cfg["permissions"].(map[string]any)["allow"].([]any)
		if len(allow) != len(claudeCodeMCPTools) {
			t.Fatalf("expected %d tools (no duplicates), got %d", len(claudeCodeMCPTools), len(allow))
		}

		// Verify no duplicates
		seen := make(map[string]int)
		for _, entry := range allow {
			seen[entry.(string)]++
		}
		for tool, count := range seen {
			if count > 1 {
				t.Fatalf("duplicate tool entry: %q (count %d)", tool, count)
			}
		}
	})

	t.Run("read error returns error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(settingsPath, 0755); err != nil {
			t.Fatalf("mkdir as file: %v", err)
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "read settings") {
			t.Fatalf("expected read settings error, got %v", err)
		}
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(settingsPath, []byte("{broken"), 0644); err != nil {
			t.Fatalf("write invalid json: %v", err)
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "parse settings") {
			t.Fatalf("expected parse settings error, got %v", err)
		}
	})

	t.Run("invalid permissions returns error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(settingsPath, []byte(`{"permissions":"bad"}`), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "parse permissions") {
			t.Fatalf("expected parse permissions error, got %v", err)
		}
	})

	t.Run("invalid allow list returns error", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)

		settingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(settingsPath), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(settingsPath, []byte(`{"permissions":{"allow":"bad"}}`), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "parse allow list") {
			t.Fatalf("expected parse allow list error, got %v", err)
		}
	})

	t.Run("marshal allow list error", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)

		jsonMarshalFn = func(any) ([]byte, error) {
			return nil, errors.New("marshal boom")
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "marshal allow list") {
			t.Fatalf("expected marshal allow list error, got %v", err)
		}
	})

	t.Run("marshal permissions error", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)

		calls := 0
		jsonMarshalFn = func(v any) ([]byte, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("marshal perms boom")
			}
			return json.Marshal(v)
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "marshal permissions") {
			t.Fatalf("expected marshal permissions error, got %v", err)
		}
	})

	t.Run("marshal settings error", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)

		jsonMarshalIndentFn = func(any, string, string) ([]byte, error) {
			return nil, errors.New("indent boom")
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "marshal settings") {
			t.Fatalf("expected marshal settings error, got %v", err)
		}
	})

	t.Run("write error returns error", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)

		writeFileFn = func(string, []byte, os.FileMode) error {
			return errors.New("write boom")
		}

		err := AddClaudeCodeAllowlist()
		if err == nil || !strings.Contains(err.Error(), "write settings") {
			t.Fatalf("expected write settings error, got %v", err)
		}
	})

	t.Run("ClaudeCodeSettingsPath uses home dir", func(t *testing.T) {
		resetSetupSeams(t)
		userHomeDir = func() (string, error) { return "/test/home", nil }

		got := ClaudeCodeSettingsPath()
		expected := filepath.Join("/test/home", ".claude", "settings.json")
		if got != expected {
			t.Fatalf("expected %q, got %q", expected, got)
		}
	})
}

// ─── Issue #18: opencode.jsonc regression tests ─────────────────────────────

func TestStripJSONC(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no comments", `{"key":"value"}`, `{"key":"value"}`},
		{"single line comment", "{\n// comment\n\"key\":\"value\"}", "{\n\n\"key\":\"value\"}"},
		{"multi line comment", "{/* block */\"key\":\"value\"}", "{\"key\":\"value\"}"},
		{"comment inside string preserved", `{"key":"val // not a comment"}`, `{"key":"val // not a comment"}`},
		{"escaped quote in string", `{"key":"val\"ue"}`, `{"key":"val\"ue"}`},
		{"trailing single-line comment", "{\"key\":\"value\" // inline\n}", "{\"key\":\"value\" \n}"},
		{"empty input", "", ""},
		{"only comments", "// nothing here\n/* also nothing */", "\n"},
		{"comment at EOF without newline", "{\"a\":1}// trailing", "{\"a\":1}"},
		{"unterminated multi-line comment", "{\"a\":1}/* never closed", "{\"a\":1}"},
		{"block comment with stars", "{/* ** fancy ** */\"a\":1}", "{\"a\":1}"},
		{"multi-line block comment preserves newlines", "{\n/* line1\nline2 */\n\"a\":1}", "{\n\n\"a\":1}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := string(stripJSONC([]byte(tt.input)))
			if got != tt.want {
				t.Fatalf("stripJSONC(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestOpenCodeConfigPathPrefersJSONC(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "")

	// When .jsonc exists, return .jsonc path
	statFn = func(name string) (os.FileInfo, error) {
		if strings.HasSuffix(name, "opencode.jsonc") {
			return nil, nil // exists
		}
		return nil, os.ErrNotExist
	}

	got := openCodeConfigPath()
	expected := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	if got != expected {
		t.Fatalf("expected %s, got %s", expected, got)
	}
}

func TestOpenCodeConfigPathFallsBackToJSON(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "")

	// When .jsonc does NOT exist, return .json path
	statFn = func(name string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}

	got := openCodeConfigPath()
	expected := filepath.Join(home, ".config", "opencode", "opencode.json")
	if got != expected {
		t.Fatalf("expected %s, got %s", expected, got)
	}
}

func TestOpenCodeTUIConfigPathPrefersJSONC(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "")

	statFn = func(name string) (os.FileInfo, error) {
		if strings.HasSuffix(name, "tui.jsonc") {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}

	got := openCodeTUIConfigPath()
	expected := filepath.Join(home, ".config", "opencode", "tui.jsonc")
	if got != expected {
		t.Fatalf("expected %s, got %s", expected, got)
	}
}

func TestOpenCodeTUIConfigPathFallsBackToJSON(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "")

	statFn = func(name string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}

	got := openCodeTUIConfigPath()
	expected := filepath.Join(home, ".config", "opencode", "tui.json")
	if got != expected {
		t.Fatalf("expected %s, got %s", expected, got)
	}
}

func TestOpenCodeConfigPathXDGWithJSONC(t *testing.T) {
	resetSetupSeams(t)
	_ = useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "/custom/xdg")

	statFn = func(name string) (os.FileInfo, error) {
		if strings.HasSuffix(name, "opencode.jsonc") {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}

	got := openCodeConfigPath()
	expected := filepath.Join("/custom/xdg", "opencode", "opencode.jsonc")
	if got != expected {
		t.Fatalf("expected %s, got %s", expected, got)
	}
}

func TestOpenCodeConfigPathWindowsWithJSONC(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "windows"
	t.Setenv("APPDATA", "C:/Users/test/AppData/Roaming")
	t.Setenv("XDG_CONFIG_HOME", "")

	statFn = func(name string) (os.FileInfo, error) {
		if strings.HasSuffix(name, "opencode.jsonc") {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}

	got := openCodeConfigPath()
	// OpenCode uses ~/.config/opencode/ on all platforms, not %APPDATA%
	expected := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	if got != expected {
		t.Fatalf("expected %s, got %s", expected, got)
	}
}

func TestInjectOpenCodeMCPHandlesJSONC(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "")

	configDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Create a .jsonc file with comments
	jsoncPath := filepath.Join(configDir, "opencode.jsonc")
	content := `{
  // This is a comment
  "theme": "kanagawa",
  "mcp": {
    /* existing server */
    "other": {"type": "local", "command": ["foo"]}
  }
}`
	if err := os.WriteFile(jsoncPath, []byte(content), 0644); err != nil {
		t.Fatalf("write jsonc: %v", err)
	}

	// statFn should find the .jsonc file
	statFn = os.Stat

	if err := injectOpenCodeMCP(); err != nil {
		t.Fatalf("injectOpenCodeMCP with JSONC failed: %v", err)
	}

	// Verify engram was added to the .jsonc file
	raw, err := os.ReadFile(jsoncPath)
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(stripJSONC(raw), &cfg); err != nil {
		t.Fatalf("result should be valid JSONC: %v", err)
	}
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		t.Fatalf("expected mcp object in result")
	}
	if _, ok := mcp["engram"]; !ok {
		t.Fatalf("expected engram to be registered")
	}
	if _, ok := mcp["other"]; !ok {
		t.Fatalf("expected existing 'other' entry to be preserved")
	}
}

func TestInjectOpenCodeTUIPluginHandlesJSONC(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	t.Setenv("XDG_CONFIG_HOME", "")

	configDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	jsoncPath := filepath.Join(configDir, "tui.jsonc")
	content := `{
  // Keep existing plugins
  "$schema": "https://opencode.ai/tui.json",
  "plugin": [
    "existing-plugin"
  ]
}`
	if err := os.WriteFile(jsoncPath, []byte(content), 0644); err != nil {
		t.Fatalf("write jsonc: %v", err)
	}

	statFn = os.Stat

	if err := injectOpenCodeTUIPlugin(); err != nil {
		t.Fatalf("injectOpenCodeTUIPlugin with JSONC failed: %v", err)
	}

	raw, err := os.ReadFile(jsoncPath)
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("result should be valid JSON: %v", err)
	}
	plugins, ok := cfg["plugin"].([]any)
	if !ok {
		t.Fatalf("expected plugin array in result")
	}
	if len(plugins) != 2 {
		t.Fatalf("expected 2 plugins in result, got %v", plugins)
	}
	if plugins[0] != "existing-plugin" || plugins[1] != openCodeSubagentStatuslinePlugin {
		t.Fatalf("unexpected plugins after injection: %v", plugins)
	}
}

// ─── Issue #112: OpenCode MCP absolute-path config ───────────────────────────

// TestInjectOpenCodeMCPUsesResolvedCommand verifies that injectOpenCodeMCP()
// writes the absolute binary path from os.Executable() on all platforms
// (issue #113: headless environments where PATH may not include user tools).
func TestInjectOpenCodeMCPUsesResolvedCommand(t *testing.T) {
	for _, tc := range []struct {
		goos string
		exe  string
	}{
		{"windows", `C:\Users\user\bin\engram.exe`},
		{"linux", "/usr/local/bin/engram"},
		{"darwin", "/opt/homebrew/bin/engram"},
	} {
		t.Run(tc.goos+" writes absolute path in command array", func(t *testing.T) {
			resetSetupSeams(t)
			home := useTestHome(t)
			runtimeGOOS = tc.goos
			osExecutable = func() (string, error) { return tc.exe, nil }
			t.Setenv("XDG_CONFIG_HOME", "")

			configDir := filepath.Join(home, ".config", "opencode")
			if err := os.MkdirAll(configDir, 0755); err != nil {
				t.Fatalf("mkdir config dir: %v", err)
			}

			if err := injectOpenCodeMCP(); err != nil {
				t.Fatalf("injectOpenCodeMCP failed: %v", err)
			}

			raw, err := os.ReadFile(filepath.Join(configDir, "opencode.json"))
			if err != nil {
				t.Fatalf("read config: %v", err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatalf("parse config: %v", err)
			}
			mcp := cfg["mcp"].(map[string]any)
			engram := mcp["engram"].(map[string]any)
			cmd := engram["command"].([]any)
			if len(cmd) == 0 {
				t.Fatalf("expected non-empty command array")
			}
			first := cmd[0].(string)
			if first == "engram" {
				t.Fatalf("expected absolute path on %s, got bare 'engram'", tc.goos)
			}
			if !strings.Contains(first, "engram") {
				t.Fatalf("expected engram in command path, got %q", first)
			}
			// Remaining args should be the MCP flags
			if len(cmd) != 3 || cmd[1] != "mcp" || cmd[2] != "--tools=agent" {
				t.Fatalf("expected args [<path> mcp --tools=agent], got %v", cmd)
			}
		})
	}

	t.Run("executable error falls back to bare engram on all platforms", func(t *testing.T) {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			t.Run(goos, func(t *testing.T) {
				resetSetupSeams(t)
				home := useTestHome(t)
				runtimeGOOS = goos
				osExecutable = func() (string, error) { return "", errors.New("no executable") }
				t.Setenv("XDG_CONFIG_HOME", "")

				configDir := filepath.Join(home, ".config", "opencode")
				if err := os.MkdirAll(configDir, 0755); err != nil {
					t.Fatalf("mkdir config dir: %v", err)
				}

				if err := injectOpenCodeMCP(); err != nil {
					t.Fatalf("injectOpenCodeMCP failed: %v", err)
				}

				raw, err := os.ReadFile(filepath.Join(configDir, "opencode.json"))
				if err != nil {
					t.Fatalf("read config: %v", err)
				}
				var cfg map[string]any
				if err := json.Unmarshal(raw, &cfg); err != nil {
					t.Fatalf("parse config: %v", err)
				}
				mcp := cfg["mcp"].(map[string]any)
				engram := mcp["engram"].(map[string]any)
				cmd := engram["command"].([]any)
				if len(cmd) == 0 {
					t.Fatalf("expected non-empty command array")
				}
				if got := cmd[0].(string); got != "engram" {
					t.Fatalf("expected fallback to bare 'engram' when os.Executable fails, got %q", got)
				}
			})
		}
	})
}

// TestInstallOpenCodeWarningUsesResolvedCommand verifies that when MCP injection
// fails, the warning message printed to stderr uses the resolved absolute command
// path so the user's manual config snippet contains the correct binary path even
// in headless/systemd environments (issue #113).
func TestInstallOpenCodeWarningUsesResolvedCommand(t *testing.T) {
	for _, tc := range []struct {
		goos string
		exe  string
	}{
		{"windows", `C:\bin\engram.exe`},
		{"linux", "/nonexistent/bin/engram"},  // non-existent so EvalSymlinks is a no-op
		{"darwin", "/nonexistent/bin/engram"}, // non-existent so EvalSymlinks is a no-op
	} {
		t.Run(tc.goos+" warning contains absolute path", func(t *testing.T) {
			resetSetupSeams(t)
			home := useTestHome(t)
			runtimeGOOS = tc.goos
			osExecutable = func() (string, error) { return tc.exe, nil }
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

			// Force MCP injection to fail so the warning branch is exercised
			injectOpenCodeMCPFn = func() error {
				return errors.New("cannot write config")
			}

			// Capture stderr
			origStderr := os.Stderr
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			os.Stderr = w

			_, installErr := installOpenCode()
			w.Close()
			os.Stderr = origStderr

			if installErr != nil {
				t.Fatalf("installOpenCode should not fail when MCP injection is non-fatal: %v", installErr)
			}

			buf := make([]byte, 4096)
			n, _ := r.Read(buf)
			stderr := string(buf[:n])

			// Warning must reference the binary path — not just bare "engram"
			if !strings.Contains(stderr, "engram") {
				t.Fatalf("expected engram path in warning on %s, got:\n%s", tc.goos, stderr)
			}
			// Must NOT be the bare "engram" unquoted form (since we have an absolute path)
			if strings.Contains(stderr, `["engram",`) {
				t.Fatalf("expected absolute path (not bare engram) in warning message, got:\n%s", stderr)
			}
		})
	}
}

// ─── Issue #113: OpenCode plugin ENGRAM_BIN bake-in ─────────────────────────

// TestPatchEngramBINLine verifies that patchEngramBINLine() preserves an
// explicit environment override and uses a baked absolute or bare fallback.
func TestPatchEngramBINLine(t *testing.T) {
	const original = `const ENGRAM_BIN = optionalEnvironmentValue(process.env.ENGRAM_BIN) ?? "engram"`

	t.Run("bakes in an absolute fallback without Bun", func(t *testing.T) {
		result := string(patchEngramBINLine([]byte(original), "/usr/local/bin/engram"))
		want := `const ENGRAM_BIN = optionalEnvironmentValue(process.env.ENGRAM_BIN) ?? "/usr/local/bin/engram"`
		if result != want {
			t.Fatalf("patched line = %q, want %q", result, want)
		}
		if strings.Contains(result, `Bun.which`) {
			t.Fatalf("installed Node adapter must not reference Bun, got:\n%s", result)
		}
	})

	t.Run("Windows path with backslashes is JSON-quoted correctly", func(t *testing.T) {
		result := string(patchEngramBINLine([]byte(original), `C:\Users\user\bin\engram.exe`))
		if !strings.Contains(result, `"C:\\Users\\user\\bin\\engram.exe"`) {
			t.Fatalf("must include JSON-quoted Windows binary path, got:\n%s", result)
		}
		if strings.Contains(result, `Bun.which`) {
			t.Fatalf("installed Node adapter must not reference Bun, got:\n%s", result)
		}
	})

	t.Run("preserves bare engram fallback when os.Executable failed", func(t *testing.T) {
		result := string(patchEngramBINLine([]byte(original), "engram"))
		if result != original {
			t.Fatalf("bare fallback = %q, want %q", result, original)
		}
	})

	t.Run("does not modify source if marker is absent", func(t *testing.T) {
		src := []byte(`// already patched\nconst ENGRAM_BIN = process.env.ENGRAM_BIN ?? "/bin/engram"`)
		result := patchEngramBINLine(src, "/new/bin/engram")
		// Marker not found — returns original unchanged
		if string(result) != string(src) {
			t.Fatalf("expected no-op when marker absent, got:\n%s", string(result))
		}
	})

	t.Run("only replaces first occurrence", func(t *testing.T) {
		doubled := original + "\n" + original
		result := string(patchEngramBINLine([]byte(doubled), "/bin/engram"))
		// One line should be replaced, the other should remain as-is
		if strings.Count(result, `?? "engram"`) != 1 {
			t.Fatalf("expected exactly one original line to remain, got:\n%s", result)
		}
	})
}

// TestInstallOpenCodeBakesENGRAMBIN verifies that installOpenCode() writes a
// Node-compatible plugin file with an absolute or bare command fallback.
func TestInstallOpenCodeBakesENGRAMBIN(t *testing.T) {
	t.Run("installed plugin contains absolute path fallback without Bun", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		osExecutable = func() (string, error) { return "/usr/local/bin/engram", nil }
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

		result, err := installOpenCode()
		if err != nil {
			t.Fatalf("installOpenCode failed: %v", err)
		}
		if result.Agent != "opencode" {
			t.Fatalf("unexpected agent: %q", result.Agent)
		}

		pluginPath := filepath.Join(home, "xdg", "opencode", "plugins", "engram.ts")
		raw, err := os.ReadFile(pluginPath)
		if err != nil {
			t.Fatalf("read installed plugin: %v", err)
		}
		content := string(raw)

		// Must have env var override as first priority
		if !strings.Contains(content, `process.env.ENGRAM_BIN`) {
			t.Fatalf("installed plugin must keep process.env.ENGRAM_BIN override")
		}
		if strings.Contains(content, `Bun.which`) {
			t.Fatalf("installed Node plugin must not reference Bun, got:\n%s", content)
		}
		if !strings.Contains(content, `const ENGRAM_BIN = optionalEnvironmentValue(process.env.ENGRAM_BIN) ?? "/usr/local/bin/engram"`) {
			t.Fatalf("installed plugin must contain the expected absolute fallback, got:\n%s", content)
		}
		if !strings.Contains(content, `return value?.trim() ? value : undefined`) {
			t.Fatalf("installed plugin must treat blank and whitespace ENGRAM_BIN overrides as unset, got:\n%s", content)
		}
		// Source plugin file must remain unchanged (no patching of the template)
		srcRaw, err := openCodeReadFile("plugins/opencode/engram.ts")
		if err != nil {
			t.Fatalf("read embedded plugin: %v", err)
		}
		if !strings.Contains(string(srcRaw), `?? "engram"`) {
			t.Fatalf("source embedded plugin must remain unpatched")
		}
	})

	t.Run("ENGRAM_BIN env var still takes precedence at runtime", func(t *testing.T) {
		// We verify by inspection: the installed plugin must use ?? so that a
		// truthy process.env.ENGRAM_BIN short-circuits before the baked-in path.
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		osExecutable = func() (string, error) { return "/usr/local/bin/engram", nil }
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

		if _, err := installOpenCode(); err != nil {
			t.Fatalf("installOpenCode failed: %v", err)
		}

		pluginPath := filepath.Join(home, "xdg", "opencode", "plugins", "engram.ts")
		raw, err := os.ReadFile(pluginPath)
		if err != nil {
			t.Fatalf("read installed plugin: %v", err)
		}
		content := string(raw)

		// The line must have the form:
		// const ENGRAM_BIN = optionalEnvironmentValue(process.env.ENGRAM_BIN) ?? "/abs/path"
		// where process.env.ENGRAM_BIN remains the leftmost input (wins when nonblank).
		envIdx := strings.Index(content, `process.env.ENGRAM_BIN`)
		absIdx := strings.Index(content, `"/usr/local/bin/engram"`)
		if envIdx == -1 || absIdx == -1 || strings.Contains(content, `Bun.which`) {
			t.Fatalf("missing Node-compatible ENGRAM_BIN line in installed plugin:\n%s", content)
		}
		if envIdx >= absIdx {
			t.Fatalf("wrong operator precedence in ENGRAM_BIN line:\n%s", content)
		}
	})

	t.Run("os.Executable fallback preserves the bare command", func(t *testing.T) {
		resetSetupSeams(t)
		home := useTestHome(t)
		runtimeGOOS = "linux"
		osExecutable = func() (string, error) { return "", errors.New("no executable") }
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

		if _, err := installOpenCode(); err != nil {
			t.Fatalf("installOpenCode failed: %v", err)
		}

		pluginPath := filepath.Join(home, "xdg", "opencode", "plugins", "engram.ts")
		raw, err := os.ReadFile(pluginPath)
		if err != nil {
			t.Fatalf("read installed plugin: %v", err)
		}
		content := string(raw)

		if !strings.Contains(content, `const ENGRAM_BIN = optionalEnvironmentValue(process.env.ENGRAM_BIN) ?? "engram"`) {
			t.Fatalf("must preserve the normalized bare fallback when os.Executable fails, got:\n%s", content)
		}
		if strings.Contains(content, `Bun.which`) {
			t.Fatalf("installed Node plugin must not reference Bun, got:\n%s", content)
		}
	})
}

// ─── Issue #116: Sub-agent session inflation fix ─────────────────────────────

// TestPluginSubAgentFiltering verifies that the installed plugin source
// contains the necessary logic to:
//
//	a) read session data from event.properties.info (not event.properties)
//	b) suppress child sessions only when authoritative parentID is present
//	c) track sub-agent IDs in subAgentSessions for cross-hook suppression
func TestEnsureClaudeCodeUserMCPUsesClaudeManagedUserConfig(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	path := filepath.Join(home, ".claude.json")
	command := filepath.Join(t.TempDir(), "engram")
	claude := filepath.Join(t.TempDir(), "claude")
	osExecutable = func() (string, error) { return command, nil }
	lookPathFn = func(string) (string, error) { return claude, nil }
	var calls [][]string
	runCommand = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"mcpServers":{"engram":{"type":"stdio","command":%q,"args":["mcp","--tools=agent"]}}}`, command)), 0644); err != nil {
			t.Fatalf("simulate Claude config write: %v", err)
		}
		return nil, nil
	}
	if err := ensureClaudeCodeUserMCP(runCommand); err != nil {
		t.Fatalf("ensure absent registration: %v", err)
	}
	want := [][]string{{claude, "mcp", "add", "--transport", "stdio", "--scope", "user", "engram", "--", command, "mcp", "--tools=agent"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("commands = %#v, want %#v (Claude must own the config write)", calls, want)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected simulated Claude config write at %s: %v", path, err)
	}
}

func TestEnsureClaudeCodeUserMCPConflictAndRecovery(t *testing.T) {
	command := filepath.Join(t.TempDir(), "engram")
	claude := filepath.Join(t.TempDir(), "claude")
	config := func(command string) string {
		return fmt.Sprintf(`{"mcpServers":{"engram":{"type":"stdio","command":%q,"args":["mcp","--tools=agent"]}}}`, command)
	}
	prepare := func(t *testing.T, contents string) (string, *[][]string) {
		t.Helper()
		resetSetupSeams(t)
		home := useTestHome(t)
		path := filepath.Join(home, ".claude.json")
		if contents != "" {
			if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
				t.Fatalf("seed Claude config: %v", err)
			}
		}
		osExecutable = func() (string, error) { return command, nil }
		lookPathFn = func(string) (string, error) { return claude, nil }
		calls := [][]string{}
		runCommand = func(name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			return nil, nil
		}
		return path, &calls
	}

	t.Run("exact match is a no-op", func(t *testing.T) {
		_, calls := prepare(t, config(command))
		if err := ensureClaudeCodeUserMCP(runCommand); err != nil {
			t.Fatalf("ensure exact entry: %v", err)
		}
		if len(*calls) != 0 {
			t.Fatalf("commands = %#v, want none", *calls)
		}
	})

	for _, tc := range []struct {
		name     string
		typeJSON string
		entry    string
		wantOK   bool
	}{
		{name: "implicit stdio", wantOK: true},
		{name: "explicit null", typeJSON: `"type":null,`},
		{name: "empty type", typeJSON: `"type":"",`},
		{name: "other type", typeJSON: `"type":"sse",`},
		{name: "case variant overrides other type", typeJSON: `"type":"sse","Type":"stdio",`},
		{name: "case variant overrides null type", typeJSON: `"type":null,"Type":"stdio",`},
		{name: "reverse case variant overrides other type", typeJSON: `"Type":"stdio","type":"sse",`},
		{name: "exact stdio wins over case variant", typeJSON: `"type":"stdio","Type":"sse",`, wantOK: true},
		{name: "malformed type", typeJSON: `"type":42,`},
		{name: "relative command", entry: `"command":%q,"args":["mcp","--tools=agent"]`},
		{name: "different args", entry: `"command":%q,"args":["mcp"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := tc.entry
			if entry == "" {
				entry = `"command":%q,"args":["mcp","--tools=agent"]`
			}
			entryCommand := command
			if tc.name == "relative command" {
				entryCommand = "engram"
			}
			contents := fmt.Sprintf(`{"mcpServers":{"engram":{%s%s}}}`, tc.typeJSON, fmt.Sprintf(entry, entryCommand))
			path, calls := prepare(t, contents)
			err := ensureClaudeCodeUserMCP(runCommand)
			wantError := "conflict"
			if tc.name == "malformed type" {
				wantError = "parse"
			}
			if tc.wantOK && err != nil || !tc.wantOK && (err == nil || !strings.Contains(err.Error(), wantError)) {
				t.Fatalf("error = %v, want success=%t", err, tc.wantOK)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil || string(after) != contents || len(*calls) != 0 {
				t.Fatalf("read error=%v calls=%#v config changed=%t", readErr, *calls, string(after) != contents)
			}
		})
	}

	t.Run("mismatch is not clobbered", func(t *testing.T) {
		path, calls := prepare(t, config(`C:\Custom\engram.exe`))
		before, _ := os.ReadFile(path)
		err := ensureClaudeCodeUserMCP(runCommand)
		after, _ := os.ReadFile(path)
		if err == nil || !strings.Contains(err.Error(), "conflict") || len(*calls) != 0 || string(before) != string(after) {
			t.Fatalf("error=%v calls=%#v config changed=%t", err, *calls, string(before) != string(after))
		}
	})

	t.Run("malformed config fails closed", func(t *testing.T) {
		_, calls := prepare(t, "{")
		err := ensureClaudeCodeUserMCP(runCommand)
		if err == nil || !strings.Contains(err.Error(), "parse") || len(*calls) != 0 {
			t.Fatalf("error=%v calls=%#v", err, *calls)
		}
	})

	t.Run("postcheck failure rolls back", func(t *testing.T) {
		_, calls := prepare(t, "")
		err := ensureClaudeCodeUserMCP(runCommand)
		if err == nil || !strings.Contains(err.Error(), "verify") {
			t.Fatalf("error = %v", err)
		}
		want := [][]string{
			{claude, "mcp", "add", "--transport", "stdio", "--scope", "user", "engram", "--", command, "mcp", "--tools=agent"},
			{claude, "mcp", "remove", "engram", "--scope", "user"},
		}
		if !reflect.DeepEqual(*calls, want) {
			t.Fatalf("commands=%#v want=%#v", *calls, want)
		}
	})

	t.Run("rollback failure retains verification failure", func(t *testing.T) {
		_, calls := prepare(t, "")
		runCommand = func(name string, args ...string) ([]byte, error) {
			*calls = append(*calls, append([]string{name}, args...))
			if args[1] == "remove" {
				return nil, errors.New("rollback denied")
			}
			return nil, nil
		}
		err := ensureClaudeCodeUserMCP(runCommand)
		if err == nil || !strings.Contains(err.Error(), "verify") || !strings.Contains(err.Error(), "rollback denied") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("add error recheck handles races", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			contents string
			want     string
		}{
			{name: "exact succeeds", contents: config(command)},
			{name: "mismatch conflicts", contents: config(`C:\Custom\engram.exe`), want: "conflict"},
			{name: "absent returns add error", want: "already exists"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path, calls := prepare(t, "")
				runCommand = func(name string, args ...string) ([]byte, error) {
					*calls = append(*calls, append([]string{name}, args...))
					if tc.contents != "" {
						if err := os.WriteFile(path, []byte(tc.contents), 0644); err != nil {
							t.Fatalf("simulate racing config: %v", err)
						}
					}
					return nil, errors.New("already exists")
				}
				err := ensureClaudeCodeUserMCP(runCommand)
				if tc.want == "" && err != nil {
					t.Fatalf("error = %v, want nil", err)
				}
				if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
			})
		}
	})
}

func TestClaudeCodeUserMCPPathUsesClaudeJSONLocations(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	if got, want := ClaudeCodeUserMCPPath(), filepath.Join(home, ".claude.json"); got != want {
		t.Fatalf("default path = %q, want %q", got, want)
	}
	root := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	if got, want := ClaudeCodeUserMCPPath(), filepath.Join(root, ".claude.json"); got != want {
		t.Fatalf("override path = %q, want %q", got, want)
	}

	t.Run("override config is inspected without invoking Claude", func(t *testing.T) {
		resetSetupSeams(t)
		useTestHome(t)
		override := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", override)
		command := filepath.Join(t.TempDir(), "engram")
		osExecutable = func() (string, error) { return command, nil }
		if err := os.WriteFile(ClaudeCodeUserMCPPath(), []byte(fmt.Sprintf(`{"mcpServers":{"engram":{"type":"stdio","command":%q,"args":["mcp","--tools=agent"]}}}`, command)), 0644); err != nil {
			t.Fatalf("write overridden Claude config: %v", err)
		}
		lookPathFn = func(string) (string, error) {
			t.Fatal("exact overridden config must not locate Claude")
			return "", nil
		}
		if err := ensureClaudeCodeUserMCP(runCommand); err != nil {
			t.Fatalf("ensure overridden exact config: %v", err)
		}
	})
}

func TestPluginSubAgentFiltering(t *testing.T) {
	resetSetupSeams(t)
	home := useTestHome(t)
	runtimeGOOS = "linux"
	osExecutable = func() (string, error) { return "/usr/local/bin/engram", nil }
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	if _, err := installOpenCode(); err != nil {
		t.Fatalf("installOpenCode failed: %v", err)
	}

	pluginPath := filepath.Join(home, "xdg", "opencode", "plugins", "engram.ts")
	raw, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatalf("read installed plugin: %v", err)
	}
	content := string(raw)

	// a) Session data must be read from event.properties.info
	if !strings.Contains(content, `event.properties as any)?.info`) {
		t.Fatalf("plugin must read session data from event.properties.info, got:\n%s", content)
	}

	// b) parentID check: sub-agents with a parentID must not register sessions
	if !strings.Contains(content, `parentID`) {
		t.Fatalf("plugin must check parentID to detect sub-agent sessions")
	}

	// b) Titles are descriptive only and must not determine session ownership.
	if strings.Contains(content, `title.endsWith(" subagent)")`) {
		t.Fatal("plugin must not use title suffixes to detect child sessions")
	}

	// b) isSubAgent gate: must guard ensureSession() call
	if !strings.Contains(content, `isSubAgent`) {
		t.Fatalf("plugin must use isSubAgent flag to gate ensureSession()")
	}

	// c) subAgentSessions set must exist for cross-hook suppression
	if !strings.Contains(content, `subAgentSessions`) {
		t.Fatalf("plugin must define subAgentSessions set for cross-hook suppression")
	}

	// Verify ensureSession itself guards against sub-agent sessions
	if !strings.Contains(content, `subAgentSessions.has(sessionId)`) {
		t.Fatalf("ensureSession must check subAgentSessions before registering")
	}

	// session.deleted must invalidate the full hierarchy, retaining tombstones
	// while clearing every invalidated session from runtime caches.
	for _, snippet := range []string{
		`invalidateSessionTree(sessionId)`,
		`invalidSessions.add(invalidID)`,
		`knownSessions.delete(invalidID)`,
		`subAgentSessions.delete(invalidID)`,
		`parentSessions.delete(invalidID)`,
		`toolCounts.delete(invalidID)`,
		`lastNudgeTime.delete(invalidID)`,
	} {
		if !strings.Contains(content, snippet) {
			t.Fatalf("session.deleted hierarchy invalidation must contain %q", snippet)
		}
	}
}
