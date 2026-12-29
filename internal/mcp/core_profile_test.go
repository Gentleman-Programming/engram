package mcp

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
)

func TestCoreProfileMatchesHTTP(t *testing.T) {
	contract, err := server.CoreRuntimeContractProjection()
	if err != nil {
		t.Fatal(err)
	}
	names := ResolveTools("core")
	if len(names) != 6 || len(contract.Operations) != len(names) {
		t.Fatalf("core inventory: %v", names)
	}
	srv := NewServerWithTools(newMCPTestStore(t), names)
	refs := regexp.MustCompile("mem_[a-z_]+")
	check := func(text string) {
		t.Helper()
		for _, ref := range refs.FindAllString(text, -1) {
			if !names[ref] {
				t.Errorf("unavailable tool %s in core instructions or schema", ref)
			}
		}
	}
	instructions := buildServerInstructions(names)
	check(instructions)
	if !strings.Contains(instructions, "If memory work fails or needs follow-up, still send the answer.") {
		t.Fatal("core instructions omit delivery fallback")
	}
	for name := range contract.Operations {
		tool := srv.GetTool(name)
		if !names[name] || tool == nil {
			t.Fatalf("missing %s", name)
		}
		data, err := json.Marshal(tool.Tool)
		if err != nil {
			t.Fatal(err)
		}
		check(string(data))
	}
	if srv.GetTool("mem_delete") != nil || srv.GetTool("mem_session_summary") != nil {
		t.Fatal("extra tools in core")
	}
}

func TestCoreKeepsPendingJudgmentsAndSummaries(t *testing.T) {
	for _, filter := range []string{"core", "core,mem_stats"} {
		t.Run(filter, func(t *testing.T) { checkPendingJudgmentsAndSummaries(t, filter) })
	}
}

func checkPendingJudgmentsAndSummaries(t *testing.T, filter string) {
	st := newMCPTestStore(t)
	if err := st.CreateSession("host", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	srv := NewServerWithTools(st, ResolveTools(filter))
	save := func(title, content, kind string) map[string]any {
		t.Helper()
		args := map[string]any{"title": title, "content": content, "type": kind, "project": "alpha", "session_id": "host"}
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "mem_save", "arguments": args}})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(srv.HandleMessage(t.Context(), wire))
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Result struct{ Content []struct{ Text string } }
		}
		if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Result.Content) == 0 {
			t.Fatalf("invalid response %s", raw)
		}
		text := reply.Result.Content[0].Text
		var result map[string]any
		if json.Unmarshal([]byte(text), &result) != nil || result["id"] == nil || strings.Contains(text, "mem_judge") {
			t.Fatal(text)
		}
		return result
	}
	save("We use sessions for auth middleware", "Session-based auth in the middleware layer keeps things simple", "architecture")
	result := save("Switched from sessions to JWT for auth", "Replacing session auth with JWT tokens improves scalability", "architecture")
	if result["judgment_required"] != true || result["judgment_status"] != "pending" || result["candidates"] == nil {
		t.Fatalf("missing candidates: %v", result)
	}
	summary := save("Session summary: alpha", "Confirmed handoff", "session_summary")
	obs, err := st.GetObservation(int64(summary["id"].(float64)))
	if err != nil || obs.SessionID != "host" || obs.Type != "session_summary" {
		t.Fatalf("summary: %+v %v", obs, err)
	}
}
