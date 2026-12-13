package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/hostbind"
	"github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestCoreMCPStdioRestart(t *testing.T) {
	binary := os.Getenv("ENGRAM_TEST_STDIO_BINARY")
	if binary == "" {
		binary = buildCompatibilityBinary(t)
	}
	home := t.TempDir()
	workspace := filepath.Join(home, "proof-project")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "USERPROFILE=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "ENGRAM_DATA_DIR=" + filepath.Join(home, "data")}
	for _, key := range []string{"SystemRoot", "WINDIR", "TEMP", "TMP"} {
		if value, exists := os.LookupEnv(key); exists {
			env = append(env, key+"="+value)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	start := func() (*client.Client, func()) {
		t.Helper()
		var child *exec.Cmd
		started := time.Now()
		c, err := client.NewStdioMCPClientWithOptions(binary, env, []string{"mcp", "--tools=core"}, transport.WithCommandFunc(
			func(_ context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
				child = exec.CommandContext(ctx, command, args...)
				child.Dir, child.Env = workspace, env
				return child, nil
			}))
		if err != nil {
			t.Fatal(err)
		}
		closed := false
		closeClient := func() {
			if closed {
				return
			}
			closed = true
			if err := c.Close(); err != nil {
				t.Error(err)
			}
			if child.ProcessState == nil || !child.ProcessState.Exited() {
				t.Error("stdio child did not exit")
			}
		}
		t.Cleanup(closeClient)
		var init mcp.InitializeRequest
		init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		init.Params.ClientInfo = mcp.Implementation{Name: "engram-stdio-proof", Version: "1"}
		if _, err := c.Initialize(ctx, init); err != nil {
			t.Fatal(err)
		}
		tools, err := c.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range tools.Tools {
			got = append(got, tool.Name)
		}
		sort.Strings(got)
		want := []string{"mem_context", "mem_get_observation", "mem_save", "mem_search", "mem_timeline", "mem_update"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("tools=%v want=%v", got, want)
		}
		t.Logf("stdio child PID %d: initialize and discover six tools in %s", child.Process.Pid, time.Since(started))
		return c, closeClient
	}
	call := func(c *client.Client, name string, args map[string]any, wantError bool) string {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = name, args
		res, err := c.CallTool(ctx, req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError != wantError || len(res.Content) != 1 {
			t.Fatalf("%s: %+v", name, res)
		}
		text, ok := res.Content[0].(mcp.TextContent)
		if !ok {
			t.Fatalf("%s: response was not text: %+v", name, res)
		}
		return text.Text
	}
	require := func(output, part string) {
		t.Helper()
		if !strings.Contains(output, part) {
			t.Fatalf("expected %q in %s", part, output)
		}
	}
	first, stop := start()
	require(call(first, "mem_context", nil, false), "No previous session memories")
	const title = "uniquefixturememory2588"
	const original = "original full durable observation"
	var saved struct {
		ID      int    `json:"id"`
		Project string `json:"project"`
	}
	if err := json.Unmarshal([]byte(call(first, "mem_save", map[string]any{"title": title, "content": original}, false)), &saved); err != nil || saved.ID == 0 || saved.Project != "proof-project" {
		t.Fatalf("save response=%+v err=%v", saved, err)
	}
	stop()
	restart := time.Now()
	second, stopSecond := start()
	require(call(second, "mem_search", map[string]any{"query": title}, false), title)
	read := func() string { return call(second, "mem_get_observation", map[string]any{"id": saved.ID}, false) }
	require(read(), original)
	t.Logf("first full read after starting second client in %s", time.Since(restart))
	require(call(second, "mem_timeline", map[string]any{"observation_id": saved.ID}, false), title)
	require(call(second, "mem_context", nil, false), title)
	require(call(second, "mem_update", map[string]any{"id": saved.ID, "expected_project": "wrong-project", "content": "rejected change"}, true), "does not match")
	require(read(), original)
	call(second, "mem_update", map[string]any{"id": saved.ID, "expected_project": saved.Project, "content": "verified replacement"}, false)
	require(read(), "verified replacement")
	stopSecond()

	st, err := store.New(store.FallbackConfig(filepath.Join(home, "data")))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"active-first", "active-second"} {
		if err := st.StartSessionWithOwnershipMode(id, saved.Project, project.RuntimeWorktreeDirectory(workspace), store.SessionOwnershipProjectOwned); err != nil {
			if closeErr := st.Close(); closeErr != nil {
				t.Errorf("close test store: %v", closeErr)
			}
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	third, stopThird := start()
	require(call(third, "mem_save", map[string]any{"title": "must-not-save", "content": "ambiguous session"}, true), "multiple active runtime sessions")
	stopThird()
	if err := hostbind.Publish(filepath.Join(home, "data"), os.Getpid(), "active-first"); err != nil {
		t.Fatal(err)
	}
	st, err = store.New(store.FallbackConfig(filepath.Join(home, "data")))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EndSession("active-first", "ended fixture"); err != nil {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close test store: %v", closeErr)
		}
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	fourth, stopFourth := start()
	require(call(fourth, "mem_save", map[string]any{"title": "must-not-save", "content": "stale verified binding"}, true), "host session binding cannot resolve a live session")
	if result := call(fourth, "mem_search", map[string]any{"query": "must-not-save"}, false); strings.Contains(result, "must-not-save") && strings.Contains(result, `"title":`) {
		t.Fatalf("rejected save was persisted: %s", result)
	}
	stopFourth()
}
