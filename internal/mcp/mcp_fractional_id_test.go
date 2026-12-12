package mcp

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"

	mcppkg "github.com/mark3labs/mcp-go/mcp"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// textOf extracts the text payload of a tool result for assertion.
func textOf(res *mcppkg.CallToolResult) string {
	text, ok := mcppkg.AsTextContent(res.Content[0])
	if !ok {
		return ""
	}
	return text.Text
}

// Mem tools that address an observation by numeric ID must reject fractional
// JSON numbers instead of silently truncating them (int(2.9) == 2), which
// would mutate or delete a different observation than the caller addressed.
func TestMemToolsRejectFractionalIDs(t *testing.T) {
	seed := func(t *testing.T, s *store.Store) int64 {
		t.Helper()
		if err := s.CreateSession("s-fractional", "engram", t.TempDir()); err != nil {
			t.Fatalf("create session: %v", err)
		}
		id, err := s.AddObservation(store.AddObservationParams{SessionID: "s-fractional", Type: "discovery", Title: "Before", Content: "intact", Project: "engram", Scope: "project"})
		if err != nil {
			t.Fatalf("seed observation: %v", err)
		}
		return id
	}

	t.Run("mem_update rejects fractional id", func(t *testing.T) {
		s := newMCPTestStore(t)
		id := seed(t, s)

		res, err := handleUpdate(s, MCPConfig{})(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: map[string]any{"id": float64(id) + 0.9, "expected_project": "engram", "title": "Hijacked"}}})
		if err != nil {
			t.Fatalf("mem_update: %v", err)
		}
		if res == nil || !res.IsError {
			t.Fatalf("mem_update with fractional id must be a tool error, got: %+v", res)
		}
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatalf("get observation after rejected update: %v", err)
		}
		if obs.Title != "Before" || obs.Content != "intact" {
			t.Fatalf("fractional id must not mutate observation #%d: title=%q content=%q", id, obs.Title, obs.Content)
		}
	})

	t.Run("mem_delete rejects fractional id", func(t *testing.T) {
		s := newMCPTestStore(t)
		id := seed(t, s)

		res, err := handleDelete(s)(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: map[string]any{"id": float64(id) + 0.5, "expected_project": "engram"}}})
		if err != nil {
			t.Fatalf("mem_delete: %v", err)
		}
		if res == nil || !res.IsError {
			t.Fatalf("mem_delete with fractional id must be a tool error, got: %+v", res)
		}
		if _, err := s.GetObservation(id); err != nil {
			t.Fatalf("fractional id must not delete observation #%d: %v", id, err)
		}
	})

	t.Run("mem_pin rejects fractional id", func(t *testing.T) {
		s := newMCPTestStore(t)
		id := seed(t, s)

		res, err := handlePin(s, true)(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: map[string]any{"id": float64(id) + 0.5}}})
		if err != nil {
			t.Fatalf("mem_pin: %v", err)
		}
		if res == nil || !res.IsError {
			t.Fatalf("mem_pin with fractional id must be a tool error, got: %+v", res)
		}
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatalf("get observation after rejected pin: %v", err)
		}
		if obs.Pinned {
			t.Fatalf("fractional id must not pin observation #%d", id)
		}
	})
}

func TestInt64ArgBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		present bool
		want    int64
		wantErr bool
	}{
		{name: "absent key returns default", present: false, want: 7},
		{name: "null value returns default", value: nil, present: true, want: 7},
		{name: "integer accepted", value: float64(42), present: true, want: 42},
		{name: "negative integer accepted", value: float64(-3), present: true, want: -3},
		{name: "min int64 accepted", value: -0x1p63, present: true, want: math.MinInt64},
		{name: "fractional rejected", value: 2.9, present: true, wantErr: true},
		{name: "negative fractional rejected", value: -0.5, present: true, wantErr: true},
		{name: "NaN rejected", value: math.NaN(), present: true, wantErr: true},
		{name: "+Inf rejected", value: math.Inf(1), present: true, wantErr: true},
		{name: "-Inf rejected", value: math.Inf(-1), present: true, wantErr: true},
		{name: "max boundary rejected", value: 0x1p63, present: true, wantErr: true},
		{name: "string rejected", value: "42", present: true, wantErr: true},
		{name: "bool rejected", value: true, present: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"other": "kept"}
			if tc.present {
				args["id"] = tc.value
			}
			req := mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}}
			got, err := int64Arg(req, "id", 7)
			if tc.wantErr {
				if err == nil || err.Error() != "id must be an integer" {
					t.Fatalf("int64Arg(%v) error = %v, want %q", tc.value, err, "id must be an integer")
				}
				return
			}
			if err != nil {
				t.Fatalf("int64Arg(%v): unexpected error: %v", tc.value, err)
			}
			if got != tc.want {
				t.Fatalf("int64Arg(%v) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
}

// handleCompare must keep requiring both relation ids: explicit JSON null
// historically answered "... is required (integer observation id)" (default
// 0 then rejected), and that contract is pinned here.
func TestHandleCompareIDValidation(t *testing.T) {
	seedObservation := func(t *testing.T, s *store.Store) int64 {
		t.Helper()
		if err := s.CreateSession("s-compare", "engram", t.TempDir()); err != nil {
			t.Fatalf("create session: %v", err)
		}
		id, err := s.AddObservation(store.AddObservationParams{SessionID: "s-compare", Type: "discovery", Title: "A", Content: "a", Project: "engram", Scope: "project"})
		if err != nil {
			t.Fatalf("seed observation: %v", err)
		}
		return id
	}
	runCompare := func(t *testing.T, s *store.Store, args map[string]any) *mcppkg.CallToolResult {
		t.Helper()
		res, err := handleCompare(s, nil)(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}})
		if err != nil {
			t.Fatalf("handleCompare: %v", err)
		}
		return res
	}

	t.Run("null memory_id_a answers is required", func(t *testing.T) {
		s := newMCPTestStore(t)
		id := seedObservation(t, s)
		res := runCompare(t, s, map[string]any{"memory_id_a": nil, "memory_id_b": float64(id), "relation": "related", "reasoning": "r", "confidence": 0.9})
		if res == nil || !res.IsError || !strings.Contains(textOf(res), "memory_id_a is required") {
			t.Fatalf("null memory_id_a must answer is required, got %+v", res)
		}
	})

	t.Run("fractional memory_id_b names the key", func(t *testing.T) {
		s := newMCPTestStore(t)
		id := seedObservation(t, s)
		res := runCompare(t, s, map[string]any{"memory_id_a": float64(id), "memory_id_b": 1.5, "relation": "related", "reasoning": "r", "confidence": 0.9})
		if res == nil || !res.IsError || !strings.Contains(textOf(res), "memory_id_b must be an integer") {
			t.Fatalf("fractional memory_id_b must name the key, got %+v", res)
		}
	})

	t.Run("string memory_id_a names the key", func(t *testing.T) {
		s := newMCPTestStore(t)
		id := seedObservation(t, s)
		res := runCompare(t, s, map[string]any{"memory_id_a": "not-a-number", "memory_id_b": float64(id), "relation": "related", "reasoning": "r", "confidence": 0.9})
		if res == nil || !res.IsError || !strings.Contains(textOf(res), "memory_id_a must be an integer") {
			t.Fatalf("string memory_id_a must name the key, got %+v", res)
		}
	})
}

// mem_review mark_reviewed with a fractional observation_id (id absent) must
// be rejected and leave the observation unchanged.
func TestHandleReviewMarkReviewedRejectsFractionalID(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("s-review", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddObservation(store.AddObservationParams{SessionID: "s-review", Type: "discovery", Title: "R", Content: "r", Project: "engram", Scope: "project"})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}
	before, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("get observation before: %v", err)
	}
	// This equality assumes GetObservation is a pure read: if it ever gains
	// read-time bookkeeping (last-seen updates, truncation), a failure here
	// would blame the fractional-id path for the getter's own side effects.
	// (Addressed review note R3-001.)

	args := map[string]any{"observation_id": float64(id) + 0.9, "action": "mark_reviewed"}
	res, err := handleReview(s, MCPConfig{})(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}})
	if err != nil {
		t.Fatalf("handleReview: %v", err)
	}
	if res == nil || !res.IsError || !strings.Contains(textOf(res), "observation_id must be an integer") {
		t.Fatalf("fractional observation_id must be a tool error naming the key, got %+v", res)
	}
	after, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("get observation after: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected review must not mutate observation #%d: before=%+v after=%+v", id, before, after)
	}
}
