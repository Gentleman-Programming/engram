package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// codexLateFixture runs the public hook command in a subprocess against the
// production HTTP handlers and a real project directory.
type codexLateFixture struct {
	t             *testing.T
	url, cwd      string
	down          atomic.Bool
	stallResolve  atomic.Bool
	lateStart     atomic.Bool
	registrations atomic.Int32
}

func newCodexLateFixture(t *testing.T) *codexLateFixture {
	t.Helper()
	root := t.TempDir()
	f := &codexLateFixture{t: t, cwd: filepath.Join(root, "work")}
	if err := os.MkdirAll(filepath.Join(f.cwd, ".engram"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.cwd, ".engram", "config.json"), []byte(`{"project_name":"late-project"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.New(store.FallbackConfig(filepath.Join(root, "store")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	production := server.New(db, 0).Handler()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			panic(http.ErrAbortHandler)
		}
		if f.stallResolve.Load() && r.URL.Path == "/runtime-sessions/resolve" {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
			f.registrations.Add(1)
		}
		production.ServeHTTP(w, r)
		// A SessionStart that lands right after the first "not registered" answer.
		if r.URL.Path == "/runtime-sessions/resolve" && f.lateStart.CompareAndSwap(true, false) {
			body, _ := json.Marshal(map[string]any{"id": "host", "project": "late-project", "directory": f.cwd, "resume": true})
			start := httptest.NewRequest(http.MethodPost, "/sessions", bytes.NewReader(body))
			start.Header.Set("Content-Type", "application/json")
			production.ServeHTTP(httptest.NewRecorder(), start)
		}
	}))
	t.Cleanup(endpoint.Close)
	f.url = endpoint.URL
	useLegacyLocalHookEndpoint(t, endpoint.URL)
	t.Setenv("ENGRAM_PROJECT", "")
	t.Setenv("GIT_CEILING_DIRECTORIES", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("TEMP", root)
	t.Setenv("TMP", root)
	return f
}

// hook returns stdout and requires the exit 0 and silent stderr hosts rely on.
func (f *codexLateFixture) hook(action string, extra map[string]any) string {
	f.t.Helper()
	payload := map[string]any{"session_id": "host", "cwd": f.cwd}
	for key, value := range extra {
		payload[key] = value
	}
	input, _ := json.Marshal(payload)
	command := exec.Command(os.Args[0], "-test.run=^TestCodexHookProcess$", "--", action)
	command.Env = append(os.Environ(), "ENGRAM_TEST_HOOK_PROCESS=1", "ENGRAM_HOOK_OUTPUT=json")
	command.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil || stderr.Len() != 0 {
		f.t.Fatalf("%s: exit=%v stdout=%q stderr=%q", action, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func (f *codexLateFixture) request(method, path, body string) (int, string) {
	f.t.Helper()
	request, err := http.NewRequest(method, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return response.StatusCode, string(data)
}

// codexLateRoutes are the hooks that follow a SessionStart the server missed.
var codexLateRoutes = []struct {
	name, action string
	extra        map[string]any
	bound        string // stdout once the host session is confirmed
	unbound      string // stdout while it is not
}{
	{"PreToolUse", "codex-pre-tool-use",
		map[string]any{"hook_event_name": "PreToolUse", "tool_name": "mcp__engram__mem_save", "tool_input": map[string]any{"title": "late", "content": "late", "session_id": "forged"}},
		`"permissionDecision":"allow","updatedInput":{"content":"late","session_id":"host","title":"late"}`, `"permissionDecision":"deny"`},
	{"native UserPromptSubmit", "codex-user-prompt-submit", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "late prompt"}, "", ""},
	{"shell UserPromptSubmit", "codex-resolve", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "late prompt"}, `{"session_id":"host"}`, ""},
}

func TestCodexLateRegistrationAfterMissedSessionStart(t *testing.T) {
	for _, route := range codexLateRoutes {
		t.Run(route.name, func(t *testing.T) {
			f := newCodexLateFixture(t)
			f.down.Store(true)
			if output := f.hook("codex-register", nil); output != "" {
				t.Fatalf("registration without a server printed %q", output)
			}
			f.down.Store(false)
			if status, body := f.request(http.MethodGet, "/sessions/host", ""); status != http.StatusNotFound {
				t.Fatalf("session before the later hook = %d %s", status, body)
			}
			for range 2 {
				if output := f.hook(route.action, route.extra); !strings.Contains(output, route.bound) {
					t.Fatalf("stdout = %q, want %q", output, route.bound)
				}
			}
			status, body := f.request(http.MethodGet, "/sessions/host", "")
			var session hookPersistedSession
			if err := json.Unmarshal([]byte(body), &session); status != http.StatusOK || err != nil {
				t.Fatalf("session after the later hook = %d %s", status, body)
			}
			if session.Project != "late-project" || session.OwnershipMode != "shared" || session.EndedAt != nil {
				t.Fatalf("registered session = %s", body)
			}
			if got := f.registrations.Load(); got != 1 {
				t.Fatalf("registrations = %d, want 1", got)
			}
			if route.action == "codex-user-prompt-submit" {
				if _, prompts := f.request(http.MethodGet, "/prompts/recent?project=late-project", ""); !strings.Contains(prompts, `"session_id":"host"`) {
					t.Fatalf("prompt was not captured: %s", prompts)
				}
			}
		})
	}
}

func TestCodexLateRegistrationAcceptsConcurrentSessionStart(t *testing.T) {
	for _, route := range codexLateRoutes {
		t.Run(route.name, func(t *testing.T) {
			f := newCodexLateFixture(t)
			f.lateStart.Store(true)
			if output := f.hook(route.action, route.extra); !strings.Contains(output, route.bound) {
				t.Fatalf("stdout = %q, want %q", output, route.bound)
			}
			if got := f.registrations.Load(); got != 0 {
				t.Fatalf("hook attempted %d registrations", got)
			}
			if route.action == "codex-user-prompt-submit" {
				if _, prompts := f.request(http.MethodGet, "/prompts/recent?project=late-project", ""); !strings.Contains(prompts, "late prompt") {
					t.Fatalf("prompt was not captured: %s", prompts)
				}
			}
		})
	}
}

func TestCodexLateRegistrationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*codexLateFixture)
	}{
		{"ended session", func(f *codexLateFixture) {
			f.hook("codex-register", nil)
			f.hook("codex-session-end", nil)
		}},
		{"foreign project owner", func(f *codexLateFixture) {
			owned, _ := json.Marshal(map[string]string{"id": "host", "project": "other-project", "directory": f.cwd, "ownership_mode": "project_owned"})
			if status, body := f.request(http.MethodPost, "/sessions", string(owned)); status != http.StatusCreated {
				f.t.Fatalf("owner registration = %d %s", status, body)
			}
		}},
		{"resolution timeout", func(f *codexLateFixture) {
			f.t.Setenv("ENGRAM_HOOK_SESSION_CONFIRMATION_TIMEOUT", "500ms")
			f.stallResolve.Store(true)
		}},
	} {
		for _, route := range codexLateRoutes {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				f := newCodexLateFixture(t)
				tc.setup(f)
				beforeStatus, before := f.request(http.MethodGet, "/sessions/host", "")
				registrations := f.registrations.Load()
				output := f.hook(route.action, route.extra)
				if !strings.Contains(output, route.unbound) || strings.Contains(output, `"session_id"`) {
					t.Fatalf("stdout = %q, want no binding", output)
				}
				if status, after := f.request(http.MethodGet, "/sessions/host", ""); status != beforeStatus || after != before {
					t.Fatalf("session changed: before=%d %s after=%d %s", beforeStatus, before, status, after)
				}
				if got := f.registrations.Load(); got != registrations {
					t.Fatalf("hook attempted %d registrations", got-registrations)
				}
				if status, body := f.request(http.MethodGet, "/sessions/host:resume:2", ""); status != http.StatusNotFound {
					t.Fatalf("a continuation was created: %d %s", status, body)
				}
			})
		}
	}
	for name, extra := range map[string]map[string]any{
		"SubagentStop":     {"hook_event_name": "SubagentStop", "prompt": "p", "tool_name": "t", "tool_input": map[string]any{}},
		"compaction":       {"hook_event_name": "SessionStart", "source": "compact", "prompt": "p"},
		"unnamed event":    {"prompt": "p", "tool_name": "t", "tool_input": map[string]any{}},
		"empty prompt":     {"hook_event_name": "UserPromptSubmit", "prompt": " "},
		"null arguments":   {"hook_event_name": "PreToolUse", "tool_name": "mcp__engram__mem_save", "tool_input": nil},
		"array arguments":  {"hook_event_name": "PreToolUse", "tool_name": "mcp__engram__mem_save", "tool_input": []string{"x"}},
		"scalar arguments": {"hook_event_name": "PreToolUse", "tool_name": "mcp__engram__mem_save", "tool_input": "x"},
		"no arguments":     {"hook_event_name": "PreToolUse", "tool_name": "mcp__engram__mem_save"},
	} {
		for _, action := range []string{"codex-resolve", "codex-user-prompt-submit", "codex-pre-tool-use"} {
			t.Run(name+"/"+action, func(t *testing.T) {
				f := newCodexLateFixture(t)
				if output := f.hook(action, extra); strings.Contains(output, `"session_id"`) {
					t.Fatalf("stdout = %q, want no binding", output)
				}
				if status, body := f.request(http.MethodGet, "/sessions/host", ""); status != http.StatusNotFound || f.registrations.Load() != 0 {
					t.Fatalf("registered: %d %s", status, body)
				}
			})
		}
	}
	t.Run("SessionEnd of an unregistered session", func(t *testing.T) {
		f := newCodexLateFixture(t)
		if output := f.hook("codex-session-end", nil); output != "" {
			t.Fatalf("stdout = %q", output)
		}
		if status, body := f.request(http.MethodGet, "/sessions/host", ""); status != http.StatusNotFound || f.registrations.Load() != 0 {
			t.Fatalf("SessionEnd registered: %d %s", status, body)
		}
	})
}
