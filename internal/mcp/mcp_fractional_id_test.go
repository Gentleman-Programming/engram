package mcp

import (
	"context"
	"testing"

	mcppkg "github.com/mark3labs/mcp-go/mcp"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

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
