package mcp

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// newDetectedProjectServer serves an empty store from a new plain directory
// that Engram detects as "gs-work".
func newDetectedProjectServer(t *testing.T) (*store.Store, *mcpserver.MCPServer, string) {
	t.Helper()
	t.Setenv("ENGRAM_PROJECT", "")
	cwd := filepath.Join(t.TempDir(), "gs-work")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	s := newMCPTestStore(t)
	return s, NewServerWithConfig(s, MCPConfig{}, nil), cwd
}

func TestExplicitDetectedProjectReadsEmptyWithoutError(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"mem_context": {"project": "gs-work"},
		"mem_search":  {"project": "gs-work", "query": "mango"},
	} {
		t.Run(name, func(t *testing.T) {
			s, srv, _ := newDetectedProjectServer(t)
			before := mcpHomeSelectionState(t, s)
			failed, body := homeSelectionRPC(t, srv, name, args)
			if failed || body["project"] != "gs-work" || body["project_source"] != "explicit_override" {
				t.Fatalf("explicit detected project read: failed=%v body=%v", failed, body)
			}
			if text, _ := body["result"].(string); !strings.HasPrefix(text, "No ") {
				t.Fatalf("result = %q, want an empty result", text)
			}
			if after := mcpHomeSelectionState(t, s); !reflect.DeepEqual(before, after) {
				t.Fatalf("read changed stored state: before=%v after=%v", before, after)
			}
		})
	}
}

func TestExplicitDetectedProjectSavesFirstMemory(t *testing.T) {
	for _, kind := range []string{"plain", "git"} {
		t.Run(kind, func(t *testing.T) {
			_, srv, cwd := newDetectedProjectServer(t)
			if kind == "git" {
				initTestGitRepo(t, cwd)
			}
			failed, body := homeSelectionRPC(t, srv, "mem_save", map[string]any{"title": "word", "content": "mango", "project": "gs-work"})
			if failed || body["project"] != "gs-work" || body["project_source"] != "explicit_override" {
				t.Fatalf("explicit detected project save: failed=%v body=%v", failed, body)
			}
			failed, body = homeSelectionRPC(t, srv, "mem_search", map[string]any{"query": "mango", "project": "gs-work"})
			if text, _ := body["result"].(string); failed || !strings.HasPrefix(text, "Found 1 ") {
				t.Fatalf("saved memory not found: failed=%v body=%v", failed, body)
			}
		})
	}
}

func TestExplicitUnknownProjectStaysRejectedInNewDirectory(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"mem_context": {"project": "gs-wrok"},
		"mem_search":  {"project": "gs-wrok", "query": "mango"},
		"mem_save":    {"project": "gs-wrok", "title": "word", "content": "mango"},
	} {
		t.Run(name, func(t *testing.T) {
			s, srv, _ := newDetectedProjectServer(t)
			before := mcpHomeSelectionState(t, s)
			failed, body := homeSelectionRPC(t, srv, name, args)
			if !failed || body["error_code"] != "unknown_project" {
				t.Fatalf("typo accepted: failed=%v body=%v", failed, body)
			}
			if after := mcpHomeSelectionState(t, s); !reflect.DeepEqual(before, after) {
				t.Fatalf("rejected call changed stored state: before=%v after=%v", before, after)
			}
		})
	}
}

// Omitting project is refused in an untracked child of a HOME repository, so
// naming the repository Engram would otherwise detect must not bypass that.
func TestExplicitDetectedProjectKeepsHomeCaptureGuard(t *testing.T) {
	mcpHomeSelectionFixture(t)
	s := newMCPTestStore(t)
	before := mcpHomeSelectionState(t, s)
	failed, body := homeSelectionRPC(t, NewServerWithConfig(s, MCPConfig{}, nil), "mem_save", map[string]any{"title": "word", "content": "mango", "project": "home"})
	if !failed || body["error_code"] != "unknown_project" {
		t.Fatalf("HOME guard bypassed: failed=%v body=%v", failed, body)
	}
	if after := mcpHomeSelectionState(t, s); !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected save changed stored state: before=%v after=%v", before, after)
	}
}
