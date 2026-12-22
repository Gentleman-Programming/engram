package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	mcppkg "github.com/mark3labs/mcp-go/mcp"
)

func TestHandleSearchReportsRelevanceUnlessStrict(t *testing.T) {
	s := newMCPTestStore(t)
	seedMCPMatchModeFixture(t, s)
	h := handleSearch(s, MCPConfig{}, NewSessionActivity(10*time.Minute))
	const note = ", best full matches first, then by relevance (they may not contain every term; if they are off topic, try other keywords)"
	const anyNote = ", ordered by relevance (they may not contain every term; if they are off topic, try other keywords)"
	const none = `No memories found for: "auth compliance session"`

	for _, tc := range []struct {
		name  string
		args  map[string]any
		want  string // exact start of the result text
		count int
	}{
		{"omitted", map[string]any{}, "Found 3 memories" + note + ":\n\n", 3},
		{"omitted compact", map[string]any{"response_format": "compact"}, "Found 3 memories" + note + ".", 3},
		{"omitted with filter", map[string]any{"type": "bugfix"}, none, 0},
		{"omitted without searchable terms", map[string]any{"query": `""`}, `No memories found for: "\"\""`, 0},
		{"explicit any", map[string]any{"match_mode": "any"}, "Found 3 memories" + anyNote + ":\n\n", 3},
		{"explicit any compact", map[string]any{"match_mode": "any", "response_format": "compact"}, "Found 3 memories" + anyNote + ".", 3},
		{"explicit all without match", map[string]any{"match_mode": "all"}, none, 0},
		{"explicit all", map[string]any{"query": "auth session", "match_mode": "all"}, "Found 1 memories:\n\n", 1},
		{"explicit all compact", map[string]any{"query": "auth session", "match_mode": "all", "response_format": "compact"}, "Found 1 memories.", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": "auth compliance session", "project": "engram"}
			for k, v := range tc.args {
				args[k] = v
			}
			res, err := h(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}})
			if err != nil || res.IsError {
				t.Fatalf("handleSearch: %v %s", err, callResultText(t, res))
			}
			var body struct {
				Result  string           `json:"result"`
				Results []map[string]any `json:"results"`
			}
			if err := json.Unmarshal([]byte(callResultText(t, res)), &body); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(body.Result, tc.want) || len(body.Results) != tc.count {
				t.Fatalf("result = %q with %d results, want prefix %q with %d", body.Result, len(body.Results), tc.want, tc.count)
			}
		})
	}
}

func TestSearchToolAsksForDistinctiveKeywords(t *testing.T) {
	document, _ := readAgentContract(t)
	query := document["operations"].(map[string]any)["mem_search"].(map[string]any)["input_schema"].(map[string]any)["properties"].(map[string]any)["query"].(map[string]any)["description"]
	const want = "2-3 distinctive keywords, not a full sentence, in the language the memories are stored in. Translate the user's question into that language first if it differs."
	if query != want {
		t.Fatalf("mem_search query description = %q, want %q", query, want)
	}
}
