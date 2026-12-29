package mcp

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	mcppkg "github.com/mark3labs/mcp-go/mcp"
)

func TestHandleTimelineProjectScopeOmitsMixedSessionContext(t *testing.T) {
	s, dataDir := newMCPTestStoreWithDataDir(t)
	const sessionID = "mcp-shared-timeline"
	if err := s.CreateSessionWithOwnershipMode(sessionID, "alpha", t.TempDir(), store.SessionOwnershipShared); err != nil {
		t.Fatal(err)
	}
	metadataDB, err := sql.Open("sqlite", filepath.Join(dataDir, "engram.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := metadataDB.Exec(`UPDATE sessions SET summary = ? WHERE id = ?`, "unique beta-only summary", sessionID); err != nil {
		_ = metadataDB.Close()
		t.Fatal(err)
	}
	if err := metadataDB.Close(); err != nil {
		t.Fatal(err)
	}
	add := func(project, title string) int64 {
		t.Helper()
		id, err := s.AddObservation(store.AddObservationParams{
			SessionID: sessionID, Project: project, Type: "manual", Title: title, Content: "synthetic timeline content",
		})
		if err != nil {
			t.Fatalf("add %s: %v", title, err)
		}
		return id
	}
	add("alpha", "alpha before")
	add("beta", "beta before")
	focus := add("alpha", "alpha focus")
	add("beta", "beta after")
	add("alpha", "alpha after")

	handler := handleTimeline(s, MCPConfig{})
	result, err := handler(context.Background(), mcppkg.CallToolRequest{
		Params: mcppkg.CallToolParams{Arguments: map[string]any{
			"observation_id": float64(focus),
			"project":        "alpha",
		}},
	})
	if err != nil || result.IsError {
		t.Fatalf("timeline: err=%v isError=%v text=%q", err, result != nil && result.IsError, callResultText(t, result))
	}
	text := callResultText(t, result)
	for _, leaked := range []string{"beta before", "beta after", "unique beta-only summary", "Session:", "Total observations in session:"} {
		if strings.Contains(text, leaked) {
			t.Errorf("project-scoped timeline leaked %q: %s", leaked, text)
		}
	}
	for _, expected := range []string{"alpha before", "alpha focus", "alpha after"} {
		if !strings.Contains(text, expected) {
			t.Errorf("project-scoped timeline missing %q: %s", expected, text)
		}
	}

}
