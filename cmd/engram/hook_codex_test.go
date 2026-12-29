package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/mcp"
	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestCodexHookProcess(t *testing.T) {
	if os.Getenv("ENGRAM_TEST_HOOK_PROCESS") != "1" {
		return
	}
	cmdHook(os.Args[len(os.Args)-1:])
	os.Exit(0)
}

func codexTestHookBinary(t *testing.T, root string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "hook-bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	// These pre-existing shell lifecycle fixtures exercise legacy-local native
	// confirmation. The shell's explicit mock URL avoids its unrelated managed
	// server startup; its native test wrapper must not reinterpret that harness
	// URL as external-client inspection. Keep the actual endpoint via its port.
	port := os.Getenv("ENGRAM_PORT")
	if port == "" {
		t.Fatal("legacy native wrapper requires configured local port")
	}
	wrapper := "#!/bin/sh\nENGRAM_TEST_HOOK_PROCESS=1 ENGRAM_URL= ENGRAM_SOCKET= ENGRAM_PORT='" + port + "' exec '" + filepath.ToSlash(executable) + "' -test.run=^TestCodexHookProcess$ -- \"$2\"\n"
	if err := os.WriteFile(filepath.Join(bin, "engram"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCodexLifecycleJSONPreservesOpaqueIdentity(t *testing.T) {
	const id = "quote\"\\` <identity>\nnot an instruction\x00é\n"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/current":
			_, _ = io.WriteString(w, `{"project":"opaque-project","project_source":"config"}`)
		case "/sessions":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "status": "created"})
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer endpoint.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	useLegacyLocalHookEndpoint(t, endpoint.URL)
	cmd := exec.Command(executable, "-test.run=^TestCodexHookProcess$", "--", "codex-register")
	cmd.Env = append(os.Environ(), "ENGRAM_TEST_HOOK_PROCESS=1", "ENGRAM_HOOK_OUTPUT=json")
	payload, _ := json.Marshal(codexPromptInput{SessionID: id, CWD: t.TempDir()})
	cmd.Stdin = bytes.NewReader(payload)
	output, err := cmd.Output()
	var binding map[string]string
	if err != nil || json.Unmarshal(output, &binding) != nil || binding["session_id"] != id {
		t.Fatalf("opaque JSON identity did not round-trip: %q (%v)", output, err)
	}
}

func TestCodexResumeBindsEndedHostContinuation(t *testing.T) {
	root := t.TempDir()
	db, err := store.New(store.FallbackConfig(filepath.Join(root, "store")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateSession("ended-host", "resume-project", root); err != nil {
		t.Fatal(err)
	}
	production := server.New(db, 0).Handler()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/project/current" {
			_, _ = io.WriteString(w, `{"project":"resume-project","project_source":"config"}`)
			return
		}
		production.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	response, err := http.Post(endpoint.URL+"/sessions/ended-host/end", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("end status = %d", response.StatusCode)
	}
	useLegacyLocalHookEndpoint(t, endpoint.URL)
	startup, _ := json.Marshal(codexPromptInput{SessionID: "ended-host", CWD: root})
	if id := runCodexLifecycle("codex-register", startup, endpoint.URL, false).SessionID; id != "ended-host:resume:2" {
		t.Fatalf("startup = %q", id)
	}
	input := []byte(`{"session_id":"ended-host","cwd":` + strconv.Quote(root) + `,"tool_name":"mcp__engram__mem_save","tool_input":{"session_id":"model-forged","title":"resume","content":"resume"}}`)
	for i := 0; i < 2; i++ {
		output := guardCodexPreToolUse(input)
		var envelope struct {
			HookSpecificOutput struct {
				PermissionDecision string         `json:"permissionDecision"`
				UpdatedInput       map[string]any `json:"updatedInput"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(output, &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope.HookSpecificOutput.PermissionDecision != "allow" || envelope.HookSpecificOutput.UpdatedInput["session_id"] != "ended-host:resume:2" {
			t.Fatalf("resume binding = %s", output)
		}
		args := envelope.HookSpecificOutput.UpdatedInput
		args["project"] = "resume-project"
		call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": "tools/call", "params": map[string]any{"name": "mem_save", "arguments": args}})
		result := mcp.NewServerWithConfig(db, mcp.MCPConfig{DefaultProject: "resume-project"}, nil).HandleMessage(context.Background(), call)
		encoded, _ := json.Marshal(result)
		if strings.Contains(string(encoded), `"isError":true`) {
			t.Fatalf("persist resumed write: %s", encoded)
		}
	}
	observations, err := db.SessionObservations("ended-host:resume:2", 10)
	if err != nil || len(observations) == 0 {
		t.Fatalf("persisted resumed observations = %v, %v", observations, err)
	}
	endInput, _ := json.Marshal(map[string]any{"session_id": "ended-host", "cwd": root, "tool_name": "mcp__engram__mem_session_end", "tool_input": map[string]string{"id": "model-forged"}})
	var endHook struct {
		HookSpecificOutput struct {
			UpdatedInput map[string]any `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	_ = json.Unmarshal(guardCodexPreToolUse(endInput), &endHook)
	if endHook.HookSpecificOutput.UpdatedInput["id"] != "ended-host:resume:2" {
		t.Fatalf("end binding = %+v", endHook)
	}
	call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "mem_session_end", "arguments": endHook.HookSpecificOutput.UpdatedInput}})
	_ = mcp.NewServerWithConfig(db, mcp.MCPConfig{DefaultProject: "resume-project"}, nil).HandleMessage(context.Background(), call)
	ended, err := db.GetSession("ended-host:resume:2")
	if err != nil || ended.EndedAt == nil {
		t.Fatalf("MCP effective close = %+v, %v", ended, err)
	}
}

func TestCodexResumeLifecycleUsesConfirmedBinding(t *testing.T) {
	root := t.TempDir()
	db, err := store.New(store.FallbackConfig(filepath.Join(root, "store")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateSession("host", "resume-project", root); err != nil {
		t.Fatal(err)
	}
	production := server.New(db, 0).Handler()
	var registrations atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/project/current" {
			_, _ = io.WriteString(w, `{"project":"resume-project","project_source":"config"}`)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
			registrations.Add(1)
		}
		production.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	response, err := http.Post(endpoint.URL+"/sessions/host/end", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	input, _ := json.Marshal(codexPromptInput{CWD: root, SessionID: "host", Prompt: "resumed prompt"})
	for _, phase := range []string{"codex-register", "codex-resolve"} {
		if id := runCodexLifecycle(phase, input, endpoint.URL, false).SessionID; id != "host:resume:2" {
			t.Fatalf("%s effective id = %q", phase, id)
		}
	}
	_ = runCodexUserPromptSubmit(input, endpoint.URL, filepath.Join(root, "prompt-state"), time.Now)
	prompts, err := db.RecentPrompts("resume-project", 10)
	if err != nil || len(prompts) != 1 || prompts[0].SessionID != "host:resume:2" {
		t.Fatalf("continuation prompts = %v, err=%v", prompts, err)
	}
	before := registrations.Load()
	if before != 1 {
		t.Fatalf("resolution/prompt registered: %d registrations", before)
	}
	missing, _ := json.Marshal(codexPromptInput{CWD: root, SessionID: "missing"})
	runCodexLifecycle("codex-session-end", missing, endpoint.URL, false)
	runCodexLifecycle("codex-session-end", input, endpoint.URL, false)
	runCodexLifecycle("codex-session-end", input, endpoint.URL, false)
	if registrations.Load() != before {
		t.Fatal("close registered a session")
	}
	for _, id := range []string{"host", "host:resume:2"} {
		session, err := db.GetSession(id)
		if err != nil || session.EndedAt == nil {
			t.Fatalf("terminal session %s = %+v, %v", id, session, err)
		}
	}
}

func TestCodexGuardTimeoutDenial(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer endpoint.Close()
	t.Setenv("ENGRAM_URL", endpoint.URL)
	output := guardCodexPreToolUse([]byte(`{"session_id":"host","cwd":"/work","tool_name":"mcp__engram__mem_save","tool_input":{}}`))
	if !strings.Contains(string(output), "Codex host session confirmation timed out (server slow or unavailable)") || !strings.Contains(string(output), `"permissionDecision":"deny"`) {
		t.Fatalf("timeout denial = %s", output)
	}
}

func TestCodexResumeAcknowledgmentRejectsUnrelatedIdentity(t *testing.T) {
	for _, raw := range []string{
		`{"id":"other","status":"created","resumed_from":"host"}`,
		`{"id":"host:resume:x","status":"created","resumed_from":"host"}`,
		`{"id":"host:resume:2","status":"created"}`,
		`{"id":"host:resume:2","status":"created","resumed_from":"other"}`,
		`{"id":"host","status":"created","error":null}`,
	} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &fields); err != nil {
			t.Fatal(err)
		}
		if id := codexAcknowledgedID(fields, "host", true); id != "" {
			t.Fatalf("accepted %s as %q", raw, id)
		}
	}
}

func TestCodexAdapterPersistsWritesForDistinctSameWorktreeHosts(t *testing.T) {
	root := t.TempDir()
	db, err := store.New(store.FallbackConfig(filepath.Join(root, "store")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	const project = "same-worktree"
	hosts := []string{"codex-host-one", "codex-host-two"}
	for _, host := range hosts {
		if err := db.CreateSession(host, project, root); err != nil {
			t.Fatal(err)
		}
	}
	production := server.New(db, 0).Handler()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/project/current" {
			_, _ = io.WriteString(w, `{"project":"same-worktree","project_source":"config"}`)
			return
		}
		production.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	useLegacyLocalHookEndpoint(t, endpoint.URL)
	oldStdin, oldOutput := os.Stdin, claudeHookOutput
	t.Cleanup(func() { os.Stdin, claudeHookOutput = oldStdin, oldOutput })
	mcpServer := mcp.NewServerWithConfig(db, mcp.MCPConfig{DefaultProject: project}, nil)
	want := map[string][]string{
		hosts[0]: {"one first", "one second"},
		hosts[1]: {"two first", "two second"},
	}
	for _, step := range []struct{ host, title string }{
		{hosts[0], "one first"}, {hosts[1], "two first"},
		{hosts[0], "one second"}, {hosts[1], "two second"},
	} {
		request, _ := json.Marshal(map[string]any{
			"session_id": step.host, "cwd": root, "tool_name": "mcp__engram__mem_save",
			"tool_input": map[string]any{"title": step.title, "content": step.title, "project": project, "session_id": "foreign-model-session"},
		})
		os.Stdin = claudeHookStdin(t, string(request), false)
		var output []byte
		claudeHookOutput = func(data []byte) error { output = append([]byte(nil), data...); return nil }
		cmdHook([]string{"codex-pre-tool-use"})
		var hook struct {
			HookSpecificOutput struct {
				PermissionDecision string         `json:"permissionDecision"`
				UpdatedInput       map[string]any `json:"updatedInput"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(output, &hook); err != nil {
			t.Fatal(err)
		}
		bound := hook.HookSpecificOutput
		if bound.PermissionDecision != "allow" || bound.UpdatedInput["session_id"] != step.host || bound.UpdatedInput["project"] != project {
			t.Fatalf("host %s bound output = %s", step.host, output)
		}
		call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "mem_save", "arguments": bound.UpdatedInput}})
		result := mcpServer.HandleMessage(context.Background(), call)
		encoded, err := json.Marshal(result)
		if err != nil || strings.Contains(string(encoded), `"isError":true`) || !strings.Contains(string(encoded), step.title) {
			t.Fatalf("host %s MCP result = %s, err=%v", step.host, encoded, err)
		}
	}
	all, err := db.AllObservations(project, "", 100)
	if err != nil || len(all) != 4 {
		t.Fatalf("project observations = %d, err=%v", len(all), err)
	}
	for host, titles := range want {
		observations, err := db.SessionObservations(host, 100)
		if err != nil || len(observations) != len(titles) {
			t.Fatalf("host %s observations = %v, err=%v", host, observations, err)
		}
		remaining := make(map[string]bool, len(titles))
		for _, title := range titles {
			remaining[title] = true
		}
		for _, observation := range observations {
			if !remaining[observation.Title] {
				t.Fatalf("host %s has unexpected or duplicate observation %+v", host, observation)
			}
			delete(remaining, observation.Title)
		}
		if len(remaining) != 0 {
			t.Fatalf("host %s missing observations %v", host, remaining)
		}
	}
	if _, err := db.GetSession("foreign-model-session"); err == nil {
		t.Fatal("foreign model session was created")
	}
}

func TestCodexSessionStartInterleavedHostWritesAndUnconfirmedRegistration(t *testing.T) {
	if testing.Short() {
		t.Skip("invokes the Codex SessionStart bash hook")
	}
	for _, binary := range []string{"bash", "jq", "curl"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("requires %s: %v", binary, err)
		}
	}
	root := t.TempDir()
	db, err := store.New(store.FallbackConfig(filepath.Join(root, "store")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	const project = "codex-lifecycle"
	var reject atomic.Bool
	var rejected atomic.Int32
	production := server.New(db, 0).Handler()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/current":
			_, _ = io.WriteString(w, `{"project":"codex-lifecycle","project_source":"config"}`)
		case "/context":
			_, _ = io.WriteString(w, `{"context":""}`)
		case "/health":
			production.ServeHTTP(w, r)
		case "/sessions", "/runtime-sessions/resolve":
			if reject.Load() {
				rejected.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			production.ServeHTTP(w, r)
		default:
			t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer endpoint.Close()
	useLegacyLocalHookEndpoint(t, endpoint.URL)
	t.Setenv("HOME", root)
	t.Setenv("ENGRAM_DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	codexTestHookBinary(t, root)
	t.Setenv("ENGRAM_PROJECT", "")
	script, err := filepath.Abs(filepath.Join("..", "..", "plugin", "codex", "scripts", "session-start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	start := func(host string) string {
		t.Helper()
		input, _ := json.Marshal(map[string]string{"session_id": host, "cwd": root})
		cmd := exec.Command("bash", script)
		cmd.Dir = root // No manifest, import lock, or ambient repository state.
		cmd.Stdin = bytes.NewReader(input)
		cmd.Env = append(os.Environ(), "HOME="+root, "ENGRAM_DATA_DIR="+filepath.Join(root, "data"), "CODEX_HOME="+filepath.Join(root, "codex"), "ENGRAM_URL="+endpoint.URL, "ENGRAM_PROJECT=", "ENGRAM_SOCKET=")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("SessionStart %s: %v: %s", host, err, output)
		}
		return string(output)
	}
	hosts := []string{"codex-lifecycle-one", "codex-lifecycle-two"}
	for _, host := range hosts {
		if output := start(host); !strings.Contains(output, `"session_id":"`+host+`"`) || !strings.Contains(output, "Registered runtime session") {
			t.Fatalf("unconfirmed SessionStart for %s: %s", host, output)
		}
		if _, err := db.GetSession(host); err != nil {
			t.Fatalf("SessionStart did not persist host %s before PreToolUse: %v", host, err)
		}
	}
	oldStdin, oldOutput := os.Stdin, claudeHookOutput
	t.Cleanup(func() { os.Stdin, claudeHookOutput = oldStdin, oldOutput })
	mcpServer := mcp.NewServerWithConfig(db, mcp.MCPConfig{DefaultProject: project}, nil)
	preTool := func(host, title string) (string, map[string]any) {
		t.Helper()
		request, _ := json.Marshal(map[string]any{"session_id": host, "cwd": root, "tool_name": "mcp__engram__mem_save", "tool_input": map[string]any{"title": title, "content": title, "project": project, "session_id": "untrusted-model-id"}})
		os.Stdin = claudeHookStdin(t, string(request), false)
		var output []byte
		claudeHookOutput = func(data []byte) error { output = append([]byte(nil), data...); return nil }
		cmdHook([]string{"codex-pre-tool-use"})
		var hook struct {
			HookSpecificOutput struct {
				PermissionDecision string         `json:"permissionDecision"`
				UpdatedInput       map[string]any `json:"updatedInput"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(output, &hook); err != nil {
			t.Fatalf("PreToolUse: %v: %s", err, output)
		}
		return hook.HookSpecificOutput.PermissionDecision, hook.HookSpecificOutput.UpdatedInput
	}
	want := map[string][]string{hosts[0]: {"one first", "one second"}, hosts[1]: {"two first", "two second"}}
	for _, step := range []struct{ host, title string }{{hosts[0], "one first"}, {hosts[1], "two first"}, {hosts[0], "one second"}, {hosts[1], "two second"}} {
		decision, bound := preTool(step.host, step.title)
		if decision != "allow" || bound["session_id"] != step.host || bound["project"] != project {
			t.Fatalf("bound write %s: decision=%s input=%v", step.title, decision, bound)
		}
		call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "mem_save", "arguments": bound}})
		result := mcpServer.HandleMessage(context.Background(), call)
		encoded, err := json.Marshal(result)
		if err != nil || strings.Contains(string(encoded), `"isError":true`) || !strings.Contains(string(encoded), step.title) {
			t.Fatalf("MCP write %s: %s, err=%v", step.title, encoded, err)
		}
	}
	reject.Store(true) // Simulated HTTP 503, not a real ended-session 409.
	if output := start("codex-unconfirmed"); !strings.Contains(output, "No authoritative registered runtime identity") || strings.Contains(output, "Registered runtime session") {
		t.Fatalf("unconfirmed SessionStart output: %s", output)
	}
	decision, bound := preTool("codex-unconfirmed", "must not persist")
	if decision != "deny" || bound != nil || rejected.Load() != 2 {
		t.Fatalf("503 refusal: decision=%s input=%v registration attempts=%d", decision, bound, rejected.Load())
	}
	// A denied PreToolUse has no MCP dispatch.
	all, err := db.AllObservations(project, "", 100)
	if err != nil || len(all) != 4 {
		t.Fatalf("persisted observations=%d, err=%v", len(all), err)
	}
	for host, titles := range want {
		observations, err := db.SessionObservations(host, 100)
		if err != nil || len(observations) != len(titles) {
			t.Fatalf("host %s observations=%v, err=%v", host, observations, err)
		}
		counts := map[string]int{}
		for _, observation := range observations {
			counts[observation.Title]++
		}
		for _, title := range titles {
			if counts[title] != 1 {
				t.Fatalf("host %s title %q count=%d, want exactly one", host, title, counts[title])
			}
		}
	}
	for _, id := range []string{"untrusted-model-id", "codex-unconfirmed"} {
		if _, err := db.GetSession(id); err == nil {
			t.Fatalf("untrusted/unconfirmed session %s was created", id)
		}
	}
}

func codexMockHealth(w http.ResponseWriter) {
	_, _ = io.WriteString(w, `{"status":"ok","service":"engram","capabilities":{"runtime_session_resolution":true}}`)
}

func codexMockResolved(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	_ = json.NewEncoder(w).Encode(map[string]string{"id": request.ID, "status": "resolved"})
}

func TestCodexUserPromptFirstMessageIsNetworkIndependent(t *testing.T) {
	for _, tc := range []struct {
		name, authority string
		status          int
		wantPosts       int32
	}{
		{"valid", `{"project":"engram","project_source":"git_root"}`, http.StatusOK, 1},
		{"unavailable", ``, http.StatusServiceUnavailable, 0},
		{"invalid", `{"error_hint":"missing"}`, http.StatusOK, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/current":
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.authority)
				case "/health":
					codexMockHealth(w)
				case "/runtime-sessions/resolve":
					codexMockResolved(w, r)
				case "/prompts":
					posts.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			defer server.Close()
			output := runCodexUserPromptSubmit([]byte(`{"cwd":"C:/work","session_id":"first","prompt":"remember this"}`), server.URL, t.TempDir(), time.Now)
			if !strings.Contains(string(output), "CRITICAL FIRST ACTION") || !json.Valid(output) {
				t.Fatalf("first output = %q, want valid ToolSearch JSON", output)
			}
			if got := posts.Load(); got != tc.wantPosts {
				t.Fatalf("prompt posts = %d, want %d before ToolSearch returns", got, tc.wantPosts)
			}
		})
	}
}
func TestCodexUserPromptSubsequentMessageSharesDeadlineAndPersistsOnce(t *testing.T) {
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	var promptPosts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/current":
			_, _ = io.WriteString(w, `{"project":"engram","project_source":"git_root"}`)
		case "/health":
			codexMockHealth(w)
		case "/runtime-sessions/resolve":
			codexMockResolved(w, r)
		case "/prompts":
			promptPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/sessions/s-1":
			_, _ = io.WriteString(w, `{"started_at":"2026-02-20T11:40:00Z"}`)
		case "/observations":
			_, _ = io.WriteString(w, `[{"created_at":"2026-02-20T11:40:00Z"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	stateDir := t.TempDir()
	input := []byte(`{"cwd":"C:/work","session_id":"s-1","prompt":"persist once"}`)
	if got := string(runCodexUserPromptSubmit(input, server.URL, stateDir, func() time.Time { return now })); !strings.Contains(got, "CRITICAL FIRST ACTION") {
		t.Fatalf("first output = %q, want ToolSearch", got)
	}
	if got := string(runCodexUserPromptSubmit(input, server.URL, stateDir, func() time.Time { return now })); !strings.Contains(got, "MEMORY REMINDER") {
		t.Fatalf("subsequent output = %q, want reminder", got)
	}
	if got := promptPosts.Load(); got != 2 {
		t.Fatalf("prompt posts = %d, want one dispatch per call without retry", got)
	}
}

// A Codex UserPromptSubmit reply reaches the model only through
// hookSpecificOutput.additionalContext - the field the Claude Code plugin has
// used since #653. A top-level systemMessage renders to the terminal as a
// user-facing warning and is never delivered to the model (issue #2526).
func TestCodexUserPromptReminderUsesModelVisibleContext(t *testing.T) {
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/current":
			_, _ = io.WriteString(w, `{"project":"engram","project_source":"git_root"}`)
		case "/health":
			codexMockHealth(w)
		case "/runtime-sessions/resolve":
			codexMockResolved(w, r)
		case "/prompts":
			w.WriteHeader(http.StatusNoContent)
		case "/sessions/s":
			_, _ = io.WriteString(w, `{"started_at":"2026-02-20T11:40:00Z"}`)
		case "/observations":
			_, _ = io.WriteString(w, `[{"created_at":"2026-02-20T11:40:00Z"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stateDir := t.TempDir()
	input := []byte(`{"cwd":"C:/work","session_id":"s","prompt":"remind me"}`)
	_ = runCodexUserPromptSubmit(input, server.URL, stateDir, func() time.Time { return now })
	output := string(runCodexUserPromptSubmit(input, server.URL, stateDir, func() time.Time { return now }))

	var reply struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
		SystemMessage string `json:"systemMessage"`
	}
	if err := json.Unmarshal([]byte(output), &reply); err != nil {
		t.Fatalf("reminder output = %q, want valid JSON: %v", output, err)
	}
	if reply.SystemMessage != "" || strings.Contains(output, "systemMessage") {
		t.Errorf("reminder output = %q - systemMessage shows the user a warning and never reaches the model (issue #2526)", output)
	}
	if reply.HookSpecificOutput.HookEventName != "UserPromptSubmit" ||
		!strings.Contains(reply.HookSpecificOutput.AdditionalContext, "MEMORY REMINDER") {
		t.Errorf("reminder output = %q, want the reminder in hookSpecificOutput.additionalContext", output)
	}
}

func TestCodexUserPromptProjectAuthorityMatchesUnixJQ(t *testing.T) {
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name, authority string
		wantNudge       bool
	}{
		{"valid", `{"project":"engram","project_source":"git_root"}`, true},
		{"wrong-case-project", `{"Project":"engram","project_source":"git_root"}`, false},
		{"wrong-case-source", `{"project":"engram","Project_Source":"git_root"}`, false},
		{"weak-source", `{"project":"engram","project_source":"git_root "}`, false},
		{"empty-error-hint", `{"project":"engram","project_source":"git_root","error_hint":""}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/current":
					_, _ = io.WriteString(w, tc.authority)
				case "/health":
					codexMockHealth(w)
				case "/runtime-sessions/resolve":
					codexMockResolved(w, r)
				case "/sessions/s-1":
					_, _ = io.WriteString(w, `{"started_at":"2026-02-20T11:40:00Z"}`)
				case "/observations":
					_, _ = io.WriteString(w, `[{"created_at":"2026-02-20T11:40:00Z"}]`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			input, stateDir := []byte(`{"cwd":"C:/work","session_id":"s-1"}`), t.TempDir()
			runCodexUserPromptSubmit(input, server.URL, stateDir, func() time.Time { return now })
			got := string(runCodexUserPromptSubmit(input, server.URL, stateDir, func() time.Time { return now }))
			if tc.wantNudge && !strings.Contains(got, "MEMORY REMINDER") {
				t.Fatalf("output = %q, want reminder", got)
			}
			if !tc.wantNudge && got != "{}" {
				t.Fatalf("output = %q, want {}", got)
			}
		})
	}
}
func TestCodexUserPromptReminderBoundaries(t *testing.T) {
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, started, observations, cooldown string
		status                                int
		wantSecond, wantThird                 bool
	}{
		{"recent session", `2026-02-20T11:58:00Z`, `[{"created_at":"2026-02-20T11:40:00Z"}]`, "", 200, false, false},
		{"cooldown", `2026-02-20T11:40:00Z`, `[{"created_at":"2026-02-20T11:40:00Z"}]`, "", 200, true, false},
		{"zero cooldown", `2026-02-20T11:40:00Z`, `[{"created_at":"2026-02-20T11:40:00Z"}]`, "0", 200, true, true},
		{"empty observations", `2026-02-20T11:40:00Z`, `[]`, "", 200, true, false},
		{"alternate timestamps", `2026-02-20 11:40:00`, `[{"created_at":"2026-02-20 11:40:00"}]`, "", 200, true, false},
		{"non-2xx authority", `2026-02-20T11:40:00Z`, `[]`, "", 503, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENGRAM_NUDGE_COOLDOWN_SECS", tc.cooldown)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/current":
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"project":"engram","project_source":"git_root"}`)
				case "/health":
					codexMockHealth(w)
				case "/runtime-sessions/resolve":
					codexMockResolved(w, r)
				case "/sessions/s":
					_, _ = io.WriteString(w, `{"started_at":"`+tc.started+`"}`)
				case "/observations":
					_, _ = io.WriteString(w, tc.observations)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			state := t.TempDir()
			input := []byte(`{"cwd":"C:/work","session_id":"s"}`)
			for i, want := range []bool{false, tc.wantSecond, tc.wantThird} {
				got := string(runCodexUserPromptSubmit(input, server.URL, state, func() time.Time { return now }))
				if i == 0 {
					if !strings.Contains(got, "CRITICAL FIRST ACTION") {
						t.Fatalf("first output = %q", got)
					}
					continue
				}
				if strings.Contains(got, "MEMORY REMINDER") != want {
					t.Fatalf("call %d output = %q, want reminder %v", i+1, got, want)
				}
			}
		})
	}
}

func TestCodexUserPromptExactReminderCutoffs(t *testing.T) {
	now := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		started, saved time.Duration
		want           bool
	}{
		{"session before five minutes", 5*time.Minute - time.Second, 20 * time.Minute, false},
		{"session at five minutes", 5 * time.Minute, 20 * time.Minute, true},
		{"session after five minutes", 5*time.Minute + time.Second, 20 * time.Minute, true},
		{"save before fifteen minutes", 20 * time.Minute, 15*time.Minute - time.Second, false},
		{"save at fifteen minutes", 20 * time.Minute, 15 * time.Minute, true},
		{"save after fifteen minutes", 20 * time.Minute, 15*time.Minute + time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/project/current":
					_, _ = io.WriteString(w, `{"project":"engram","project_source":"git_root"}`)
				case "/health":
					codexMockHealth(w)
				case "/runtime-sessions/resolve":
					codexMockResolved(w, r)
				case "/sessions/s":
					_ = json.NewEncoder(w).Encode(map[string]string{"started_at": now.Add(-tc.started).Format(time.RFC3339)})
				case "/observations":
					_ = json.NewEncoder(w).Encode([]map[string]string{{"created_at": now.Add(-tc.saved).Format(time.RFC3339)}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			input := []byte(`{"cwd":"C:/work","session_id":"s"}`)
			state := t.TempDir()
			runCodexUserPromptSubmit(input, ts.URL, state, func() time.Time { return now })
			got := string(runCodexUserPromptSubmit(input, ts.URL, state, func() time.Time { return now }))
			if strings.Contains(got, "MEMORY REMINDER") != tc.want {
				t.Fatalf("output = %q, want reminder %v", got, tc.want)
			}
		})
	}
}

func TestCodexUserPromptFirstPromptPersistsThroughServer(t *testing.T) {
	cfg, err := store.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	db, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	t.Setenv("ENGRAM_PROJECT", "codex-hook-test")
	ts := httptest.NewServer(server.New(db, 0).Handler())
	defer ts.Close()
	worktree := t.TempDir()
	create := func(id, project string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"id": id, "project": project, "directory": worktree})
		resp, err := ts.Client().Post(ts.URL+"/sessions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create session %s: %d", id, resp.StatusCode)
		}
	}
	create("registered", "codex-hook-test")
	create("mismatched", "another-project")
	for _, tc := range []struct {
		id, prompt  string
		wantPersist bool
	}{
		{"registered", "first prompt survives", true},
		{"missing", "late session registers before persisting", true},
		{"mismatched", "wrong project must not persist", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			input, _ := json.Marshal(codexPromptInput{CWD: worktree, SessionID: tc.id, Prompt: tc.prompt})
			output := runCodexUserPromptSubmit(input, ts.URL, t.TempDir(), time.Now)
			if !json.Valid(output) || !strings.Contains(string(output), "CRITICAL FIRST ACTION") {
				t.Fatalf("first output: %s", output)
			}
			resp, err := ts.Client().Get(ts.URL + "/prompts/recent?project=" + url.QueryEscape("codex-hook-test"))
			if err != nil {
				t.Fatal(err)
			}
			var prompts []store.Prompt
			decodeErr := json.NewDecoder(resp.Body).Decode(&prompts)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || decodeErr != nil {
				t.Fatalf("recent: status %d error %v", resp.StatusCode, decodeErr)
			}
			found := false
			for _, p := range prompts {
				if p.Content == tc.prompt {
					found = true
					if p.SessionID != tc.id || p.Project != "codex-hook-test" {
						t.Fatalf("wrong attribution: %+v", p)
					}
				}
			}
			if found != tc.wantPersist {
				t.Fatalf("prompt %q persisted=%v, want %v; recent=%+v", tc.prompt, found, tc.wantPersist, prompts)
			}
		})
	}
}

func TestCodexUserPromptInvalidPort(t *testing.T) {
	for _, port := range []string{"invalid", "0", "65536"} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("ENGRAM_PORT", port)
			if got := codexHookURL(); got != "" {
				t.Fatalf("URL = %q, want empty", got)
			}
			output := runCodexUserPromptSubmit([]byte(`{"cwd":"C:/work","session_id":"s","prompt":"hello"}`), codexHookURL(), t.TempDir(), time.Now)
			if !strings.Contains(string(output), "CRITICAL FIRST ACTION") {
				t.Fatalf("first output = %q", output)
			}
		})
	}
}

func TestCodexUserPromptSessionMarkersAreIsolated(t *testing.T) {
	stateDir := t.TempDir()
	for _, sessionID := range []string{"one", "two"} {
		output := runCodexUserPromptSubmit([]byte(`{"session_id":"`+sessionID+`"}`), "", stateDir, time.Now)
		if !strings.Contains(string(output), "CRITICAL FIRST ACTION") {
			t.Fatalf("session %q did not receive its first-message ToolSearch: %q", sessionID, output)
		}
	}
}
func TestCodexUserPromptDeadlineHasHostSafetyMargin(t *testing.T) {
	if codexUserPromptDeadline <= 0 || codexUserPromptDeadline >= 2*time.Second {
		t.Fatalf("aggregate deadline = %s, want positive safety margin below host 2s", codexUserPromptDeadline)
	}
	if codexUserPromptDeadline > 1500*time.Millisecond {
		t.Fatalf("aggregate deadline = %s, want at least 500ms host safety margin", codexUserPromptDeadline)
	}
}
func TestCodexUserPromptTimeoutFailsOpenWithoutRetry(t *testing.T) {
	var posts atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/current":
			_, _ = io.WriteString(w, `{"project":"engram","project_source":"git_root"}`)
		case "/health":
			codexMockHealth(w)
		case "/runtime-sessions/resolve":
			_, _ = io.WriteString(w, `{"id":"timeout","status":"resolved"}`)
		case "/prompts":
			posts.Add(1)
			<-release
		}
	}))
	defer server.Close()
	stateDir := t.TempDir()
	input := []byte(`{"cwd":"C:/work","session_id":"timeout","prompt":"once"}`)
	if got := string(runCodexUserPromptSubmit(input, server.URL, stateDir, time.Now)); !strings.Contains(got, "CRITICAL FIRST ACTION") {
		t.Fatalf("timed-out first output = %q, want ToolSearch", got)
	}
	if got := string(runCodexUserPromptSubmit(input, server.URL, stateDir, time.Now)); got != "{}" {
		t.Fatalf("timeout output = %q, want {}", got)
	}
	close(release)
	if got := posts.Load(); got != 2 {
		t.Fatalf("timed-out prompt posts = %d, want one dispatch per call without retry", got)
	}
}
func TestCodexUserPromptMalformedInputFailsOpen(t *testing.T) {
	output := runCodexUserPromptSubmit([]byte(`{`), "http://127.0.0.1:1", t.TempDir(), time.Now)
	if !json.Valid(output) || !strings.Contains(string(output), "CRITICAL FIRST ACTION") {
		t.Fatalf("malformed output = %q, want valid first-message JSON", output)
	}
}

type codexWriterFunc func([]byte) (int, error)

func (f codexWriterFunc) Write(data []byte) (int, error) { return f(data) }

type codexRoundTripper func(*http.Request) (*http.Response, error)

func (f codexRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type codexCloseErrorBody struct {
	io.Reader
	closes *int
}

func (b *codexCloseErrorBody) Close() error {
	(*b.closes)++
	return errors.New("close failed")
}

func TestCodexUserPromptSubmitIOReadErrorHasNoSideEffects(t *testing.T) {
	stateDir, readErr := t.TempDir(), errors.New("read failed")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	var output strings.Builder
	if err := runCodexUserPromptSubmitIO(iotest.ErrReader(readErr), &output, server.URL, stateDir, time.Now); !errors.Is(err, readErr) {
		t.Fatalf("error = %v, want %v", err, readErr)
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("state directory entries = %v, error = %v; want empty", entries, err)
	}
	if output.Len() != 0 || requests.Load() != 0 {
		t.Fatalf("output=%q requests=%d, want no side effects", output.String(), requests.Load())
	}
}
func TestCodexUserPromptSubmitIOWriteFailuresReturnWithoutRetry(t *testing.T) {
	writeErr := errors.New("write failed")
	tests := []struct {
		name  string
		write func([]byte) (int, error)
		want  error
	}{
		{
			name:  "writer error",
			write: func([]byte) (int, error) { return 0, writeErr },
			want:  writeErr,
		},
		{
			name:  "short write",
			write: func(data []byte) (int, error) { return len(data) - 1, nil },
			want:  io.ErrShortWrite,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writes := 0
			writer := codexWriterFunc(func(data []byte) (int, error) {
				writes++
				return tt.write(data)
			})
			err := runCodexUserPromptSubmitIO(strings.NewReader(`{"session_id":"write-error"}`), writer, "", t.TempDir(), time.Now)
			if !errors.Is(err, tt.want) || writes != 1 {
				t.Fatalf("error=%v writes=%d, want %v once", err, writes, tt.want)
			}
		})
	}
}
func TestCodexJSONToleratesResponseCloseError(t *testing.T) {
	var requests, closes int
	client := &http.Client{Transport: codexRoundTripper(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Body: &codexCloseErrorBody{Reader: strings.NewReader(`{"project":"engram"}`), closes: &closes}}, nil
	})}
	var decoded map[string]string
	if !codexJSON(context.Background(), client, http.MethodGet, "http://example.test", nil, &decoded) {
		t.Fatal("codexJSON returned false")
	}
	if decoded["project"] != "engram" || requests != 1 || closes != 1 {
		t.Fatalf("decoded=%q requests=%d closes=%d, want one successful request and close", decoded["project"], requests, closes)
	}
}

func TestCoreHostPromptBootstrap(t *testing.T) {
	t.Setenv("ENGRAM_PROFILE", "core")
	codex := runCodexUserPromptSubmit([]byte(`{"session_id":"profile"}`), "", t.TempDir(), time.Now)
	if !json.Valid(codex) {
		t.Fatal("invalid Codex hook JSON")
	}
	for _, message := range []string{string(codex), claudeWindowsPromptBootstrap()} {
		if !strings.Contains(message, "mem_context") || strings.Contains(message, "ToolSearch") || strings.Contains(message, "mem_session_") {
			t.Fatal(message)
		}
	}
}
