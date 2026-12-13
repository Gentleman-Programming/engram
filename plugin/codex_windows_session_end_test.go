package plugin_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type codexHooksManifest struct {
	Hooks map[string][]struct {
		Hooks []struct {
			Type           string `json:"type"`
			Command        string `json:"command"`
			CommandWindows string `json:"commandWindows"`
			Timeout        int    `json:"timeout"`
		} `json:"hooks"`
	} `json:"hooks"`
}

func TestCodexSessionEndHook(t *testing.T) {
	root := repoRoot(t)

	t.Run("declares SessionEnd adapters within the timeout cap", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "plugin", "codex", "hooks", "hooks.json"))
		if err != nil {
			t.Fatalf("read hooks manifest: %v", err)
		}

		var manifest codexHooksManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatalf("parse hooks manifest: %v", err)
		}

		const wantUnix = `"${PLUGIN_ROOT}/scripts/session-end.sh"`
		const wantWindows = `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "${PLUGIN_ROOT}\scripts\session-end.ps1"`
		for _, group := range manifest.Hooks["SessionEnd"] {
			for _, hook := range group.Hooks {
				if hook.Type == "command" && hook.Command == wantUnix && hook.CommandWindows == wantWindows && hook.Timeout == 3 {
					return
				}
			}
		}
		t.Fatalf("SessionEnd hook must declare command %q, commandWindows %q, and timeout 3", wantUnix, wantWindows)
	})

	t.Run("does not close sessions from Stop", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "plugin", "codex", "hooks", "hooks.json"))
		if err != nil {
			t.Fatalf("read hooks manifest: %v", err)
		}

		var manifest codexHooksManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatalf("parse hooks manifest: %v", err)
		}
		for _, group := range manifest.Hooks["Stop"] {
			for _, hook := range group.Hooks {
				if strings.Contains(hook.Command, "session-stop") || strings.Contains(hook.Command, "session-end") ||
					strings.Contains(hook.CommandWindows, "session-stop") || strings.Contains(hook.CommandWindows, "session-end") {
					t.Fatalf("Stop must not contain an Engram session-closure handler: command=%q commandWindows=%q", hook.Command, hook.CommandWindows)
				}
			}
		}
	})

	t.Run("provides bounded SessionEnd adapters", func(t *testing.T) {
		for _, oldName := range []string{"session-stop.ps1", "session-stop.sh"} {
			oldPath := filepath.Join(root, "plugin", "codex", "scripts", oldName)
			if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
				t.Errorf("obsolete adapter %s must not remain", oldPath)
			}
		}

		path := filepath.Join(root, "plugin", "codex", "scripts", "session-end.ps1")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read Windows session-end adapter: %v", err)
		}
		content := string(data)
		for _, required := range []string{"[Console]::In.ReadToEnd()", "engram hook codex-session-end", "*> $null", "exit 0"} {
			if !strings.Contains(content, required) {
				t.Errorf("Windows session-end adapter must contain %q", required)
			}
		}

		shellPath := filepath.Join(root, "plugin", "codex", "scripts", "session-end.sh")
		shellData, err := os.ReadFile(shellPath)
		if err != nil {
			t.Fatalf("read Unix session-end adapter: %v", err)
		}
		if !strings.Contains(string(shellData), "engram hook codex-session-end >/dev/null 2>&1") {
			t.Error("Unix adapter must delegate bounded closure with detached output")
		}
	})

	t.Run("bumps the Codex plugin version", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "plugin", "codex", ".codex-plugin", "plugin.json"))
		if err != nil {
			t.Fatalf("read Codex plugin manifest: %v", err)
		}
		var manifest pluginJSON
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatalf("parse Codex plugin manifest: %v", err)
		}
		if manifest.Version != "0.1.5" {
			t.Errorf("Codex plugin version = %q, want 0.1.5", manifest.Version)
		}
	})
}

type codexSessionEndCapture struct {
	port                  string
	requests, directories chan string
	projectAt, endAt      atomic.Pointer[time.Time]
}

// Each adapter invocation owns its listener and captures, even if it fails
// after posting and never consumes its request.
func newCodexSessionEndCapture(t *testing.T) *codexSessionEndCapture {
	t.Helper()
	capture := &codexSessionEndCapture{requests: make(chan string, 1), directories: make(chan string, 1)}
	var received atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		if r.URL.Path == "/project/current" {
			capture.projectAt.CompareAndSwap(nil, &now)
			_, _ = w.Write([]byte(`{"project":"end-project","project_source":"config"}`))
			return
		}
		if r.URL.Path == "/runtime-sessions/end" {
			capture.endAt.CompareAndSwap(nil, &now)
		}
		if received.Swap(true) {
			t.Error("duplicate SessionEnd request")
			return
		}
		var payload struct{ ID, Project, Directory string }
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Project != "end-project" || payload.Directory == "" {
			t.Error("invalid canonical end payload")
		}
		if strings.HasPrefix(payload.ID, "session-é") {
			capture.directories <- payload.Directory
		}
		capture.requests <- r.Method + " " + r.URL.EscapedPath() + " " + payload.ID
		_, _ = w.Write([]byte(`{"id":"session id/with?characters","status":"ended"}`))
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		if !t.Failed() && len(capture.requests) != 0 {
			t.Errorf("unconsumed SessionEnd request %q", <-capture.requests)
		}
	})
	port, ok := strings.CutPrefix(server.Listener.Addr().String(), "127.0.0.1:")
	if !ok {
		t.Fatalf("SessionEnd requires IPv4 loopback, got %s", server.Listener.Addr())
	}
	capture.port = port
	return capture
}

func TestCodexSessionEndCaptureIsolation(t *testing.T) {
	client := &http.Client{Timeout: 3 * time.Second}
	post := func(capture *codexSessionEndCapture, id string) {
		t.Helper()
		body := strings.NewReader(`{"id":"` + id + `","project":"end-project","directory":"test"}`)
		resp, err := client.Post("http://127.0.0.1:"+capture.port+"/runtime-sessions/end", "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	first := newCodexSessionEndCapture(t)
	post(first, "first")
	second := newCodexSessionEndCapture(t)
	if len(second.requests) != 0 {
		t.Fatal("second capture inherited the unread first request")
	}
	post(second, "second")
	for id, capture := range map[string]*codexSessionEndCapture{"first": first, "second": second} {
		select {
		case got := <-capture.requests:
			if got != "POST /runtime-sessions/end "+id {
				t.Errorf("%s capture got %q", id, got)
			}
		default:
			t.Errorf("missing %s request", id)
		}
	}
}

func TestCodexWindowsSessionEndAdapter(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows PowerShell")
	}

	root := repoRoot(t)
	source, err := os.ReadFile(filepath.Join(root, "plugin", "codex", "scripts", "session-end.ps1"))
	if err != nil {
		t.Fatalf("read adapter: %v", err)
	}
	pluginRoot := filepath.Join(t.TempDir(), "plugin root with spaces")
	adapterPath := filepath.Join(pluginRoot, "scripts", "session-end.ps1")
	if err := os.MkdirAll(filepath.Dir(adapterPath), 0o755); err != nil {
		t.Fatalf("create adapter directory: %v", err)
	}
	if err := os.WriteFile(adapterPath, source, 0o644); err != nil {
		t.Fatalf("copy adapter: %v", err)
	}

	t.Run("posts an escaped session ID through a path containing spaces", func(t *testing.T) {
		capture := newCodexSessionEndCapture(t)
		port, requests := capture.port, capture.requests
		t.Cleanup(func() {
			arrival := func(at *time.Time) string {
				if at == nil {
					return "unobserved"
				}
				return at.UTC().Format(time.RFC3339Nano)
			}
			t.Logf("SessionEnd HTTP arrivals UTC: project=%s end=%s", arrival(capture.projectAt.Load()), arrival(capture.endAt.Load()))
		})
		// Only this invocation uses a traced copy. The UTF-8, manifest and
		// failure cases still run the literal adapter through a path with spaces.
		traced := tracedSessionEndAdapter(t, source)
		stdout, stderr, code := runCodexWindowsSessionEnd(t, traced, `{"session_id":"session id/with?characters"}`, &port)
		if code != 0 || stdout != "" || stderr != "" {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want silent exit 0", code, stdout, stderr)
		}
		select {
		case got := <-requests:
			if got != "POST /runtime-sessions/end session id/with?characters" {
				t.Errorf("request = %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("adapter did not post to the loopback server")
		}
	})

	t.Run("preserves UTF-8 identity and directory", func(t *testing.T) {
		capture := newCodexSessionEndCapture(t)
		port, requests := capture.port, capture.requests
		cwd := filepath.Join(t.TempDir(), "日本語-é")
		if err := os.Mkdir(cwd, 0o755); err != nil {
			t.Fatal(err)
		}
		id := "session-é-日本語"
		input, err := json.Marshal(map[string]string{"session_id": id, "cwd": cwd})
		if err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code := runCodexWindowsPowerShell(t, adapterPath, string(input), &port, 3*time.Second)
		if code != 0 || stdout != "" || stderr != "" {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		select {
		case got := <-requests:
			if got != "POST /runtime-sessions/end "+id {
				t.Fatalf("identity changed: %q", got)
			}
			if got := <-capture.directories; got != cwd {
				t.Fatalf("directory=%q, want %q", got, cwd)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing UTF-8 end request")
		}
	})

	t.Run("executes the manifest command through cmd.exe", func(t *testing.T) {
		capture := newCodexSessionEndCapture(t)
		port, requests := capture.port, capture.requests
		command := strings.ReplaceAll(codexWindowsSessionEndCommand(t, root), "${PLUGIN_ROOT}", pluginRoot)
		for _, item := range codexWindowsEndEnv(t, port) {
			key, value, _ := strings.Cut(item, "=")
			t.Setenv(key, value)
		}
		stdout, stderr, code := runCodexWindowsManifestCommand(t, command, `{"session_id":"session id/with?characters","cwd":`+jsonQuote(t.TempDir())+`}`, port)
		if code != 0 || stdout != "" || stderr != "" {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want silent exit 0", code, stdout, stderr)
		}
		select {
		case got := <-requests:
			if got != "POST /runtime-sessions/end session id/with?characters" {
				t.Errorf("request = %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("manifest command did not post to the loopback server")
		}
	})

	for _, tc := range []struct {
		name  string
		input string
		port  *string
	}{
		{name: "empty input", input: ""},
		{name: "malformed input", input: "{"},
		{name: "missing session ID", input: `{}`},
		{name: "invalid nonnumeric port", input: `{"session_id":"id"}`, port: stringPointer("invalid")},
		{name: "invalid out of range port", input: `{"session_id":"id"}`, port: stringPointer("65536")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := newCodexSessionEndCapture(t)
			port := tc.port
			if port == nil {
				port = &capture.port
			}
			stdout, stderr, code := runCodexWindowsSessionEnd(t, adapterPath, tc.input, port)
			if code != 0 || stdout != "" || stderr != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want silent exit 0", code, stdout, stderr)
			}
			select {
			case got := <-capture.requests:
				t.Fatalf("unexpected request %q", got)
			default:
			}
		})
	}

	t.Run("fails open when the API is unreachable", func(t *testing.T) {
		closedListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve closed port: %v", err)
		}
		closedPort := strings.TrimPrefix(closedListener.Addr().String(), "127.0.0.1:")
		if err := closedListener.Close(); err != nil {
			t.Fatalf("close reserved port: %v", err)
		}
		stdout, stderr, code := runCodexWindowsSessionEnd(t, adapterPath, `{"session_id":"id"}`, &closedPort)
		if code != 0 || stdout != "" || stderr != "" {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want silent exit 0", code, stdout, stderr)
		}
	})
}

// The CLI markers bracket the original pipeline, not the child process lifetime.
// Use only .NET calls so tracing does not load PowerShell modules or read stdin.
func tracedSessionEndAdapter(t *testing.T, source []byte) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "plugin root with spaces", "scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := func(stage string) string {
		return "try { [IO.File]::AppendAllText(($PSScriptRoot + '\\session-end.trace'), " +
			"[DateTime]::UtcNow.ToString('o') + ' " + stage + "' + [Environment]::NewLine) } catch {}"
	}
	text := marker("entry") + "\n" + string(source)
	for _, point := range []struct{ anchor, before, after string }{
		{"$rawInput = [Console]::In.ReadToEnd()", "stdin-read", "stdin-consumed"},
		{"$rawInput | & engram hook codex-session-end *> $null", "cli-call", "cli-return"},
	} {
		if strings.Count(text, point.anchor) != 1 {
			t.Fatalf("SessionEnd trace anchor %q must occur exactly once", point.anchor)
		}
		text = strings.Replace(text, point.anchor, marker(point.before)+"\n"+point.anchor+"\n"+marker(point.after), 1)
	}
	path := filepath.Join(dir, "session-end.ps1")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A deadline can stop the script mid-write. Retain the valid prefix
		// after Fatal and never print arbitrary file contents.
		trace, err := os.ReadFile(filepath.Join(dir, "session-end.trace"))
		if err != nil {
			t.Log("SessionEnd trace unavailable (entry or write not observed)")
		}
		stages := []string{"entry", "stdin-read", "stdin-consumed", "cli-call", "cli-return"}
		seen := 0
		for line := range strings.Lines(string(trace)) {
			stamp, stage, _ := strings.Cut(strings.TrimSpace(line), " ")
			at, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil || seen >= len(stages) || stage != stages[seen] {
				t.Error("invalid or out-of-order SessionEnd trace")
				return
			}
			t.Logf("SessionEnd stage %s UTC: %s", stage, at.UTC().Format(time.RFC3339Nano))
			seen++
		}
		if !t.Failed() && seen != len(stages) {
			t.Errorf("incomplete SessionEnd trace: got %d stages, want %d", seen, len(stages))
		}
	})
	return path
}

func codexWindowsEndEnv(t *testing.T, port string) []string {
	t.Helper()
	binary := buildCodexFixtureCLI(t)
	root := t.TempDir()
	env := append([]string{}, os.Environ()...)
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "CURL_HOME", "CODEX_HOME", "ENGRAM_DATA_DIR", "TMPDIR", "TMP", "TEMP"} {
		env = append(env, key+"="+root)
	}
	return append(env, "PATH="+filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"), "ENGRAM_URL=", "ENGRAM_SOCKET=", "ENGRAM_PORT="+port)
}

func runCodexWindowsSessionEnd(t *testing.T, adapterPath, input string, port *string) (string, string, int) {
	t.Helper()
	var payload map[string]any
	if json.Unmarshal([]byte(input), &payload) == nil && payload != nil {
		payload["cwd"] = t.TempDir()
		data, _ := json.Marshal(payload)
		input = string(data)
	}
	return runCodexWindowsPowerShell(t, adapterPath, input, port, 3*time.Second)
}

func runCodexWindowsPowerShell(t *testing.T, adapterPath, input string, port *string, timeout time.Duration) (string, string, int) {
	t.Helper()
	preparedEnv := make([]string, 0, len(os.Environ())+1)
	for _, env := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(env), "ENGRAM_PORT=") {
			preparedEnv = append(preparedEnv, env)
		}
	}
	if port != nil {
		preparedEnv = append(preparedEnv, "ENGRAM_PORT="+*port)
		if strings.HasSuffix(adapterPath, "session-end.ps1") {
			preparedEnv = codexWindowsEndEnv(t, *port)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	run := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", adapterPath)
	run.Env = preparedEnv
	run.Stdin = strings.NewReader(input)
	var stdout, stderr strings.Builder
	run.Stdout = &stdout
	run.Stderr = &stderr
	t.Logf("PowerShell adapter invocation start UTC: %s", time.Now().UTC().Format(time.RFC3339Nano))
	started := time.Now()
	err := run.Run()
	if ctx.Err() != nil {
		t.Fatalf("run PowerShell adapter canceled: %v (elapsed: %s, process error: %v), stdout=%q stderr=%q", ctx.Err(), time.Since(started), err, stdout.String(), stderr.String())
	}
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		return stdout.String(), stderr.String(), exitErr.ExitCode()
	}
	t.Fatalf("run adapter: %v", err)
	return "", "", -1
}

func codexWindowsSessionEndCommand(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "plugin", "codex", "hooks", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks manifest: %v", err)
	}
	var manifest codexHooksManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse hooks manifest: %v", err)
	}
	for _, group := range manifest.Hooks["SessionEnd"] {
		for _, hook := range group.Hooks {
			if hook.Type == "command" && hook.CommandWindows != "" {
				return hook.CommandWindows
			}
		}
	}
	t.Fatal("SessionEnd hook does not declare commandWindows")
	return ""
}

func stringPointer(value string) *string {
	return &value
}
