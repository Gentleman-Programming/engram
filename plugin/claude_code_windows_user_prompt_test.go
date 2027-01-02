package plugin_test

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestClaudeCodeWindowsPromptResolverRejectsMalformedCanonicalProject ensures
// invalid Go decision metadata cannot authorize PowerShell prompt persistence.
func TestClaudeCodeWindowsPromptResolverRejectsMalformedCanonicalProject(t *testing.T) {
	powershellPath := claudeCodePowerShell(t)
	adapterPath := filepath.Join(repoRoot(t), "plugin", "claude-code", "scripts", "user-prompt-submit.ps1")

	for _, test := range []struct {
		name       string
		status     int
		resolution string
	}{
		{name: "non-string project", status: http.StatusOK, resolution: `{"project":42,"project_source":"config"}`},
		{name: "malformed JSON", status: http.StatusOK, resolution: `not-json`},
		{name: "non-string project source", status: http.StatusOK, resolution: `{"project":"canonical-project","project_source":42}`},
		{name: "incorrectly cased project property", status: http.StatusOK, resolution: `{"Project":"canonical-project","project_source":"config"}`},
		{name: "incorrectly cased project source property", status: http.StatusOK, resolution: `{"project":"canonical-project","Project_Source":"config"}`},
		{name: "incorrectly cased project source value", status: http.StatusOK, resolution: `{"project":"canonical-project","project_source":"CONFIG"}`},
		{name: "blank project", status: http.StatusOK, resolution: `{"project":"","project_source":"config"}`},
		{name: "error hint", status: http.StatusOK, resolution: `{"project":"canonical-project","project_source":"config","error_hint":"choose a project"}`},
		{name: "ambiguous response", status: http.StatusOK, resolution: `{"project":"","project_source":"ambiguous","available_projects":["one","two"]}`},
		{name: "non-2xx response", status: http.StatusServiceUnavailable, resolution: `unavailable`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			resolutionRequests := 0
			promptWrites := 0
			requestedCWD := ""
			cwd := "C:/workspace/reserved &?#%+"
			port := claudeCodeWindowsPromptServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				switch r.URL.Path {
				case "/prompts/capture-decision":
					resolutionRequests++
					var request struct{ Cwd string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Errorf("decode decision: %v", err)
					}
					requestedCWD = request.Cwd
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(strings.Replace(test.resolution, "{", `{"decision":"capture",`, 1)))
				case "/prompts":
					promptWrites++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
					w.WriteHeader(http.StatusNotFound)
				}
			}))

			runClaudeCodeWindowsPromptHook(t, powershellPath, adapterPath, port, "resolver-malformed", cwd, "persist this prompt", true)

			mu.Lock()
			defer mu.Unlock()
			if resolutionRequests != 1 {
				t.Fatalf("canonical resolution requests = %d, want 1", resolutionRequests)
			}
			if requestedCWD != cwd {
				t.Fatalf("canonical request cwd = %q, want %q", requestedCWD, cwd)
			}
			if promptWrites != 0 {
				t.Fatalf("prompt writes = %d, want 0 for malformed canonical project", promptWrites)
			}
		})
	}
}

// TestClaudeCodeWindowsPromptResolverPersistsCanonicalProject verifies exactly
// one unchanged human prompt is persisted under the server's canonical project.
func TestClaudeCodeWindowsPromptResolverPersistsCanonicalProject(t *testing.T) {
	powershellPath := claudeCodePowerShell(t)
	adapterPath := filepath.Join(repoRoot(t), "plugin", "claude-code", "scripts", "user-prompt-submit.ps1")

	var mu sync.Mutex
	resolutionRequests := 0
	promptWrites := 0
	requestedCWD := ""
	cwd := "C:/workspace/reserved &?#%+"
	var promptPayload struct {
		SessionID string `json:"session_id"`
		Project   string `json:"project"`
		Content   string `json:"content"`
	}
	port := claudeCodeWindowsPromptServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/prompts/capture-decision":
			resolutionRequests++
			var request struct{ Cwd string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode decision: %v", err)
			}
			requestedCWD = request.Cwd
			_, _ = w.Write([]byte(`{"decision":"capture","project":"canonical-project","project_source":"config"}`))
		case "/prompts":
			promptWrites++
			if r.Method != http.MethodPost {
				t.Errorf("prompt method = %s, want POST", r.Method)
			}
			if err := json.NewDecoder(r.Body).Decode(&promptPayload); err != nil {
				t.Errorf("decode prompt payload: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	runClaudeCodeWindowsPromptHook(t, powershellPath, adapterPath, port, "canonical-persistence", cwd, "persist this prompt", true)

	mu.Lock()
	defer mu.Unlock()
	if resolutionRequests != 1 {
		t.Fatalf("canonical resolution requests = %d, want 1", resolutionRequests)
	}
	if requestedCWD != cwd {
		t.Fatalf("canonical request cwd = %q, want %q", requestedCWD, cwd)
	}
	if promptWrites != 1 {
		t.Fatalf("prompt writes = %d, want 1", promptWrites)
	}
	if promptPayload.SessionID != "canonical-persistence" || promptPayload.Project != "canonical-project" || promptPayload.Content != "persist this prompt" {
		t.Fatalf("prompt payload = %+v, want canonical project-bearing payload", promptPayload)
	}
}

func TestClaudeCodeWindowsPromptBootstrapOutput(t *testing.T) {
	powershellPath := claudeCodePowerShell(t)
	adapterPath := filepath.Join(repoRoot(t), "plugin", "claude-code", "scripts", "user-prompt-submit.ps1")
	port := claudeCodeWindowsPromptServer(t, http.NotFoundHandler())
	const sessionID = "windows-bootstrap-output"

	first := decodeHookPayload(t, runClaudeCodeWindowsPromptHook(t, powershellPath, adapterPath, port, sessionID, t.TempDir(), "first message", true))
	if got := first.HookSpecificOutput.HookEventName; got != "UserPromptSubmit" {
		t.Errorf("first message hookEventName = %q, want %q", got, "UserPromptSubmit")
	}
	assertToolSearchNames(t, selectNames(t, first.HookSpecificOutput.AdditionalContext))
	assertConditionalBootstrapGuidance(t, first.HookSpecificOutput.AdditionalContext)
	if first.SystemMessage != "" {
		t.Errorf("bootstrap emitted terminal-only systemMessage: %q", first.SystemMessage)
	}

	secondOutput := runClaudeCodeWindowsPromptHook(t, powershellPath, adapterPath, port, sessionID, t.TempDir(), "second message", false)
	if got := strings.TrimSpace(secondOutput); got != "{}" {
		t.Errorf("second message response = %q, want {}", got)
	}
	second := decodeHookPayload(t, secondOutput)
	if second.HookSpecificOutput.AdditionalContext != "" {
		t.Errorf("bootstrap fired twice for one session: %q", second.HookSpecificOutput.AdditionalContext)
	}
}

func TestClaudeCodeWindowsPromptServerOwnsListener(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	original := server.Listener
	// Cleanup runs in reverse order. Check the original socket after server.Close.
	t.Cleanup(func() {
		if err := original.Close(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("original listener close = %v, want net.ErrClosed", err)
		}
	})
	port := startClaudeCodeWindowsPromptServer(t, server)
	if want := "127.0.0.1:" + port; original.Addr().String() != want {
		t.Fatalf("original address = %s, hook would contact %s", original.Addr(), want)
	}
}

func TestClaudeCodeWindowsPromptPortRejectsUnsupportedAddresses(t *testing.T) {
	for _, addr := range []net.Addr{
		&net.TCPAddr{IP: net.IPv6loopback, Port: 1234},
		&net.TCPAddr{IP: net.IPv4zero, Port: 1234},
		&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234},
	} {
		if port, ok := claudeCodeWindowsPromptPort(addr); ok {
			t.Errorf("accepted %s %s as prompt port %q", addr.Network(), addr, port)
		}
	}
}

func claudeCodeWindowsPromptServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	return startClaudeCodeWindowsPromptServer(t, httptest.NewUnstartedServer(handler))
}

func startClaudeCodeWindowsPromptServer(t *testing.T, server *httptest.Server) string {
	t.Helper()
	server.Start()
	t.Cleanup(server.Close)
	port, ok := claudeCodeWindowsPromptPort(server.Listener.Addr())
	if !ok {
		t.Fatalf("prompt hook requires TCP on 127.0.0.1, got %v", server.Listener.Addr())
	}
	return port
}

func claudeCodeWindowsPromptPort(addr net.Addr) (string, bool) {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || !tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		return "", false
	}
	return strconv.Itoa(tcpAddr.Port), true
}

func runClaudeCodeWindowsPromptHook(t *testing.T, powershellPath, adapterPath, port, sessionID, cwd, prompt string, resetState bool) string {
	t.Helper()
	stateFile := filepath.Join(os.TempDir(), "engram-claude-"+sessionID+"-tools-loaded")
	if resetState {
		_ = os.Remove(stateFile)
		t.Cleanup(func() { _ = os.Remove(stateFile) })
	}

	run := exec.Command(powershellPath, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", adapterPath)
	run.Env = withoutEngramPort(os.Environ())
	run.Env = append(run.Env, "ENGRAM_PORT="+port)
	input, err := json.Marshal(map[string]string{
		"session_id": sessionID,
		"cwd":        cwd,
		"prompt":     prompt,
	})
	if err != nil {
		t.Fatalf("marshal prompt hook input: %v", err)
	}
	run.Stdin = strings.NewReader(string(input))
	output, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("run UserPromptSubmit adapter: %v: %s", err, output)
	}
	return string(output)
}

func claudeCodePowerShell(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{"pwsh", "powershell.exe"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	t.Skip("requires PowerShell")
	return ""
}

func withoutEngramPort(environment []string) []string {
	filtered := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if !strings.HasPrefix(strings.ToUpper(entry), "ENGRAM_PORT=") {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}
