package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/daemon"
	projectpkg "github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/setup"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const (
	antigravityTestID    = "3f0b1c9e-5a44-4d1b-9a57-0c7f6f1f2a10"
	antigravityTestTools = "CRITICAL FIRST ACTION — Ensure the Engram MCP tools are available before responding: mem_save, mem_search, mem_context, mem_session_summary, mem_get_observation, mem_save_prompt, mem_update, mem_current_project, mem_judge. If Antigravity defers MCP tools, load/select them from the engram MCP server first."
)

type antigravityFixture struct {
	db       *store.Store
	requests func() []string
}

// newAntigravityFixture serves a real store as the managed local server.
func newAntigravityFixture(t *testing.T) antigravityFixture {
	t.Helper()
	data := t.TempDir()
	db, err := store.New(store.FallbackConfig(data))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	handler := server.New(db, 0).Handler()
	var mu sync.Mutex
	var paths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	useLegacyLocalHookEndpoint(t, ts.URL)
	t.Setenv("ENGRAM_DATA_DIR", data)
	t.Setenv("ENGRAM_PROFILE", "")
	return antigravityFixture{db: db, requests: func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}}
}

func antigravityWorkspace(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// antigravityPayload is agy's documented hook input; overrides replace fields,
// and nil omits one.
func antigravityPayload(t *testing.T, event, cwd string, overrides map[string]any) string {
	t.Helper()
	payload := map[string]any{
		"hookEventName": event, "cwd": cwd, "conversationId": antigravityTestID,
		"workspacePaths": []string{cwd}, "transcriptPath": filepath.Join(cwd, "transcript.jsonl"),
		"artifactDirectoryPath": filepath.Join(cwd, "artifacts"), "modelName": "gemini-3-pro",
	}
	if event == "PreInvocation" {
		payload["invocationNum"], payload["initialNumSteps"], payload["lastUserInput"] = 0, 1, "fix the login"
	}
	for key, value := range overrides {
		payload[key] = value
		if value == nil {
			delete(payload, key)
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// runAntigravityHook runs the public dispatch and enforces its exit contract.
func runAntigravityHook(t *testing.T, action, input string) string {
	t.Helper()
	oldStdin, oldExit := os.Stdin, exitFunc
	defer func() { os.Stdin, exitFunc = oldStdin, oldExit }()
	os.Stdin = claudeHookStdin(t, input, false)
	exitFunc = func(code int) { t.Errorf("%s exited %d, want 0", action, code) }
	stdout, stderr := captureOutput(t, func() { cmdHook([]string{action}) })
	if stderr != "" {
		t.Errorf("%s stderr = %q, want empty", action, stderr)
	}
	return stdout
}

// antigravityMessage requires the one shape agy accepts, without extra keys.
func antigravityMessage(t *testing.T, stdout string) string {
	t.Helper()
	var output struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(stdout), &output); err != nil || len(output.InjectSteps) != 1 {
		t.Fatalf("session-start output = %q (%v)", stdout, err)
	}
	exact, _ := json.Marshal(output)
	if stdout != string(exact) {
		t.Fatalf("session-start output = %q, want exactly %q", stdout, exact)
	}
	message := output.InjectSteps[0].SystemMessage.SystemMessage
	if len(message) > 9500 {
		t.Errorf("message has %d bytes, want at most 9500", len(message))
	}
	return message
}

func startAntigravity(t *testing.T, cwd string, overrides map[string]any) string {
	t.Helper()
	return antigravityMessage(t, runAntigravityHook(t, "antigravity-session-start", antigravityPayload(t, "SessionStart", cwd, overrides)))
}

func preInvokeAntigravity(t *testing.T, cwd string, overrides map[string]any) {
	t.Helper()
	if got := runAntigravityHook(t, "antigravity-pre-invocation", antigravityPayload(t, "PreInvocation", cwd, overrides)); got != "{}" {
		t.Errorf("pre-invocation output = %q, want {}", got)
	}
}

func assertAntigravitySession(t *testing.T, db *store.Store, id, project, directory string) {
	t.Helper()
	session, err := db.GetSession(id)
	if err != nil {
		t.Fatalf("session %s: %v", id, err)
	}
	if want := projectpkg.DirectoryIdentity(directory); session.Project != project || session.Directory != want {
		t.Errorf("session = %q in %q, want %q in %q", session.Project, session.Directory, project, want)
	}
}

func seedAntigravityMemories(t *testing.T, db *store.Store, project string, titles ...string) {
	t.Helper()
	if err := db.CreateSession("seed", project, ""); err != nil {
		t.Fatal(err)
	}
	for i, title := range titles {
		if _, err := db.AddObservation(store.AddObservationParams{SessionID: "seed", Type: "decision", Title: title, Content: fmt.Sprintf("content %d", i), Project: project, Scope: "project"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAntigravitySessionStartRegistersAndInjectsContext(t *testing.T) {
	f := newAntigravityFixture(t)
	cwd := antigravityWorkspace(t, "agy-project")
	seedAntigravityMemories(t, f.db, "agy-project", "Chose the retry policy")
	message := startAntigravity(t, cwd, nil)
	assertAntigravitySession(t, f.db, antigravityTestID, "agy-project", cwd)
	rest := message
	for _, part := range []string{antigravityTestTools, `"` + antigravityTestID + `"`, "mem_session_end", "Chose the retry policy", setup.MemoryProtocol()} {
		_, after, found := strings.Cut(rest, part)
		if !found {
			t.Fatalf("message lacks %q in order:\n%s", part, message)
		}
		rest = after
	}
	if rest != "" || strings.Contains(message, "PreToolUse") {
		t.Errorf("unexpected text in message:\n%s", message)
	}
}

func TestAntigravitySessionStartFitsLargeMemories(t *testing.T) {
	f := newAntigravityFixture(t)
	titles := make([]string, 60)
	for i := range titles {
		titles[i] = fmt.Sprintf("memory %02d %s", i, strings.Repeat("ñ", 200))
	}
	seedAntigravityMemories(t, f.db, "agy-project", titles...)
	message := startAntigravity(t, antigravityWorkspace(t, "agy-project"), nil)
	if len(message) < 9000 || !strings.Contains(message, "memory 59") {
		t.Errorf("memories did not fill the remaining %d bytes:\n%s", len(message), message)
	}
	if !strings.HasPrefix(message, antigravityTestTools) || !strings.Contains(message, antigravityTestID) || !strings.HasSuffix(message, setup.MemoryProtocol()) {
		t.Errorf("another part was cut:\n%s", message)
	}
}

func TestAntigravitySessionStartDirectory(t *testing.T) {
	t.Run("first workspace path", func(t *testing.T) {
		f := newAntigravityFixture(t)
		cwd := antigravityWorkspace(t, "agy-project")
		startAntigravity(t, cwd, map[string]any{"cwd": "", "workspacePaths": []string{cwd, t.TempDir()}})
		assertAntigravitySession(t, f.db, antigravityTestID, "agy-project", cwd)
	})
	t.Run("none", func(t *testing.T) {
		f := newAntigravityFixture(t)
		message := startAntigravity(t, "", map[string]any{"workspacePaths": []string{}})
		if want := antigravityTestTools + "\n\n" + setup.MemoryProtocol(); message != want {
			t.Errorf("message = %q, want %q", message, want)
		}
		if got := f.requests(); len(got) != 0 {
			t.Errorf("requests = %v, want none", got)
		}
	})
}

func TestAntigravitySessionStartWithoutServer(t *testing.T) {
	want := antigravityTestTools + "\n\n" + setup.MemoryProtocol()
	t.Run("cannot start", func(t *testing.T) {
		// The fixture's launch seam refuses to start a server.
		useLegacyLocalHookEndpoint(t, "http://127.0.0.1:"+strconv.Itoa(freeRunPort(t)))
		t.Setenv("ENGRAM_PROFILE", "")
		if got := startAntigravity(t, antigravityWorkspace(t, "agy-project"), nil); got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
	})
	t.Run("foreign instance", func(t *testing.T) {
		f := newAntigravityFixture(t)
		t.Setenv("ENGRAM_DATA_DIR", t.TempDir())
		cwd := antigravityWorkspace(t, "agy-project")
		if got := startAntigravity(t, cwd, nil); got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
		preInvokeAntigravity(t, cwd, nil)
		if got := f.requests(); !slices.Equal(got, []string{"/health", "/health"}) {
			t.Errorf("foreign listener received %v, want only /health", got)
		}
	})
}

func TestAntigravityPreInvocationNeverStartsServer(t *testing.T) {
	useLegacyLocalHookEndpoint(t, "http://127.0.0.1:"+strconv.Itoa(freeRunPort(t)))
	hookLocalServerLaunch = func(context.Context, string, string, []string) error {
		t.Error("pre-invocation launched a server")
		return errors.New("unexpected launch")
	}
	preInvokeAntigravity(t, antigravityWorkspace(t, "agy-project"), nil)
}

func TestAntigravityPreInvocationSavesPromptOncePerTurn(t *testing.T) {
	f := newAntigravityFixture(t)
	cwd := antigravityWorkspace(t, "agy-project")
	prompt := "fix the login <private>hunter2</private>"
	turn := func(want int) {
		t.Helper()
		for invocation := range 3 {
			preInvokeAntigravity(t, cwd, map[string]any{"invocationNum": invocation, "lastUserInput": prompt})
		}
		prompts, err := f.db.RecentPrompts("agy-project", 10)
		if err != nil || len(prompts) != want {
			t.Fatalf("prompts = %+v (%v), want %d", prompts, err, want)
		}
		for _, saved := range prompts {
			if saved.SessionID != antigravityTestID || !strings.Contains(saved.Content, "fix the login") || strings.Contains(saved.Content, "hunter2") {
				t.Errorf("saved prompt = %+v", saved)
			}
		}
	}
	turn(1)
	turn(2)
}

func TestAntigravityPreInvocationRegistersSession(t *testing.T) {
	f := newAntigravityFixture(t)
	cwd := antigravityWorkspace(t, "agy-project")
	// Protobuf JSON omits a zero invocationNum and an empty prompt.
	preInvokeAntigravity(t, cwd, map[string]any{"invocationNum": nil, "lastUserInput": nil})
	assertAntigravitySession(t, f.db, antigravityTestID, "agy-project", cwd)
	if prompts, err := f.db.RecentPrompts("agy-project", 10); err != nil || len(prompts) != 0 {
		t.Errorf("blank prompt saved: %+v (%v)", prompts, err)
	}

	preInvokeAntigravity(t, antigravityWorkspace(t, "other-project"), nil)
	session, err := f.db.GetSession(antigravityTestID)
	if err != nil || session.Project != "agy-project" {
		t.Errorf("project after cwd change = %+v (%v)", session, err)
	}
	if prompts, err := f.db.RecentPrompts("agy-project", 10); err != nil || len(prompts) != 1 {
		t.Errorf("prompt after cwd change = %+v (%v)", prompts, err)
	}
}

func TestAntigravityEndedSessionContinues(t *testing.T) {
	for _, action := range []string{"session-start", "pre-invocation"} {
		t.Run(action, func(t *testing.T) {
			f := newAntigravityFixture(t)
			cwd := antigravityWorkspace(t, "agy-project")
			if err := f.db.CreateSession(antigravityTestID, "agy-project", projectpkg.DirectoryIdentity(cwd)); err != nil {
				t.Fatal(err)
			}
			if err := f.db.EndSession(antigravityTestID, "finished"); err != nil {
				t.Fatal(err)
			}
			prefix := antigravityTestID + ":resume:"
			if action == "session-start" {
				if message := startAntigravity(t, cwd, nil); !strings.Contains(message, `"`+prefix) {
					t.Errorf("message lacks the continuation id:\n%s", message)
				}
				return
			}
			preInvokeAntigravity(t, cwd, nil)
			prompts, err := f.db.RecentPrompts("agy-project", 10)
			if err != nil || len(prompts) != 1 || !strings.HasPrefix(prompts[0].SessionID, prefix) {
				t.Errorf("prompts = %+v (%v), want one in the continuation", prompts, err)
			}
		})
	}
}

func TestAntigravitySubagent(t *testing.T) {
	f := newAntigravityFixture(t)
	cwd := antigravityWorkspace(t, "agy-project")
	subagent := map[string]any{"rootConversationId": "9d2c7f34-0000-4000-8000-000000000001"}
	preInvokeAntigravity(t, cwd, subagent)
	if message := startAntigravity(t, cwd, subagent); message != antigravityTestTools {
		t.Errorf("subagent message = %q, want only the tools message", message)
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("subagent requests = %v, want none", got)
	}
	startAntigravity(t, cwd, map[string]any{"rootConversationId": antigravityTestID})
	assertAntigravitySession(t, f.db, antigravityTestID, "agy-project", cwd)
}

func TestAntigravityUnusableInput(t *testing.T) {
	f := newAntigravityFixture(t)
	for _, input := range []string{"", "{", "null", "[]", "{}", `{"conversationId":7,"cwd":"/workspace"}`, `{"conversationId":"id","cwd":"/workspace","workspacePaths":"x"}`} {
		message := antigravityMessage(t, runAntigravityHook(t, "antigravity-session-start", input))
		if want := antigravityTestTools + "\n\n" + setup.MemoryProtocol(); message != want {
			t.Errorf("input %q message = %q, want %q", input, message, want)
		}
		if got := runAntigravityHook(t, "antigravity-pre-invocation", input); got != "{}" {
			t.Errorf("input %q pre-invocation = %q, want {}", input, got)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("requests = %v, want none", got)
	}
}

func TestAntigravitySessionStartProtocolModes(t *testing.T) {
	for _, tc := range []struct {
		name, profile, version, tools string
		protocol, sessionEnd          bool
	}{
		{"core", "core", "3.10.0", corePromptBootstrap, false, false},
		{"slim", "", "3.10.0", antigravityTestTools, false, true},
		{"slim on an unsupported build", "", "dev", antigravityTestTools, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAntigravityFixture(t)
			t.Setenv("ENGRAM_PROFILE", tc.profile)
			oldVersion := version
			version = tc.version
			t.Cleanup(func() { version = oldVersion })
			if tc.profile == "" {
				if err := setup.WriteProtocolMode(os.Getenv("ENGRAM_DATA_DIR"), "antigravity-cli", setup.ProtocolModeSlim); err != nil {
					t.Fatal(err)
				}
			}
			seedAntigravityMemories(t, f.db, "agy-project", "Chose the retry policy")
			message := startAntigravity(t, antigravityWorkspace(t, "agy-project"), nil)
			if !strings.HasPrefix(message, tc.tools+"\n\n") || !strings.Contains(message, antigravityTestID) || !strings.Contains(message, "Chose the retry policy") {
				t.Errorf("message lacks tools, id or memories:\n%s", message)
			}
			if got := strings.Contains(message, setup.MemoryProtocol()); got != tc.protocol {
				t.Errorf("protocol present = %v, want %v", got, tc.protocol)
			}
			if got := strings.Contains(strings.ReplaceAll(message, setup.MemoryProtocol(), ""), "mem_session_end"); got != tc.sessionEnd {
				t.Errorf("mem_session_end guidance = %v, want %v", got, tc.sessionEnd)
			}
		})
	}
}

// An explicit ENGRAM_URL is an external server: its owner vouches for it, and
// the project comes from the client's filesystem.
func TestAntigravityExternalServer(t *testing.T) {
	f := newAntigravityFixture(t)
	t.Setenv("ENGRAM_URL", "http://127.0.0.1:"+os.Getenv("ENGRAM_PORT"))
	cwd := antigravityWorkspace(t, "agy-project")
	preInvokeAntigravity(t, cwd, nil)
	assertAntigravitySession(t, f.db, antigravityTestID, "agy-project", cwd)
	if got, want := f.requests(), []string{"/sessions/" + antigravityTestID, "/sessions", "/prompts"}; !slices.Equal(got, want) {
		t.Errorf("requests = %v, want %v", got, want)
	}
}

func TestAntigravitySessionStartStartsServer(t *testing.T) {
	if testing.Short() {
		t.Skip("CLI subprocess integration test")
	}
	binary := buildCompatibilityBinary(t)
	root := t.TempDir()
	cwd := antigravityWorkspace(t, "agy-project")
	port := freeRunPort(t)
	dataDir := filepath.Join(root, "engram_data_dir")
	const token = "antigravity-hook-test"
	// The readiness variables make the server record its own pid and token.
	env := append(hookProjectFixtureEnvironment(t, root, ""), "ENGRAM_PORT="+strconv.Itoa(port),
		"ENGRAM_RUN_READY_FILE="+filepath.Join(root, "ready.json"), "ENGRAM_RUN_READY_TOKEN="+token)
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			record, err := daemon.ReadPidfile(daemon.PidfilePath(dataDir))
			if err != nil {
				continue
			}
			if record.Token != token || record.Port != port {
				t.Errorf("pid record %+v is not this test's server", record)
			} else if err := stopDaemonProcess(record.Pid); err != nil {
				t.Errorf("stop server: %v", err)
			}
			return
		}
		t.Error("the hook's server never recorded its pid")
	}
	t.Cleanup(stop)

	command := exec.Command(binary, "hook", "antigravity-session-start")
	command.Dir, command.Env = root, env
	command.Stdin = strings.NewReader(antigravityPayload(t, "SessionStart", cwd, nil))
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	// Run returns only when the pipes close, so a server holding them would hang it.
	start := time.Now()
	err := command.Run()
	if elapsed := time.Since(start); elapsed > 9*time.Second {
		t.Errorf("hook took %s", elapsed)
	}
	if err != nil || stderr.Len() != 0 {
		t.Fatalf("hook = %v, stderr = %q", err, stderr.String())
	}
	if message := antigravityMessage(t, stdout.String()); !strings.Contains(message, antigravityTestID) {
		t.Errorf("message lacks the session id:\n%s", message)
	}
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/sessions/%s", port, antigravityTestID))
	if err != nil {
		t.Fatalf("server is not alive after the hook: %v", err)
	}
	var session store.Session
	err = json.NewDecoder(response.Body).Decode(&session)
	_ = response.Body.Close()
	if err != nil || session.ID != antigravityTestID || session.Project != "agy-project" {
		t.Errorf("registered session = %+v (%v)", session, err)
	}
	stop()
}
