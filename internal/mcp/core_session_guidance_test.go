package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/hostbind"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func callRegisteredSave(t *testing.T, tools map[string]bool, args map[string]any) (bool, string, *store.Store) {
	t.Helper()
	s, _, _ := hostBindingFixture(t)
	isError, text := callRegisteredSaveWithStore(t, s, tools, args)
	return isError, text, s
}

func coreSaveArguments() map[string]any {
	return map[string]any{
		"title": "Session recovery guidance", "content": "Verified behavior for session recovery.",
		"type": "bugfix", "project": "engram",
	}
}

func TestCoreSessionGuidanceForAmbiguousSessions(t *testing.T) {
	for _, selection := range []struct {
		name  string
		tools map[string]bool
	}{
		{"core profile", ResolveTools("core")},
		{"explicit core tools", map[string]bool{
			"mem_search": true, "mem_get_observation": true, "mem_timeline": true,
			"mem_context": true, "mem_save": true, "mem_update": true,
		}},
	} {
		t.Run(selection.name, func(t *testing.T) {
			isError, text, s := callRegisteredSave(t, selection.tools, coreSaveArguments())
			lower := strings.ToLower(text)
			if !isError || !strings.Contains(lower, "multiple active runtime sessions") ||
				!strings.Contains(lower, "save was refused") ||
				!strings.Contains(lower, "select or reopen the intended conversation") ||
				!strings.Contains(lower, "refresh its session binding") {
				t.Fatalf("unexpected core ambiguity response: error=%v matches=%v,%v,%v,%v %q", isError,
					strings.Contains(lower, "multiple active runtime sessions"), strings.Contains(lower, "save was refused"),
					strings.Contains(lower, "select or reopen the intended conversation"), strings.Contains(lower, "refresh its session binding"), text)
			}
			for _, forbidden := range []string{"session_id", "invent", "end other", "retry automatically", "manual-save"} {
				if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
					t.Errorf("core guidance contains forbidden instruction %q: %s", forbidden, text)
				}
			}
			if got := observationSessions(t, s, "engram"); len(got) != 0 {
				t.Fatalf("rejected save wrote observations for sessions %v", got)
			}
		})
	}
}

func TestCoreSessionGuidanceForStaleBinding(t *testing.T) {
	s, dataDir, _ := hostBindingFixture(t)
	if err := hostbind.Publish(dataDir, hostParentPID(), "uuid-missing"); err != nil {
		t.Fatal(err)
	}
	isError, text := callRegisteredSaveWithStore(t, s, ResolveTools("core"), coreSaveArguments())
	lower := strings.ToLower(text)
	if !isError || !strings.Contains(lower, "host session binding cannot resolve a live session") ||
		!strings.Contains(lower, "save was refused") || !strings.Contains(lower, "restart or reconnect the host") ||
		!strings.Contains(lower, "refresh its binding") {
		t.Fatalf("unexpected core stale-binding response: error=%v matches=%v,%v,%v,%v %q", isError,
			strings.Contains(lower, "host session binding cannot resolve a live session"), strings.Contains(lower, "save was refused"),
			strings.Contains(lower, "restart or reconnect the host"), strings.Contains(lower, "refresh its binding"), text)
	}
	for _, forbidden := range []string{"session_id", "invent", "end other", "retry automatically"} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
			t.Errorf("core guidance contains forbidden instruction %q: %s", forbidden, text)
		}
	}
	if got := observationSessions(t, s, "engram"); len(got) != 0 {
		t.Fatalf("rejected save wrote observations for sessions %v", got)
	}
}

func TestCoreSessionGuidanceKeepsValidAndExplicitSaves(t *testing.T) {
	t.Run("omitted ID uses verified host binding", func(t *testing.T) {
		s, dataDir, _ := hostBindingFixture(t)
		if err := hostbind.Publish(dataDir, hostParentPID(), "uuid-second"); err != nil {
			t.Fatal(err)
		}
		args := coreSaveArguments()
		isError, text := callRegisteredSaveWithStore(t, s, ResolveTools("core"), args)
		if isError || !strings.Contains(text, `"id"`) {
			t.Fatalf("verified omitted-ID save failed: %v %q", isError, text)
		}
		if got := observationSessions(t, s, "engram"); len(got) != 1 || got[0] != "uuid-second" {
			t.Fatalf("saved observation sessions = %v; want [uuid-second]", got)
		}
	})

	t.Run("explicit confirmed ID bypasses stale binding", func(t *testing.T) {
		s, dataDir, _ := hostBindingFixture(t)
		if err := hostbind.Publish(dataDir, hostParentPID(), "uuid-missing"); err != nil {
			t.Fatal(err)
		}
		args := coreSaveArguments()
		args["session_id"] = "uuid-first"
		isError, text := callRegisteredSaveWithStore(t, s, ResolveTools("core"), args)
		if isError || !strings.Contains(text, `"id"`) {
			t.Fatalf("explicit-ID save failed: %v %q", isError, text)
		}
		if got := observationSessions(t, s, "engram"); len(got) != 1 || got[0] != "uuid-first" {
			t.Fatalf("saved observation sessions = %v; want [uuid-first]", got)
		}
	})
}

func TestAgentSessionGuidancePreservesExistingMessages(t *testing.T) {
	_, text, _ := callRegisteredSave(t, ResolveTools("agent"), coreSaveArguments())
	want := "multiple active runtime sessions match the current project and directory; provide session_id, end other active matching sessions, or save independently with engram save."
	if !strings.Contains(text, want) {
		t.Fatalf("agent response changed: %q", text)
	}
}

func callRegisteredSaveWithStore(t *testing.T, s *store.Store, tools map[string]bool, args map[string]any) (bool, string) {
	t.Helper()
	srv := NewServerWithTools(s, tools)
	wire, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "mem_save", "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := json.Marshal(srv.HandleMessage(t.Context(), wire))
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			IsError bool                    `json:"isError"`
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &reply); err != nil || len(reply.Result.Content) == 0 {
		t.Fatalf("invalid tools/call response %s: %v", response, err)
	}
	return reply.Result.IsError, reply.Result.Content[0].Text
}
