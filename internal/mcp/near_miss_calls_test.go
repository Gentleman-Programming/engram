package mcp

// Issue #2524 — near-miss calls: Engram's own output spellings (candidates[],
// sync ids, observation_id, verdict, session-summary section keys, passive
// capture input) must be accepted by the published schemas and handlers, and
// conflicting spellings must error instead of guessing.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	mcppkg "github.com/mark3labs/mcp-go/mcp"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func nearMissSeed(t *testing.T, s *store.Store, title string) (int64, string) {
	t.Helper()
	if err := s.CreateSession("s-near-miss", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s-near-miss", Type: "discovery", Title: title,
		Content: "content of " + title, Project: "engram", Scope: "project",
	})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}
	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("reload seed: %v", err)
	}
	return id, obs.SyncID
}

func nearMissCall(t *testing.T, h func(context.Context, mcppkg.CallToolRequest) (*mcppkg.CallToolResult, error), args map[string]any) *mcppkg.CallToolResult {
	t.Helper()
	res, err := h(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}})
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if res == nil {
		t.Fatal("nil result")
	}
	return res
}

func TestNearMissGetObservationIDForms(t *testing.T) {
	s := newMCPTestStore(t)
	id, syncID := nearMissSeed(t, s, "Target")
	_, otherSyncID := nearMissSeed(t, s, "Other")
	otherID, err := s.GetObservationBySyncID(otherSyncID)
	if err != nil {
		t.Fatalf("load other: %v", err)
	}
	h := handleGetObservation(s, MCPConfig{})

	accepted := []struct {
		name string
		args map[string]any
	}{
		{"canonical numeric id", map[string]any{"id": float64(id)}},
		{"observation_id numeric", map[string]any{"observation_id": float64(id)}},
		{"id as numeric string", map[string]any{"id": fmt.Sprint(id)}},
		{"id as hash numeric string", map[string]any{"id": fmt.Sprintf("#%d", id)}},
		{"observation_id as numeric string", map[string]any{"observation_id": fmt.Sprint(id)}},
		{"id as sync id", map[string]any{"id": syncID}},
		{"observation_id as sync id", map[string]any{"observation_id": syncID}},
		{"both spellings same numeric value", map[string]any{"id": float64(id), "observation_id": fmt.Sprint(id)}},
		{"both spellings same observation via sync id", map[string]any{"id": syncID, "observation_id": float64(id)}},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			res := nearMissCall(t, h, tc.args)
			if res.IsError || !strings.Contains(textOf(res), "content of Target") {
				t.Fatalf("args %v must return Target, got error=%v text=%q", tc.args, res.IsError, textOf(res))
			}
		})
	}

	rejected := []struct {
		name string
		args map[string]any
	}{
		{"conflicting id and observation_id numbers", map[string]any{"id": float64(id), "observation_id": float64(otherID.ID)}},
		{"conflicting sync id and numeric id", map[string]any{"id": syncID, "observation_id": float64(otherID.ID)}},
		{"negative numeric string", map[string]any{"id": "-3"}},
		{"fractional numeric string", map[string]any{"id": "4.2"}},
		{"fractional number still rejected", map[string]any{"id": float64(id) + 0.5}},
		{"unknown sync id", map[string]any{"id": "obs-does-not-exist-0000"}},
		{"no id at all", map[string]any{}},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			res := nearMissCall(t, h, tc.args)
			if !res.IsError {
				t.Fatalf("args %v must be a tool error, got %q", tc.args, textOf(res))
			}
		})
	}
}

func TestNearMissUpdateDeletePinIDForms(t *testing.T) {
	t.Run("mem_update accepts observation_id sync id", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, syncID := nearMissSeed(t, s, "Before")
		res := nearMissCall(t, handleUpdate(s, MCPConfig{}), map[string]any{
			"observation_id": syncID, "expected_project": "engram", "title": "After",
		})
		if res.IsError {
			t.Fatalf("update via observation_id sync id must succeed: %s", textOf(res))
		}
		obs, _ := s.GetObservation(id)
		if obs.Title != "After" {
			t.Fatalf("title = %q, want After", obs.Title)
		}
	})

	t.Run("mem_update conflicting aliases leave observation unchanged", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, syncID := nearMissSeed(t, s, "Before")
		otherID, _ := nearMissSeed(t, s, "Other")
		res := nearMissCall(t, handleUpdate(s, MCPConfig{}), map[string]any{
			"id": float64(otherID), "observation_id": syncID, "expected_project": "engram", "title": "Hijacked",
		})
		if !res.IsError {
			t.Fatalf("conflicting aliases must error, got %q", textOf(res))
		}
		obs, _ := s.GetObservation(id)
		if obs.Title != "Before" {
			t.Fatalf("conflict must not mutate: title=%q", obs.Title)
		}
	})

	t.Run("mem_delete accepts observation_id string form", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, _ := nearMissSeed(t, s, "Doomed")
		res := nearMissCall(t, handleDelete(s), map[string]any{
			"observation_id": fmt.Sprintf("#%d", id), "expected_project": "engram",
		})
		if res.IsError {
			t.Fatalf("delete via observation_id must succeed: %s", textOf(res))
		}
		if _, err := s.GetObservation(id); err == nil {
			t.Fatal("observation must be deleted")
		}
	})

	t.Run("mem_delete conflicting aliases keep observation", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, syncID := nearMissSeed(t, s, "Keeper")
		otherID, _ := nearMissSeed(t, s, "Other")
		res := nearMissCall(t, handleDelete(s), map[string]any{
			"id": float64(otherID), "observation_id": syncID, "expected_project": "engram",
		})
		if !res.IsError {
			t.Fatalf("conflicting aliases must error, got %q", textOf(res))
		}
		if _, err := s.GetObservation(id); err != nil {
			t.Fatalf("conflict must not delete: %v", err)
		}
	})

	t.Run("mem_pin accepts observation_id numeric string", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, _ := nearMissSeed(t, s, "Pinnable")
		res := nearMissCall(t, handlePin(s, true), map[string]any{"observation_id": fmt.Sprint(id)})
		if res.IsError {
			t.Fatalf("pin via observation_id must succeed: %s", textOf(res))
		}
		obs, _ := s.GetObservation(id)
		if !obs.Pinned {
			t.Fatal("observation must be pinned")
		}
		res = nearMissCall(t, handlePin(s, false), map[string]any{"id": fmt.Sprintf("#%d", id)})
		if res.IsError {
			t.Fatalf("unpin via hash string id must succeed: %s", textOf(res))
		}
		obs, _ = s.GetObservation(id)
		if obs.Pinned {
			t.Fatal("observation must be unpinned")
		}
	})
}

func TestNearMissHardDeleteResolvesSoftDeletedSyncID(t *testing.T) {
	s := newMCPTestStore(t)
	id, syncID := nearMissSeed(t, s, "SoftDeleted")
	res := nearMissCall(t, handleDelete(s), map[string]any{
		"observation_id": syncID, "expected_project": "engram",
	})
	if res.IsError {
		t.Fatalf("soft delete via sync id must succeed: %s", textOf(res))
	}
	if _, err := s.GetObservation(id); err == nil {
		t.Fatal("observation must be soft-deleted")
	}

	res = nearMissCall(t, handleDelete(s), map[string]any{
		"observation_id": syncID, "expected_project": "engram", "hard_delete": true, "expected_id": float64(id),
	})
	if res.IsError {
		t.Fatalf("hard delete via sync id with matching expected_id of a soft-deleted observation must succeed: %s", textOf(res))
	}
	anyState, err := s.HasObservationBySyncIDAnyState(syncID)
	if err != nil {
		t.Fatalf("check observation any state: %v", err)
	}
	if anyState {
		t.Fatal("hard delete must remove the observation row")
	}
}

func TestNearMissHardDeleteRejectsAmbiguousSyncID(t *testing.T) {
	s := newMCPTestStore(t)
	liveID, syncID := nearMissSeed(t, s, "LiveRow")
	// Legacy duplicate: a newer soft-deleted row sharing the same sync ID.
	res, err := s.DB().Exec(`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES (?, 's-near-miss', 'discovery', 'SoftDuplicate', 'content of SoftDuplicate', 'engram', 'project', 'dup-soft-hash')`, syncID)
	if err != nil {
		t.Fatalf("insert duplicate sync row: %v", err)
	}
	dupID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("duplicate row id: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE observations SET deleted_at = datetime('now') WHERE id = ?`, dupID); err != nil {
		t.Fatalf("soft-delete duplicate row: %v", err)
	}

	read := nearMissCall(t, handleGetObservation(s, MCPConfig{}), map[string]any{"id": syncID})
	if read.IsError || !strings.Contains(textOf(read), "content of LiveRow") {
		t.Fatalf("sync read must return the live row, got error=%v text=%q", read.IsError, textOf(read))
	}

	del := nearMissCall(t, handleDelete(s), map[string]any{
		"observation_id": syncID, "expected_project": "engram", "hard_delete": true,
	})
	if !del.IsError || !strings.Contains(textOf(del), "ambiguous") {
		t.Fatalf("hard delete via ambiguous sync id must be rejected, got error=%v text=%q", del.IsError, textOf(del))
	}
	var count int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM observations WHERE sync_id = ?`, syncID).Scan(&count); err != nil {
		t.Fatalf("count sync rows: %v", err)
	}
	if count != 2 {
		t.Fatalf("rejected hard delete must not remove any row, got %d rows for sync id", count)
	}
	if _, err := s.GetObservation(liveID); err != nil {
		t.Fatalf("live row must remain after rejected hard delete: %v", err)
	}

	// The numeric ID still addresses the exact soft-deleted row.
	numeric := nearMissCall(t, handleDelete(s), map[string]any{
		"id": float64(dupID), "expected_project": "engram", "hard_delete": true,
	})
	if numeric.IsError {
		t.Fatalf("hard delete via numeric id must succeed: %s", textOf(numeric))
	}
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM observations WHERE sync_id = ?`, syncID).Scan(&count); err != nil {
		t.Fatalf("count sync rows after numeric delete: %v", err)
	}
	if count != 1 {
		t.Fatalf("numeric hard delete must remove only the named row, got %d rows", count)
	}
	if _, err := s.GetObservation(liveID); err != nil {
		t.Fatalf("live row must remain after numeric hard delete of duplicate: %v", err)
	}
}

func TestNearMissHardDeleteSyncIDRequiresInstancePrecondition(t *testing.T) {
	t.Run("sync hard delete without expected_id is rejected and row survives", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, syncID := nearMissSeed(t, s, "NeedsPrecondition")
		res := nearMissCall(t, handleDelete(s), map[string]any{
			"observation_id": syncID, "expected_project": "engram", "hard_delete": true,
		})
		if !res.IsError || !strings.Contains(textOf(res), "expected_id") {
			t.Fatalf("sync-addressed hard delete without expected_id must be rejected, got error=%v text=%q", res.IsError, textOf(res))
		}
		if _, err := s.GetObservation(id); err != nil {
			t.Fatalf("rejected hard delete must not remove the row: %v", err)
		}
	})

	t.Run("stale instance cannot hard delete a restored row under the same sync id", func(t *testing.T) {
		s := newMCPTestStore(t)
		originalID, syncID := nearMissSeed(t, s, "Original")
		res := nearMissCall(t, handleDelete(s), map[string]any{
			"id": float64(originalID), "expected_project": "engram", "hard_delete": true,
		})
		if res.IsError {
			t.Fatalf("numeric hard delete of original must succeed: %s", textOf(res))
		}
		// Operator restores the observation: same sync ID, fresh numeric ID.
		ins, err := s.DB().Exec(`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES (?, 's-near-miss', 'discovery', 'Restored', 'content of Restored', 'engram', 'project', 'restored-hash')`, syncID)
		if err != nil {
			t.Fatalf("restore row under same sync id: %v", err)
		}
		restoredID, err := ins.LastInsertId()
		if err != nil {
			t.Fatalf("restored row id: %v", err)
		}
		if restoredID == originalID {
			t.Fatal("restored row must carry a fresh numeric id")
		}
		// The pending request was issued against the original instance.
		res = nearMissCall(t, handleDelete(s), map[string]any{
			"observation_id": syncID, "expected_project": "engram", "hard_delete": true,
			"expected_id": float64(originalID),
		})
		if !res.IsError || !strings.Contains(textOf(res), "conflicting expected_id") {
			t.Fatalf("stale instance precondition must conflict, got error=%v text=%q", res.IsError, textOf(res))
		}
		obs, err := s.GetObservation(restoredID)
		if err != nil {
			t.Fatalf("restored row must survive stale hard delete: %v", err)
		}
		if obs.Title != "Restored" {
			t.Fatalf("restored row title = %q, want Restored", obs.Title)
		}
	})

	t.Run("sync hard delete with matching expected_id proceeds", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, syncID := nearMissSeed(t, s, "MatchingInstance")
		res := nearMissCall(t, handleDelete(s), map[string]any{
			"observation_id": syncID, "expected_project": "engram", "hard_delete": true,
			"expected_id": float64(id),
		})
		if res.IsError {
			t.Fatalf("sync hard delete with matching expected_id must succeed: %s", textOf(res))
		}
		if _, err := s.GetObservation(id); err == nil {
			t.Fatal("matching-instance hard delete must remove the row")
		}
	})

	t.Run("numeric hard delete without expected_id still works", func(t *testing.T) {
		s := newMCPTestStore(t)
		id, _ := nearMissSeed(t, s, "NumericOnly")
		res := nearMissCall(t, handleDelete(s), map[string]any{
			"id": float64(id), "expected_project": "engram", "hard_delete": true,
		})
		if res.IsError {
			t.Fatalf("numeric hard delete needs no precondition: %s", textOf(res))
		}
		if _, err := s.GetObservation(id); err == nil {
			t.Fatal("numeric hard delete must remove the row")
		}
	})
}

func TestNearMissLiveOnlySyncIDResolutionPreserved(t *testing.T) {
	s := newMCPTestStore(t)
	id, syncID := nearMissSeed(t, s, "LiveOnly")
	if err := s.DeleteObservation(id, false); err != nil {
		t.Fatalf("soft delete observation: %v", err)
	}
	cases := []struct {
		name string
		h    func(context.Context, mcppkg.CallToolRequest) (*mcppkg.CallToolResult, error)
		args map[string]any
	}{
		{"mem_get_observation", handleGetObservation(s, MCPConfig{}), map[string]any{"id": syncID}},
		{"mem_update", handleUpdate(s, MCPConfig{}), map[string]any{"observation_id": syncID, "expected_project": "engram", "title": "Changed"}},
		{"mem_delete soft", handleDelete(s), map[string]any{"observation_id": syncID, "expected_project": "engram"}},
		{"mem_pin", handlePin(s, true), map[string]any{"id": syncID}},
		{"mem_unpin", handlePin(s, false), map[string]any{"id": syncID}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := nearMissCall(t, tc.h, tc.args)
			if !res.IsError {
				t.Fatalf("soft-deleted sync id must stay unresolvable for %s, got %q", tc.name, textOf(res))
			}
		})
	}
	anyState, err := s.HasObservationBySyncIDAnyState(syncID)
	if err != nil {
		t.Fatalf("check observation any state: %v", err)
	}
	if !anyState {
		t.Fatal("rejected calls must not remove the soft-deleted row")
	}
}

func TestNearMissJudgeAliases(t *testing.T) {
	activity := NewSessionActivity(10 * time.Minute)

	t.Run("verdict and rationale spellings", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudge(s, activity), map[string]any{
			"judgment_id": judgmentID, "verdict": "related", "rationale": "same topic",
		})
		if res.IsError {
			t.Fatalf("verdict/rationale must be accepted: %s", textOf(res))
		}
		var envelope map[string]any
		if err := json.Unmarshal([]byte(textOf(res)), &envelope); err != nil {
			t.Fatalf("bad envelope: %v", err)
		}
		relation, _ := envelope["relation"].(map[string]any)
		if relation == nil || relation["relation"] != "related" {
			t.Fatalf("relation not applied: %v", envelope)
		}
	})

	t.Run("judgment reasoning and note spellings", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudge(s, activity), map[string]any{
			"judgment_id": judgmentID, "judgment": "compatible", "note": "aligned",
		})
		if res.IsError {
			t.Fatalf("judgment/note must be accepted: %s", textOf(res))
		}
		res = nearMissCall(t, handleJudge(s, activity), map[string]any{
			"judgment_id": judgmentID, "relation": "scoped", "reasoning": "overlapping area",
		})
		if res.IsError {
			t.Fatalf("reasoning must be accepted: %s", textOf(res))
		}
	})

	t.Run("conflicting verdict spellings error", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudge(s, activity), map[string]any{
			"judgment_id": judgmentID, "relation": "related", "verdict": "conflicts_with",
		})
		if !res.IsError {
			t.Fatalf("conflicting relation/verdict must error, got %q", textOf(res))
		}
	})

	t.Run("conflicting reason spellings error", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudge(s, activity), map[string]any{
			"judgment_id": judgmentID, "relation": "related", "reason": "one", "rationale": "two",
		})
		if !res.IsError {
			t.Fatalf("conflicting reason/rationale must error, got %q", textOf(res))
		}
	})

	t.Run("same value under two spellings accepted", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudge(s, activity), map[string]any{
			"judgment_id": judgmentID, "relation": "related", "verdict": "related",
		})
		if res.IsError {
			t.Fatalf("identical relation/verdict must be accepted: %s", textOf(res))
		}
	})
}

func TestNearMissJudgeManyAliases(t *testing.T) {
	activity := NewSessionActivity(10 * time.Minute)
	outcomesOf := func(t *testing.T, res *mcppkg.CallToolResult) []map[string]any {
		t.Helper()
		var envelope struct {
			Outcomes []map[string]any `json:"outcomes"`
		}
		if err := json.Unmarshal([]byte(textOf(res)), &envelope); err != nil {
			t.Fatalf("bad outcomes envelope %q: %v", textOf(res), err)
		}
		return envelope.Outcomes
	}

	t.Run("candidates list with item aliases", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"candidates": []any{map[string]any{"judgment_id": judgmentID, "verdict": "related", "rationale": "same"}},
		})
		if res.IsError {
			t.Fatalf("candidates batch must not be a tool error: %s", textOf(res))
		}
		outcomes := outcomesOf(t, res)
		if len(outcomes) != 1 || outcomes[0]["status"] != "success" {
			t.Fatalf("expected one success outcome, got %v", outcomes)
		}
	})

	t.Run("canonical judgments list still works", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"judgments": []any{map[string]any{"judgment_id": judgmentID, "relation": "related"}},
		})
		outcomes := outcomesOf(t, res)
		if len(outcomes) != 1 || outcomes[0]["status"] != "success" {
			t.Fatalf("expected one success outcome, got %v", outcomes)
		}
	})

	t.Run("one judgment at top level", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"judgment_id": judgmentID, "verdict": "related",
		})
		outcomes := outcomesOf(t, res)
		if len(outcomes) != 1 || outcomes[0]["status"] != "success" {
			t.Fatalf("expected one success outcome, got %v", outcomes)
		}
	})

	t.Run("conflicting judgments and candidates error", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"judgments":  []any{map[string]any{"judgment_id": judgmentID, "relation": "related"}},
			"candidates": []any{map[string]any{"judgment_id": judgmentID, "relation": "conflicts_with"}},
		})
		if !res.IsError {
			t.Fatalf("conflicting batch spellings must error, got %q", textOf(res))
		}
	})

	t.Run("candidates list plus competing top-level judgment errors before any write", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"candidates": []any{map[string]any{"judgment_id": judgmentID, "relation": "related"}},
			"relation":   "conflicts_with",
		})
		if !res.IsError || !strings.Contains(textOf(res), "conflicting") {
			t.Fatalf("list plus top-level judgment must error, got error=%v %q", res.IsError, textOf(res))
		}
		var relation, status string
		if err := s.DB().QueryRow(`SELECT relation, judgment_status FROM memory_relations WHERE sync_id = ?`, judgmentID).Scan(&relation, &status); err != nil {
			t.Fatalf("read relation after rejected batch: %v", err)
		}
		if relation != "pending" || status != "pending" {
			t.Fatalf("rejected batch must not write, got relation=%q status=%q", relation, status)
		}
	})

	t.Run("judgments list plus competing top-level judgment_id errors", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"judgments":    []any{map[string]any{"judgment_id": judgmentID, "relation": "related"}},
			"judgment_id":  judgmentID,
			"verdict":      "related",
		})
		if !res.IsError || !strings.Contains(textOf(res), "conflicting") {
			t.Fatalf("list plus top-level single judgment must error, got error=%v %q", res.IsError, textOf(res))
		}
	})

	t.Run("conflicting item aliases produce item error", func(t *testing.T) {
		s := newMCPTestStore(t)
		judgmentID, _, _ := seedJudgeFixture(t, s)
		res := nearMissCall(t, handleJudgeMany(s, activity), map[string]any{
			"candidates": []any{map[string]any{"judgment_id": judgmentID, "relation": "related", "verdict": "supersedes"}},
		})
		outcomes := outcomesOf(t, res)
		if len(outcomes) != 1 || outcomes[0]["status"] != "error" {
			t.Fatalf("expected one error outcome, got %v", outcomes)
		}
	})
}

func TestNearMissSessionSummarySections(t *testing.T) {
	activity := NewSessionActivity(10 * time.Minute)

	t.Run("six sections as keys", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), map[string]any{
			"project":        "engram",
			"Goal":           "ship the fix",
			"Instructions":   "none",
			"Discoveries":    "- tests exist",
			"Accomplished":   "- done",
			"Next Steps":     "- review",
			"Relevant Files": "- internal/mcp/mcp.go",
		})
		if res.IsError {
			t.Fatalf("section keys must be accepted: %s", textOf(res))
		}
		var envelope map[string]any
		if err := json.Unmarshal([]byte(textOf(res)), &envelope); err != nil {
			t.Fatalf("bad envelope: %v", err)
		}
		savedID, ok := envelope["id"].(float64)
		if !ok {
			t.Fatalf("envelope must carry saved id: %v", envelope)
		}
		obs, err := s.GetObservation(int64(savedID))
		if err != nil {
			t.Fatalf("load saved summary: %v", err)
		}
		for _, want := range []string{"## Goal", "ship the fix", "## Discoveries", "tests exist", "## Relevant Files"} {
			if !strings.Contains(obs.Content, want) {
				t.Fatalf("saved content missing %q:\n%s", want, obs.Content)
			}
		}
	})

	t.Run("content plus sections conflicts", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), map[string]any{
			"project": "engram", "content": "## Goal\nexplicit", "Goal": "different",
		})
		if !res.IsError {
			t.Fatalf("content+sections must error, got %q", textOf(res))
		}
	})

	for _, tc := range []struct {
		name    string
		args    map[string]any
	}{
		{"blank content plus populated section conflicts", map[string]any{"project": "engram", "content": "", "Goal": "ship the fix"}},
		{"whitespace content plus populated section conflicts", map[string]any{"project": "engram", "content": " \t ", "Discoveries": "- found"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMCPTestStore(t)
			res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), tc.args)
			if !res.IsError || !strings.Contains(textOf(res), "conflicting mem_session_summary arguments") {
				t.Fatalf("supplied blank content plus sections must conflict, got error=%v %q", res.IsError, textOf(res))
			}
			var saved int
			if err := s.DB().QueryRow(`SELECT COUNT(*) FROM observations WHERE type = 'session_summary'`).Scan(&saved); err != nil {
				t.Fatalf("count session summaries: %v", err)
			}
			if saved != 0 {
				t.Fatalf("conflicting summary must not persist, got %d session_summary rows", saved)
			}
		})
	}

	t.Run("neither content nor sections still errors", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), map[string]any{
			"project": "engram",
		})
		if !res.IsError || !strings.Contains(textOf(res), "content is required") {
			t.Fatalf("empty summary must keep the content-required error, got %q", textOf(res))
		}
	})

	for _, tc := range []struct {
		name   string
		args   map[string]any
	}{
		{"empty-string section is rejected", map[string]any{"project": "engram", "Goal": ""}},
		{"whitespace-only section is rejected", map[string]any{"project": "engram", "Goal": " \t "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMCPTestStore(t)
			res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), tc.args)
			if !res.IsError || !strings.Contains(textOf(res), "content is required") {
				t.Fatalf("blank-only sections must keep the content-required error, got error=%v %q", res.IsError, textOf(res))
			}
		})
	}

	t.Run("blank sections are skipped while populated sections stay", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), map[string]any{
			"project": "engram", "Goal": " \t ", "Discoveries": "- found",
		})
		if res.IsError {
			t.Fatalf("populated section with a blank section must save: %s", textOf(res))
		}
		var envelope map[string]any
		if err := json.Unmarshal([]byte(textOf(res)), &envelope); err != nil {
			t.Fatalf("bad envelope: %v", err)
		}
		savedID, ok := envelope["id"].(float64)
		if !ok {
			t.Fatalf("envelope must carry saved id: %v", envelope)
		}
		obs, err := s.GetObservation(int64(savedID))
		if err != nil {
			t.Fatalf("load saved summary: %v", err)
		}
		if !strings.Contains(obs.Content, "## Discoveries\n- found") {
			t.Fatalf("saved content missing populated section:\n%s", obs.Content)
		}
		if strings.Contains(obs.Content, "## Goal") {
			t.Fatalf("blank section must not generate a heading:\n%s", obs.Content)
		}
	})

	t.Run("canonical content still saves unchanged", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleSessionSummary(s, MCPConfig{}, activity), map[string]any{
			"project": "engram", "content": "## Goal\nexplicit",
		})
		if res.IsError {
			t.Fatalf("canonical content must save: %s", textOf(res))
		}
		var envelope map[string]any
		if err := json.Unmarshal([]byte(textOf(res)), &envelope); err != nil {
			t.Fatalf("bad envelope: %v", err)
		}
		savedID, ok := envelope["id"].(float64)
		if !ok {
			t.Fatalf("envelope must carry saved id: %v", envelope)
		}
		obs, err := s.GetObservation(int64(savedID))
		if err != nil {
			t.Fatalf("load saved summary: %v", err)
		}
		if obs.Content != "## Goal\nexplicit" {
			t.Fatalf("canonical content changed: %q", obs.Content)
		}
	})
}

func TestNearMissCapturePassiveInput(t *testing.T) {
	activity := NewSessionActivity(10 * time.Minute)
	learnings := "## Key Learnings:\n\n1. near miss input alias works\n"

	t.Run("input alias accepted", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleCapturePassive(s, MCPConfig{}, activity), map[string]any{
			"project": "engram", "input": learnings,
		})
		if res.IsError || !strings.Contains(textOf(res), "saved=1") {
			t.Fatalf("input alias must capture, got error=%v %q", res.IsError, textOf(res))
		}
	})

	t.Run("conflicting content and input error", func(t *testing.T) {
		s := newMCPTestStore(t)
		res := nearMissCall(t, handleCapturePassive(s, MCPConfig{}, activity), map[string]any{
			"project": "engram", "content": learnings, "input": "## Key Learnings:\n\n1. other text\n",
		})
		if !res.IsError {
			t.Fatalf("conflicting content/input must error, got %q", textOf(res))
		}
	})

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"blank content plus populated input conflicts", map[string]any{"project": "engram", "content": "", "input": learnings}},
		{"whitespace content plus populated input conflicts", map[string]any{"project": "engram", "content": " \t ", "input": learnings}},
		{"identical populated content and input conflicts", map[string]any{"project": "engram", "content": learnings, "input": learnings}},
		{"non-string content plus populated input conflicts", map[string]any{"project": "engram", "content": 7, "input": learnings}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMCPTestStore(t)
			res := nearMissCall(t, handleCapturePassive(s, MCPConfig{}, activity), tc.args)
			if !res.IsError || !strings.Contains(textOf(res), "conflicting content and input") {
				t.Fatalf("supplied content plus populated input must conflict, got error=%v %q", res.IsError, textOf(res))
			}
			var saved int
			if err := s.DB().QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&saved); err != nil {
				t.Fatalf("count observations: %v", err)
			}
			if saved != 0 {
				t.Fatalf("conflicting capture must not persist, got %d observation rows", saved)
			}
		})
	}
}

func TestNearMissPublishedSchemasAcceptAliases(t *testing.T) {
	tools := NewServer(newMCPTestStore(t)).ListTools()
	get := func(name string) *mcppkg.Tool {
		t.Helper()
		tool, ok := tools[name]
		if !ok {
			t.Fatalf("tool %s not registered", name)
		}
		return &tool.Tool
	}
	notRequired := func(name, prop string) {
		t.Helper()
		tool := get(name)
		for _, r := range tool.InputSchema.Required {
			if r == prop {
				t.Errorf("%s: %q must not be required (aliases accepted instead)", name, prop)
			}
		}
	}
	hasProp := func(name, prop string) {
		t.Helper()
		if _, ok := get(name).InputSchema.Properties[prop]; !ok {
			t.Errorf("%s: schema must publish property %q", name, prop)
		}
	}
	idTypes := func(name string) []string {
		t.Helper()
		raw, ok := get(name).InputSchema.Properties["id"]
		if !ok {
			t.Fatalf("%s: schema must publish id", name)
		}
		var schema struct {
			Type any `json:"type"`
		}
		encoded, _ := json.Marshal(raw)
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatalf("%s: marshal id schema: %v", name, err)
		}
		switch v := schema.Type.(type) {
		case string:
			return []string{v}
		case []any:
			out := make([]string, 0, len(v))
			for _, e := range v {
				out = append(out, fmt.Sprint(e))
			}
			return out
		}
		return nil
	}

	for _, tool := range []string{"mem_get_observation", "mem_update", "mem_delete", "mem_pin", "mem_unpin"} {
		notRequired(tool, "id")
		hasProp(tool, "observation_id")
		types := idTypes(tool)
		if len(types) != 2 || types[0] != "number" || types[1] != "string" {
			t.Errorf("%s: id types = %v, want [number string]", tool, types)
		}
	}
	notRequired("mem_judge", "relation")
	for _, prop := range []string{"verdict", "judgment", "rationale", "reasoning", "note"} {
		hasProp("mem_judge", prop)
	}
	notRequired("mem_judge_many", "judgments")
	hasProp("mem_judge_many", "candidates")
	notRequired("mem_session_summary", "content")
	for _, prop := range []string{"Goal", "Instructions", "Discoveries", "Accomplished", "Next Steps", "Relevant Files"} {
		hasProp("mem_session_summary", prop)
	}
	notRequired("mem_capture_passive", "content")
	hasProp("mem_capture_passive", "input")
	hasProp("mem_delete", "expected_id")
}
