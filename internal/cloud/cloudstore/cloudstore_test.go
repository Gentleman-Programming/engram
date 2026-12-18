package cloudstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/chunkcodec"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestNewRequiresDSN(t *testing.T) {
	_, err := New(cloud.Config{})
	if err == nil {
		t.Fatal("expected error when DSN is empty")
	}
}

func TestSummarizeChunkCountsEntities(t *testing.T) {
	counts := summarizeChunk([]byte(`{"sessions":[{"id":"s1"}],"observations":[{"id":1},{"id":2}],"prompts":[{"id":3}]}`))
	if counts.sessions != 1 || counts.observations != 2 || counts.prompts != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}

	empty := summarizeChunk([]byte(`{`))
	if empty.sessions != 0 || empty.observations != 0 || empty.prompts != 0 {
		t.Fatalf("invalid json must return zero counts, got %+v", empty)
	}
}

func TestChunkIDFromPayloadStable(t *testing.T) {
	payload := []byte(`{"sessions":[{"id":"s1"}],"observations":[],"prompts":[]}`)
	if got := chunkIDFromPayload(payload); got == "" || len(got) != 8 {
		t.Fatalf("expected 8-char chunk id, got %q", got)
	}
}

func TestMigrateAcceptsModernCloudChunksWithoutLegacyColumns(t *testing.T) {
	dsn := os.Getenv("CLOUDSTORE_TEST_DSN")
	if dsn == "" {
		t.Skip("CLOUDSTORE_TEST_DSN not set — skipping integration test (requires Postgres)")
	}
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		t.Skip("test requires URL-style CLOUDSTORE_TEST_DSN so a per-test search_path can be attached")
	}

	schema := fmt.Sprintf("cloudstore_modern_%d", time.Now().UnixNano())
	// Registered first so this observes the schema after all fixture cleanups.
	t.Cleanup(func() {
		observer, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Error("open fixture cleanup observer failed")
			return
		}
		defer func() {
			if err := observer.Close(); err != nil {
				t.Error("close fixture cleanup observer failed")
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var exists bool
		if err := observer.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
			t.Error("query fixture schema cleanup failed")
			return
		}
		if exists {
			t.Error("migration fixture schema remains after cleanup")
			return
		}
		t.Log("migration fixture schema removed")
	})
	adminDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	// Cleanups run in reverse registration order: drop the schema before closing.
	t.Cleanup(func() {
		if err := adminDB.Close(); err != nil {
			t.Error("close migration fixture admin database failed")
		}
	})
	if _, err := adminDB.ExecContext(context.Background(), `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := adminDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
			// Driver errors may include connection details; keep diagnostics bounded.
			t.Error("drop migration fixture schema failed")
		}
	})
	if os.Getenv("ENGRAM_TEST_MIGRATION_FIXTURE_FAILURE") == "1" {
		t.Fatal("intentional failure after migration fixture creation")
	}

	testDSN := dsn + "?search_path=" + schema
	if strings.Contains(dsn, "?") {
		testDSN = dsn + "&search_path=" + schema
	}
	db, err := sql.Open("pgx", testDSN)
	if err != nil {
		t.Fatalf("open schema db: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE cloud_chunks (
		project_name TEXT NOT NULL DEFAULT 'default',
		chunk_id TEXT NOT NULL,
		created_by TEXT NOT NULL,
		client_created_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		payload JSONB NOT NULL,
		sessions_count INTEGER NOT NULL DEFAULT 0,
		observations_count INTEGER NOT NULL DEFAULT 0,
		prompts_count INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		t.Fatalf("create modern cloud_chunks: %v", err)
	}
	db.Close()

	cs, err := New(cloud.Config{DSN: testDSN})
	if err != nil {
		t.Fatalf("New should migrate modern cloud_chunks without imported_at/sessions/memories/prompts: %v", err)
	}
	var indexDef string
	if err := cs.db.QueryRowContext(context.Background(), `SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'cloud_chunks' AND indexname = 'idx_cloud_chunks_project_created_at'`).Scan(&indexDef); err != nil {
		cs.Close()
		t.Fatalf("latest mutation chunk created_at index is missing: %v", err)
	}
	if !strings.Contains(indexDef, "(project_name, created_at)") {
		cs.Close()
		t.Fatalf("latest mutation chunk created_at index = %q, want (project_name, created_at)", indexDef)
	}
	cs.Close()
}

func migrationFixtureCleanupDiagnostic(output string) string {
	for _, diagnostic := range []string{
		"open fixture cleanup observer failed",
		"close fixture cleanup observer failed",
		"query fixture schema cleanup failed",
		"migration fixture schema remains after cleanup",
		"close migration fixture admin database failed",
		"drop migration fixture schema failed",
	} {
		if strings.Contains(output, diagnostic) {
			return diagnostic
		}
	}
	return ""
}

func TestMigrationFixtureCleanupDiagnostics(t *testing.T) {
	const removed = "migration fixture schema removed\n"
	const intentional = "intentional failure after migration fixture creation\n"
	for _, diagnostic := range []string{
		"open fixture cleanup observer failed",
		"close fixture cleanup observer failed",
		"query fixture schema cleanup failed",
		"migration fixture schema remains after cleanup",
		"close migration fixture admin database failed",
		"drop migration fixture schema failed",
	} {
		t.Run(diagnostic, func(t *testing.T) {
			output := intentional + diagnostic + "\n" + removed
			if got := migrationFixtureCleanupDiagnostic(output); got != diagnostic {
				t.Errorf("cleanup diagnostic = %q, want %q", got, diagnostic)
			}
		})
	}
	for _, output := range []string{removed, intentional + removed} {
		if got := migrationFixtureCleanupDiagnostic(output); got != "" {
			t.Errorf("healthy cleanup reported diagnostic %q", got)
		}
	}
}

func TestMigrationFixtureCleanup(t *testing.T) {
	dsn := os.Getenv("CLOUDSTORE_TEST_DSN")
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		t.Skip("requires URL-style CLOUDSTORE_TEST_DSN and disposable PostgreSQL")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name     string
		fail     string
		wantExit int
	}{
		{name: "success", fail: "0", wantExit: 0},
		{name: "failure_after_creation", fail: "1", wantExit: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestMigrateAcceptsModernCloudChunksWithoutLegacyColumns$", "-test.v", "-test.timeout=20s")
			cmd.Env = append(os.Environ(), "ENGRAM_TEST_MIGRATION_FIXTURE_FAILURE="+scenario.fail)
			output, err := cmd.CombinedOutput()
			exitCode := 0
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("run migration fixture subprocess: %v", err)
				}
				exitCode = exitErr.ExitCode()
			}
			if exitCode != scenario.wantExit {
				t.Errorf("exit code = %d, want %d", exitCode, scenario.wantExit)
			}
			if diagnostic := migrationFixtureCleanupDiagnostic(string(output)); diagnostic != "" {
				t.Errorf("subprocess reported cleanup error: %s", diagnostic)
			}
			if !strings.Contains(string(output), "migration fixture schema removed") {
				t.Error("subprocess did not confirm schema removal")
			}
			if strings.Contains(string(output), "intentional failure after migration fixture creation") != (scenario.fail == "1") {
				t.Error("subprocess did not reach the expected success/failure path")
			}
			if t.Failed() {
				t.Logf("migration fixture subprocess output:\n%s", output)
			}
		})
	}
}

func TestMaterializedMutationBatchChunkIncludesObservationAlongsidePromptAndSession(t *testing.T) {
	obsPayload := json.RawMessage(`{
		"sync_id":"obs-04081be99000bdf5",
		"session_id":"sess-newer",
		"type":"decision",
		"title":"newer observation",
		"content":"must be present in cloud_chunks",
		"project":"sias-app",
		"scope":"project",
		"created_at":"2026-05-04T01:49:52Z"
	}`)
	promptPayload := json.RawMessage(`{"sync_id":"prompt-newer","session_id":"sess-newer","content":"newer prompt","project":"sias-app","created_at":"2026-05-04T01:50:00Z"}`)
	sessionPayload := json.RawMessage(`{"id":"sess-newer","project":"sias-app","directory":"/work/sias-app","started_at":"2026-05-04T01:45:00Z"}`)

	payload, counts, err := materializedMutationBatchChunk([]MutationEntry{
		{Project: "sias-app", Entity: store.SyncEntitySession, EntityKey: "sess-newer", Op: store.SyncOpUpsert, Payload: sessionPayload},
		{Project: "sias-app", Entity: store.SyncEntityPrompt, EntityKey: "prompt-newer", Op: store.SyncOpUpsert, Payload: promptPayload},
		{Project: "sias-app", Entity: store.SyncEntityObservation, EntityKey: "obs-04081be99000bdf5", Op: store.SyncOpUpsert, Payload: obsPayload},
	})
	if err != nil {
		t.Fatalf("materializedMutationBatchChunk: %v", err)
	}
	if counts.sessions != 1 || counts.prompts != 1 || counts.observations != 1 {
		t.Fatalf("expected one session, prompt, and observation in chunk counts, got %+v", counts)
	}

	var chunk engramsync.ChunkData
	if err := json.Unmarshal(payload, &chunk); err != nil {
		t.Fatalf("decode materialized chunk: %v", err)
	}
	if len(chunk.Prompts) != 1 || len(chunk.Sessions) != 1 {
		t.Fatalf("expected prompt/session materialized, got sessions=%d prompts=%d", len(chunk.Sessions), len(chunk.Prompts))
	}
	if len(chunk.Observations) != 1 {
		t.Fatalf("expected newer observation mutation to be materialized into payload.observations, got %d", len(chunk.Observations))
	}
	if chunk.Observations[0].SyncID != "obs-04081be99000bdf5" {
		t.Fatalf("expected missing observation sync_id to be present, got %q", chunk.Observations[0].SyncID)
	}
	if len(chunk.Mutations) != 3 {
		t.Fatalf("expected mutation journal payloads retained for replay, got %d", len(chunk.Mutations))
	}
}

func TestMaterializedMutationBatchChunkCarriesRelationMutationWithoutTypedRows(t *testing.T) {
	relationPayload := json.RawMessage(`{
		"sync_id":"rel-04081be99000bdf5",
		"source_id":"obs-a",
		"target_id":"obs-b",
		"relation":"conflicts_with",
		"judgment_status":"judged",
		"marked_by_actor":"agent-a",
		"marked_by_kind":"agent",
		"marked_by_model":"model-a",
		"project":"sias-app",
		"created_at":"2026-05-04T01:49:52Z",
		"updated_at":"2026-05-04T01:50:00Z"
	}`)

	payload, counts, err := materializedMutationBatchChunk([]MutationEntry{
		{Project: "sias-app", Entity: store.SyncEntityRelation, EntityKey: "rel-04081be99000bdf5", Op: store.SyncOpUpsert, Payload: relationPayload},
	})
	if err != nil {
		t.Fatalf("materializedMutationBatchChunk: %v", err)
	}
	if counts.sessions != 0 || counts.observations != 0 || counts.prompts != 0 {
		t.Fatalf("relation-only mutation chunk must not increment typed counts, got %+v", counts)
	}

	var chunk engramsync.ChunkData
	if err := json.Unmarshal(payload, &chunk); err != nil {
		t.Fatalf("decode materialized chunk: %v", err)
	}
	if len(chunk.Sessions) != 0 || len(chunk.Observations) != 0 || len(chunk.Prompts) != 0 {
		t.Fatalf("relation-only mutation must not create typed rows, got sessions=%d observations=%d prompts=%d", len(chunk.Sessions), len(chunk.Observations), len(chunk.Prompts))
	}
	if len(chunk.Mutations) != 1 {
		t.Fatalf("expected relation mutation retained for replay, got %d", len(chunk.Mutations))
	}
	mutation := chunk.Mutations[0]
	if mutation.Entity != store.SyncEntityRelation || mutation.EntityKey != "rel-04081be99000bdf5" || mutation.Project != "sias-app" {
		t.Fatalf("expected canonical relation mutation, got %+v", mutation)
	}
}

func TestMaterializedMutationBatchChunksKeepProjectsSeparate(t *testing.T) {
	chunks, err := materializedMutationBatchChunks([]MutationEntry{
		{Project: "proj-a", Entity: store.SyncEntityPrompt, EntityKey: "prompt-a", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"prompt-a","session_id":"sess-a","content":"a"}`)},
		{Project: "proj-b", Entity: store.SyncEntityObservation, EntityKey: "obs-b", Op: store.SyncOpUpsert, Payload: json.RawMessage(`{"sync_id":"obs-b","session_id":"sess-b","type":"decision","title":"b","content":"b","scope":"project"}`)},
	})
	if err != nil {
		t.Fatalf("materializedMutationBatchChunks: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected one materialized chunk per project, got %d", len(chunks))
	}
	if chunks[0].project != "proj-a" || chunks[1].project != "proj-b" {
		t.Fatalf("expected project order preserved, got %q then %q", chunks[0].project, chunks[1].project)
	}
}

// Direct uploads deliberately retain payload IDs; this parity covers only
// canonically valid inputs and does not broaden direct-upload normalization.
func TestMutationOnlyChunkAndMutationPushMaterializeEquivalentEntries(t *testing.T) {
	project := "proj-mutation-parity"
	projectValue := project
	marshal := func(value any) json.RawMessage {
		t.Helper()
		payload, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal mutation payload: %v", err)
		}
		return payload
	}
	batch := []MutationEntry{
		{Project: project, Entity: store.SyncEntitySession, EntityKey: "sess-1", Op: store.SyncOpUpsert, Payload: marshal(store.Session{ID: "sess-1", Project: project, Directory: "/work/parity", StartedAt: "2026-05-04T09:00:00Z"})},
		{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: marshal(store.Observation{SyncID: "obs-1", SessionID: "sess-1", Project: &projectValue, Type: "decision", Title: "Parity", Content: "same materialization", Scope: "project", CreatedAt: "2026-05-04T09:01:00Z"})},
		{Project: project, Entity: store.SyncEntityPrompt, EntityKey: "prompt-1", Op: store.SyncOpUpsert, Payload: marshal(store.Prompt{SyncID: "prompt-1", SessionID: "sess-1", Project: project, Content: "parity prompt", CreatedAt: "2026-05-04T09:02:00Z"})},
	}
	directChunk := engramsync.ChunkData{Mutations: make([]store.SyncMutation, 0, len(batch))}
	for _, entry := range batch {
		directChunk.Mutations = append(directChunk.Mutations, store.SyncMutation{Project: entry.Project, Entity: entry.Entity, EntityKey: entry.EntityKey, Op: entry.Op, Payload: string(entry.Payload)})
	}
	direct, err := materializedChunkMutations(project, directChunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations direct: %v", err)
	}

	payload, _, err := materializedMutationBatchChunk(batch)
	if err != nil {
		t.Fatalf("materializedMutationBatchChunk: %v", err)
	}
	pushed, err := materializedChunkMutations(project, parseMustChunk(t, payload))
	if err != nil {
		t.Fatalf("materializedChunkMutations mutation push: %v", err)
	}
	if len(direct) != len(pushed) {
		t.Fatalf("expected %d parity entries, got %d", len(direct), len(pushed))
	}
	for i := range direct {
		if direct[i].Project != pushed[i].Project || direct[i].Entity != pushed[i].Entity || direct[i].EntityKey != pushed[i].EntityKey || direct[i].Op != pushed[i].Op || string(normalizeJSON(direct[i].Payload)) != string(normalizeJSON(pushed[i].Payload)) {
			t.Fatalf("entry %d differs between direct upload and mutation push\ndirect=%+v\npushed=%+v", i, direct[i], pushed[i])
		}
	}
}

func TestMaterializedChunkMutationsSkipsUnsupportedTypedOperations(t *testing.T) {
	entries, err := materializedChunkMutations("proj-unsupported-op", engramsync.ChunkData{Mutations: []store.SyncMutation{
		{Entity: store.SyncEntitySession, EntityKey: "sess-1", Op: "replace", Payload: `{"id":"sess-1"}`},
		{Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: "patch", Payload: `{"sync_id":"obs-1"}`},
		{Entity: store.SyncEntityPrompt, EntityKey: "prompt-1", Op: "merge", Payload: `{"sync_id":"prompt-1"}`},
		{Entity: store.SyncEntityRelation, EntityKey: "rel-1", Op: "replace", Payload: `{"sync_id":"rel-1","source_id":"obs-a","target_id":"obs-b","relation":"related","judgment_status":"judged","marked_by_actor":"agent-a","marked_by_kind":"agent"}`},
	}})
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}
	if len(entries) != 1 || entries[0].Entity != store.SyncEntityRelation || entries[0].Op != "replace" {
		t.Fatalf("expected only unchanged relation materialization, got %+v", entries)
	}
}

func TestMaterializedChunkMutationsRejectsInvalidTypedUpserts(t *testing.T) {
	tests := []struct{ name, entity, payload string }{
		{"session/malformed", store.SyncEntitySession, `{`},
		{"observation/malformed", store.SyncEntityObservation, `{`},
		{"prompt/malformed", store.SyncEntityPrompt, `{`},
		{"null", store.SyncEntitySession, `null`},
		{"session/mismatch", store.SyncEntitySession, `{"id":"payload-id"}`},
		{"observation/mismatch", store.SyncEntityObservation, `{"sync_id":"payload-id"}`},
		{"prompt/mismatch", store.SyncEntityPrompt, `{"sync_id":"payload-id"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := materializeChunkMutation("project", store.SyncMutation{Entity: test.entity, EntityKey: "entity-key", Op: store.SyncOpUpsert, Payload: test.payload})
			if err == nil {
				t.Fatalf("expected invalid %s upsert to fail", test.entity)
			}
		})
	}
}

func TestMutationEntrySignatureMatchesCanonicalChunkMutation(t *testing.T) {
	entry := MutationEntry{
		Project:   "proj-signature",
		Entity:    store.SyncEntityObservation,
		EntityKey: "obs-signature",
		Op:        store.SyncOpUpsert,
		Payload:   json.RawMessage(`{"sync_id":"obs-signature","session_id":"sess-signature","type":"decision","title":"Signature","content":"canonical","scope":"project"}`),
	}
	entrySig, err := mutationEntrySignature(entry)
	if err != nil {
		t.Fatalf("mutationEntrySignature: %v", err)
	}
	payload, _, err := materializedMutationBatchChunk([]MutationEntry{entry})
	if err != nil {
		t.Fatalf("materializedMutationBatchChunk: %v", err)
	}
	var chunk engramsync.ChunkData
	if err := json.Unmarshal(payload, &chunk); err != nil {
		t.Fatalf("decode materialized chunk: %v", err)
	}
	if len(chunk.Mutations) != 1 {
		t.Fatalf("expected one materialized mutation, got %d", len(chunk.Mutations))
	}
	chunkSig, err := syncMutationSignature(chunk.Mutations[0])
	if err != nil {
		t.Fatalf("syncMutationSignature: %v", err)
	}
	if entrySig != chunkSig {
		t.Fatalf("expected entry signature to match canonical chunk mutation\nentry=%q\nchunk=%q", entrySig, chunkSig)
	}
}

func TestMutationEntrySignatureMatchesLegacyRoundTrip(t *testing.T) {
	tests := []struct {
		name, entity, key, op, payload string
		valid                          bool
	}{
		{"opaque session upsert", " session ", " scheduled session ", " upsert ", `{"id":" scheduled session ","directory":" /fixture ","project":"old"}`, true},
		{"opaque session delete", "session", " session ", "delete", `{"id":" session ","directory":"/old","deleted_at":" 2026-05-04 "}`, true},
		{"legacy non-UTF-8 key", "session", " session-\xff\xfe ", "upsert", "{\"id\":\" session-\xff\xfe \",\"directory\":\"/fixture\"}", true},
		{"distinct opaque keys", "session", "session", "upsert", `{"id":" session ","directory":"/fixture"}`, false},
		{"derived observation key", "observation", "", "upsert", `{"sync_id":" obs ","session_id":" session ","type":"decision","title":" title ","content":" content ","scope":"project","review_after":{"z":0,"a":1}}`, true},
		{"encoded prompt", " prompt ", " prompt ", " upsert ", `"{\"sync_id\":\"prompt\",\"session_id\":\"session\",\"content\":\" content \"}"`, true},
		{"prompt delete", "prompt", " prompt ", "delete", `{"sync_id":"prompt","hard_delete":true}`, true},
		{"relation upsert", "relation", " relation ", "upsert", `{"sync_id":"relation","source_id":"source","target_id":"target","relation":"supports","judgment_status":"judged","marked_by_actor":" agent ","marked_by_kind":" agent ","confidence":0.875}`, true},
		{"invalid relation operation", "relation", "relation", "delete", `{"sync_id":"relation"}`, false},
		{"malformed payload", "prompt", "prompt", "upsert", `{"sync_id":`, false},
		{"absent payload", "prompt", "prompt", "upsert", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const project = "source-project"
			entry := MutationEntry{Project: " " + project + "\t", Entity: test.entity, EntityKey: test.key, Op: test.op, Payload: json.RawMessage(test.payload)}
			payload := test.payload
			if payload == "" {
				payload = "{}"
			}
			doc := engramsync.ChunkData{Mutations: []store.SyncMutation{{
				Project: project, Entity: strings.TrimSpace(test.entity),
				EntityKey: mutationEntityKey(test.entity, test.key),
				Op:        strings.TrimSpace(test.op), Payload: payload,
			}}}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			canonical, legacyErr := chunkcodec.CanonicalizeForProject(raw, project)
			got, gotErr := mutationEntrySignature(entry)
			if (legacyErr == nil) != test.valid || (gotErr == nil) != test.valid {
				t.Fatalf("valid=%t, legacy error=%v, signature error=%v", test.valid, legacyErr, gotErr)
			}
			if !test.valid {
				return
			}
			chunk, err := parseChunkData(canonical)
			if err != nil || len(chunk.Mutations) != 1 {
				t.Fatalf("expected a canonical mutation, got %d: %v", len(chunk.Mutations), err)
			}
			want, err := syncMutationSignature(chunk.Mutations[0])
			if err != nil || want != got {
				t.Fatalf("signature mismatch\ngot  %q\nwant %q\nerror: %v", got, want, err)
			}
		})
	}
}

func TestSyncMutationSignaturePreservesCanonicalBytes(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{"normalize keys", `{"b":3, "a":1, "b":2}`, `{"a":1,"b":2}`},
		{"valid number outside float64", `{"z":1e500, "a":2}`, `{"z":1e500, "a":2}`},
		{"invalid JSON", `{"z":`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := syncMutationSignature(store.SyncMutation{
				Project:   " fixture ",
				Entity:    " session ",
				EntityKey: " padded ",
				Op:        " upsert ",
				Payload:   tc.payload,
			})
			if tc.want == "" {
				if err == nil || err.Error() != "payload is not valid JSON" || got != "" {
					t.Fatalf("signature = %q, %v, want invalid JSON", got, err)
				}
				return
			}
			want := strings.Join([]string{"fixture", "session", " padded ", "upsert", tc.want}, "\x00")
			if err != nil || got != want {
				t.Fatalf("signature = %q, %v, want %q", got, err, want)
			}
		})
	}
}

func TestNormalizeJSONCanonicalizesEquivalentPayloads(t *testing.T) {
	a := []byte(`{"a":1,"b":[2,3]}`)
	b := []byte("{\n  \"b\": [2,3], \"a\":1\n}")
	if string(normalizeJSON(a)) != string(normalizeJSON(b)) {
		t.Fatalf("expected normalized payloads to match")
	}
}

func TestErrorSentinels(t *testing.T) {
	if !errors.Is(ErrChunkNotFound, ErrChunkNotFound) {
		t.Fatalf("expected ErrChunkNotFound to be comparable")
	}
	if !errors.Is(ErrChunkConflict, ErrChunkConflict) {
		t.Fatalf("expected ErrChunkConflict to be comparable")
	}
	if !errors.Is(ErrDashboardProjectInvalid, ErrDashboardProjectInvalid) {
		t.Fatalf("expected ErrDashboardProjectInvalid to be comparable")
	}
	if !errors.Is(ErrDashboardProjectForbidden, ErrDashboardProjectForbidden) {
		t.Fatalf("expected ErrDashboardProjectForbidden to be comparable")
	}
	if !errors.Is(ErrDashboardProjectNotFound, ErrDashboardProjectNotFound) {
		t.Fatalf("expected ErrDashboardProjectNotFound to be comparable")
	}
}

func TestDashboardScopedQueriesRejectInvalidOrOutOfScopeProjectBeforeDB(t *testing.T) {
	cs := &CloudStore{dashboardAllowedScopes: map[string]struct{}{"proj-a": {}}}

	tests := []struct {
		name string
		call func() error
		want error
	}{
		{
			name: "project detail rejects blank project",
			call: func() error {
				_, err := cs.ProjectDetail("   ")
				return err
			},
			want: ErrDashboardProjectInvalid,
		},
		{
			name: "project detail rejects out of scope project",
			call: func() error {
				_, err := cs.ProjectDetail("proj-b")
				return err
			},
			want: ErrDashboardProjectForbidden,
		},
		{
			name: "recent observations rejects out of scope project",
			call: func() error {
				_, err := cs.ListRecentObservations("proj-b", "", 10)
				return err
			},
			want: ErrDashboardProjectForbidden,
		},
		{
			name: "recent sessions rejects out of scope project",
			call: func() error {
				_, err := cs.ListRecentSessions("proj-b", "", 10)
				return err
			},
			want: ErrDashboardProjectForbidden,
		},
		{
			name: "recent prompts rejects out of scope project",
			call: func() error {
				_, err := cs.ListRecentPrompts("proj-b", "", 10)
				return err
			},
			want: ErrDashboardProjectForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if !errors.Is(err, tt.want) {
				t.Fatalf("expected error %v, got %v", tt.want, err)
			}
		})
	}
}

func TestIsUniqueViolation(t *testing.T) {
	if !isUniqueViolation(&pgconn.PgError{Code: "23505"}) {
		t.Fatal("expected Postgres unique violation to be detected")
	}
	if isUniqueViolation(errors.New("boom")) {
		t.Fatal("expected non-pg error to return false")
	}
}

func TestCollectSessionIDsIncludesChunkSessionsAndMutationSessions(t *testing.T) {
	sessionIDs := collectSessionIDsFromPayload([]byte(`{
		"sessions":[{"id":"s-1"}],
		"mutations":[
			{"entity":"session","entity_key":"s-1","op":"upsert","payload":"{\"id\":\"s-1\",\"directory\":\"/tmp/s-1\"}"},
			{"entity":"session","entity_key":"s-2","op":"upsert","payload":"{\"id\":\"s-2\",\"directory\":\"/tmp/s-2\"}"},
			{"entity":"session","entity_key":"s-3","op":"upsert","payload":"\"{\\\"id\\\":\\\"s-3\\\",\\\"directory\\\":\\\"/tmp/s-3\\\"}\""},
			{"entity":"session","entity_key":"s-4","op":"upsert","payload":"{\"directory\":\"/tmp/s-4\"}"},
			{"entity":" session ","entity_key":" s-5 ","op":" ","payload":"{\"directory\":\"/tmp/s-5\"}"},
			{"entity":"session","entity_key":"s-6","op":" upsert ","payload":"{\"directory\":\"/tmp/s-6\"}"},
			{"entity":"session","entity_key":"ignored-delete","op":"delete","payload":"{\"id\":\"ignored-delete\"}"},
			{"entity":"session","entity_key":"ignored-mismatch","op":"upsert","payload":"{\"id\":\"mismatched\",\"directory\":\"/tmp/mismatched\"}"},
			{"entity":"observation","entity_key":"obs-1","op":"upsert","payload":"{\"session_id\":\"not-a-session\"}"}
		]
	}`))

	if len(sessionIDs) != 6 {
		t.Fatalf("expected typed and mutation session IDs to dedupe, got %d: %+v", len(sessionIDs), sessionIDs)
	}
	for _, sessionID := range []string{"s-1", "s-2", "s-3", "s-4", " s-5 ", "s-6"} {
		if _, ok := sessionIDs[sessionID]; !ok {
			t.Fatalf("expected session id %q from chunk session or mutation", sessionID)
		}
	}
}

func TestParseClientCreatedAt(t *testing.T) {
	t.Run("empty is allowed", func(t *testing.T) {
		got, err := parseClientCreatedAt("")
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if got != nil {
			t.Fatalf("expected nil timestamp for empty input, got %v", got)
		}
	})

	t.Run("valid RFC3339", func(t *testing.T) {
		got, err := parseClientCreatedAt("2026-04-01T12:30:00Z")
		if err != nil {
			t.Fatalf("expected valid parse, got %v", err)
		}
		if got == nil || got.Format(time.RFC3339) != "2026-04-01T12:30:00Z" {
			t.Fatalf("unexpected timestamp parse result: %v", got)
		}
	})

	t.Run("invalid format returns error", func(t *testing.T) {
		if _, err := parseClientCreatedAt("not-a-time"); err == nil {
			t.Fatal("expected parse error for invalid timestamp")
		}
	})
}

func TestReadManifestEmitsOwnershipModeVersion(t *testing.T) {
	db, err := sql.Open(projectGrantBindingDriverName, "")
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	manifest, err := (&CloudStore{db: db}).ReadManifest(context.Background(), "proj-a")
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Version != 2 {
		t.Fatalf("manifest version = %d, want 2", manifest.Version)
	}
}

func TestSortManifestRowsByServerCreatedAtForReplay(t *testing.T) {
	rows := []manifestRow{
		{
			chunkID:       "chunk-newer-client-time",
			createdBy:     "dev-a",
			manifestTime:  time.Date(2026, 4, 8, 10, 0, 0, 0, time.UTC),
			serverCreated: time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC),
		},
		{
			chunkID:       "chunk-older-client-time",
			createdBy:     "dev-b",
			manifestTime:  time.Date(2026, 4, 9, 10, 0, 0, 0, time.UTC),
			serverCreated: time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC),
		},
	}

	entries := toManifestEntries(rows)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	gotOrder := []string{entries[0].ID, entries[1].ID}
	wantOrder := []string{"chunk-older-client-time", "chunk-newer-client-time"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("expected server-created ordering %v, got %v", wantOrder, gotOrder)
	}

	if entries[0].CreatedAt != "2026-04-09T10:00:00Z" || entries[1].CreatedAt != "2026-04-08T10:00:00Z" {
		t.Fatalf("expected manifest created_at to preserve metadata timestamps, got %+v", entries)
	}
}

func TestSortManifestRowsBreaksServerTimeTiesByChunkID(t *testing.T) {
	serverTimestamp := time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC)
	rows := []manifestRow{
		{chunkID: "b", createdBy: "dev", manifestTime: serverTimestamp, serverCreated: serverTimestamp},
		{chunkID: "a", createdBy: "dev", manifestTime: serverTimestamp, serverCreated: serverTimestamp},
	}
	entries := toManifestEntries(rows)
	gotOrder := []string{entries[0].ID, entries[1].ID}
	wantOrder := []string{"a", "b"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("expected deterministic chunk-id tie-break ordering %v, got %v", wantOrder, gotOrder)
	}
}

func TestMaterializedChunkMutationsBuildsOrderedUpserts(t *testing.T) {
	project := "proj-materialize"
	chunk := parseMustChunk(t, []byte(`{
		"sessions":[{"id":"s-1","project":"proj-materialize","directory":"/tmp/s-1","started_at":"2026-04-29T10:00:00Z"}],
		"observations":[{"sync_id":"obs-1","session_id":"s-1","project":"proj-materialize","type":"decision","title":"Decision","content":"Content","scope":"project","created_at":"2026-04-29T10:01:00Z","updated_at":"2026-04-29T10:01:00Z"}],
		"prompts":[{"sync_id":"prompt-1","session_id":"s-1","project":"proj-materialize","content":"Prompt","created_at":"2026-04-29T10:02:00Z"}]
	}`))

	entries, err := materializedChunkMutations(project, chunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}

	want := []struct {
		entity string
		key    string
	}{
		{store.SyncEntitySession, "s-1"},
		{store.SyncEntityObservation, "obs-1"},
		{store.SyncEntityPrompt, "prompt-1"},
	}
	for i, entry := range entries {
		if entry.Project != project || entry.Entity != want[i].entity || entry.EntityKey != want[i].key || entry.Op != store.SyncOpUpsert {
			t.Fatalf("entry %d mismatch: %+v", i, entry)
		}
		var payload map[string]any
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatalf("entry %d payload is not object JSON: %v", i, err)
		}
		if payload["project"] != project {
			t.Fatalf("entry %d payload project mismatch: %v", i, payload["project"])
		}
	}
}

func TestMaterializedChunkMutationsRejectsMissingSyncIDs(t *testing.T) {
	tests := []struct {
		name  string
		chunk engramsync.ChunkData
		want  string
	}{
		{
			name:  "observation missing sync id",
			chunk: engramsync.ChunkData{Observations: []store.Observation{{SessionID: "s-1"}}},
			want:  "observations[0].sync_id is required",
		},
		{
			name:  "prompt missing sync id",
			chunk: engramsync.ChunkData{Prompts: []store.Prompt{{SessionID: "s-1"}}},
			want:  "prompts[0].sync_id is required",
		},
		{
			name:  "relation missing entity key",
			chunk: engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntityRelation}}},
			want:  "mutations[0].entity_key is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := materializedChunkMutations("proj-a", tt.chunk)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q error, got %v", tt.want, err)
			}
		})
	}
}

func TestMaterializedChunkMutationsCarriesRelationFromChunkMutations(t *testing.T) {
	project := "proj-materialize-rel"
	relationPayload := `{"sync_id":"rel-1","source_id":"obs-a","target_id":"obs-b","relation":"related","judgment_status":"judged","marked_by_actor":"agent-a","marked_by_kind":"agent","project":"proj-materialize-rel"}`
	chunk := engramsync.ChunkData{
		Observations: []store.Observation{{SyncID: "obs-a"}, {SyncID: "obs-b"}},
		Mutations: []store.SyncMutation{
			{Project: project, Entity: store.SyncEntityRelation, EntityKey: "rel-1", Op: store.SyncOpUpsert, Payload: relationPayload},
			// A session/observation mutation that mirrors a typed row (as the push
			// materializer emits) must NOT produce a duplicate cloud_mutations entry.
			{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-a", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-a"}`},
		},
	}

	entries, err := materializedChunkMutations(project, chunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}

	// 2 observation upserts (from typed rows) + 1 relation (from chunk.Mutations); the
	// duplicate observation mutation must be skipped.
	if len(entries) != 3 {
		t.Fatalf("expected 2 observations + 1 relation, got %d: %+v", len(entries), entries)
	}

	var relation *MutationEntry
	for i := range entries {
		if entries[i].Entity == store.SyncEntityRelation {
			if relation != nil {
				t.Fatalf("expected exactly one relation entry, got a duplicate: %+v", entries)
			}
			relation = &entries[i]
		}
	}
	if relation == nil {
		t.Fatalf("expected relation entry materialized from chunk.Mutations, got %+v", entries)
	}
	if relation.EntityKey != "rel-1" || relation.Op != store.SyncOpUpsert || relation.Project != project {
		t.Fatalf("unexpected relation entry: %+v", *relation)
	}
	var payload map[string]any
	if err := json.Unmarshal(relation.Payload, &payload); err != nil {
		t.Fatalf("relation payload is not object JSON: %v", err)
	}
	if payload["sync_id"] != "rel-1" {
		t.Fatalf("relation payload not preserved: %+v", payload)
	}
}

// #837: a prompt is hard-deleted locally, so it cannot ride in chunk.Prompts.
// Its delete travels only as a chunk.Mutations entry and must still materialize.
func TestMaterializedChunkMutationsCarriesPromptDeleteFromChunkMutations(t *testing.T) {
	project := "proj-materialize-prompt-delete"
	deletePayload := `{"sync_id":"prompt-1","session_id":"s-1","project":"proj-materialize-prompt-delete","deleted":true,"hard_delete":true,"deleted_at":"2026-04-29T10:05:00Z"}`
	chunk := engramsync.ChunkData{
		Sessions: []store.Session{{ID: "s-1", Project: project}},
		Mutations: []store.SyncMutation{
			{Project: project, Entity: store.SyncEntityPrompt, EntityKey: "prompt-1", Op: store.SyncOpDelete, Payload: deletePayload},
		},
	}

	entries, err := materializedChunkMutations(project, chunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}

	if len(entries) != 2 {
		t.Fatalf("expected session upsert + prompt delete, got %d: %+v", len(entries), entries)
	}

	var promptDelete *MutationEntry
	for i := range entries {
		if entries[i].Entity == store.SyncEntityPrompt {
			promptDelete = &entries[i]
		}
	}
	if promptDelete == nil {
		t.Fatalf("expected prompt delete materialized from chunk.Mutations, got %+v", entries)
	}
	if promptDelete.EntityKey != "prompt-1" || promptDelete.Op != store.SyncOpDelete || promptDelete.Project != project {
		t.Fatalf("unexpected prompt delete entry: %+v", *promptDelete)
	}
	var payload map[string]any
	if err := json.Unmarshal(promptDelete.Payload, &payload); err != nil {
		t.Fatalf("prompt delete payload is not object JSON: %v", err)
	}
	if payload["sync_id"] != "prompt-1" {
		t.Fatalf("prompt delete payload not preserved: %+v", payload)
	}
}

// #837: DeleteObservation(id, hardDelete=true) removes the row exactly like
// DeletePrompt, so its delete can only travel as a chunk.Mutations entry too.
func TestMaterializedChunkMutationsCarriesObservationHardDeleteFromChunkMutations(t *testing.T) {
	project := "proj-materialize-obs-hard-delete"
	deletePayload := `{"sync_id":"obs-1","session_id":"s-1","project":"proj-materialize-obs-hard-delete","deleted":true,"hard_delete":true,"deleted_at":"2026-04-29T10:05:00Z"}`
	chunk := engramsync.ChunkData{
		Sessions: []store.Session{{ID: "s-1", Project: project}},
		Mutations: []store.SyncMutation{
			{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpDelete, Payload: deletePayload},
		},
	}

	entries, err := materializedChunkMutations(project, chunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}

	if len(entries) != 2 {
		t.Fatalf("expected session upsert + observation delete, got %d: %+v", len(entries), entries)
	}
	var observationDelete *MutationEntry
	for i := range entries {
		if entries[i].Entity == store.SyncEntityObservation {
			observationDelete = &entries[i]
		}
	}
	if observationDelete == nil {
		t.Fatalf("expected observation delete materialized from chunk.Mutations, got %+v", entries)
	}
	if observationDelete.EntityKey != "obs-1" || observationDelete.Op != store.SyncOpDelete || observationDelete.Project != project {
		t.Fatalf("unexpected observation delete entry: %+v", *observationDelete)
	}
}

// A soft-deleted observation still rides in chunk.Observations (its row survives
// with deleted_at set), so it materializes an upsert. The paired delete mutation
// must materialize after it, otherwise replaying cloud_mutations resurrects it.
func TestMaterializedChunkMutationsOrdersObservationSoftDeleteAfterTypedUpsert(t *testing.T) {
	project := "proj-materialize-obs-soft-delete"
	deletedAt := "2026-04-29T10:05:00Z"
	chunk := engramsync.ChunkData{
		Observations: []store.Observation{{SyncID: "obs-1", SessionID: "s-1", DeletedAt: &deletedAt}},
		Mutations: []store.SyncMutation{
			{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpDelete, Payload: `{"sync_id":"obs-1","session_id":"s-1","deleted":true,"deleted_at":"2026-04-29T10:05:00Z"}`},
		},
	}

	entries, err := materializedChunkMutations(project, chunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected typed upsert + delete, got %d: %+v", len(entries), entries)
	}
	if entries[0].Op != store.SyncOpUpsert || entries[1].Op != store.SyncOpDelete {
		t.Fatalf("expected the delete to be materialized last, got %+v", entries)
	}
}

// The skip that dropped prompt deletes exists to keep upserts from being
// materialized twice — once from the typed collection and once from the
// mirrored chunk.Mutations entry. That invariant must survive the fix.
func TestMaterializedChunkMutationsMaterializesUpsertsExactlyOnce(t *testing.T) {
	project := "proj-materialize-no-duplicates"
	chunk := engramsync.ChunkData{
		Sessions:     []store.Session{{ID: "s-1", Project: project}},
		Observations: []store.Observation{{SyncID: "obs-1", SessionID: "s-1"}},
		Prompts:      []store.Prompt{{SyncID: "prompt-1", SessionID: "s-1", Project: project}},
		Mutations: []store.SyncMutation{
			{Project: project, Entity: store.SyncEntitySession, EntityKey: "s-1", Op: store.SyncOpUpsert, Payload: `{"id":"s-1"}`},
			{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-1"}`},
			{Project: project, Entity: store.SyncEntityPrompt, EntityKey: "prompt-1", Op: store.SyncOpUpsert, Payload: `{"sync_id":"prompt-1"}`},
		},
	}

	entries, err := materializedChunkMutations(project, chunk)
	if err != nil {
		t.Fatalf("materializedChunkMutations: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected exactly one entry per typed row, got %d: %+v", len(entries), entries)
	}
	seen := make(map[string]int, len(entries))
	for _, entry := range entries {
		if entry.Op != store.SyncOpUpsert {
			t.Fatalf("expected only upserts, got %+v", entry)
		}
		seen[entry.Entity+"/"+entry.EntityKey]++
	}
	for key, count := range seen {
		if count != 1 {
			t.Fatalf("entry %s materialized %d times, want exactly 1", key, count)
		}
	}
}

func TestInsertMutationBatchFailureIdentifiesFailingEntryAndRollsBack(t *testing.T) {
	resetPartialFailDriver(1) // succeed first INSERT, fail the second
	db, err := sql.Open("cloudstore-partial-fail-driver", "dsn")
	if err != nil {
		t.Fatalf("open partial failure db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cs := &CloudStore{db: db}

	_, err = cs.InsertMutationBatch(context.Background(), []MutationEntry{
		{Project: "proj-a", Entity: "custom", EntityKey: "first-entry", Op: "upsert", Payload: json.RawMessage(`{}`)},
		{Project: "proj-a", Entity: "failing-entity", EntityKey: "failing-key", Op: "upsert", Payload: json.RawMessage(`{}`)},
	})
	if err == nil {
		t.Fatal("expected the second entry to fail")
	}
	for _, want := range []string{
		"batch_index=1",
		`entity="failing-entity"`,
		`entity_key="failing-key"`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("InsertMutationBatch error = %q, want %q", err, want)
		}
	}
	if tx := partialFailDriverSingleton.lastTx; tx == nil || !tx.rolledBack || tx.committed {
		t.Fatalf("expected rollback without commit after second-entry failure, got %+v", tx)
	}

	cause := errors.New("raw-cause-secret-must-not-appear")
	entryErr := &MutationBatchEntryError{BatchIndex: 1, Entity: "failing-entity", EntityKey: "failing-key", Err: cause}
	if strings.Contains(entryErr.Error(), cause.Error()) {
		t.Fatalf("public mutation batch error exposes wrapped cause: %q", entryErr)
	}
	if !errors.Is(entryErr, cause) {
		t.Fatal("expected wrapped cause to remain discoverable with errors.Is")
	}
}

type replayIndexDriver struct {
	indexErr error
	inserts  int
}

type replayIndexConn struct{ state *replayIndexDriver }
type replayIndexRows struct {
	payload []byte
	done    bool
}

func (d *replayIndexDriver) Open(string) (driver.Conn, error) { return &replayIndexConn{state: d}, nil }
func (d *replayIndexDriver) Connect(context.Context) (driver.Conn, error) {
	return d.Open("")
}
func (d *replayIndexDriver) Driver() driver.Driver { return d }
func (c *replayIndexConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (c *replayIndexConn) Close() error { return nil }
func (c *replayIndexConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}
func (c *replayIndexConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "SELECT payload::text FROM cloud_chunks") {
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
	return &replayIndexRows{payload: []byte(`{"sessions":[{"id":"s-1"}]}`)}, nil
}
func (c *replayIndexConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(query, "INSERT INTO cloud_project_sessions") {
		return nil, fmt.Errorf("unexpected exec: %s", query)
	}
	c.state.inserts++
	if c.state.indexErr != nil {
		return nil, c.state.indexErr
	}
	return driver.RowsAffected(0), nil
}
func (r *replayIndexRows) Columns() []string { return []string{"payload"} }
func (r *replayIndexRows) Close() error      { return nil }
func (r *replayIndexRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.payload
	return nil
}

func TestWriteChunkReplayIndexFailure(t *testing.T) {
	cause := errors.New("session index unavailable")
	for _, tt := range []struct {
		name     string
		indexErr error
	}{
		{name: "index failure", indexErr: cause},
		{name: "healthy replay"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := &replayIndexDriver{indexErr: tt.indexErr}
			db := sql.OpenDB(state)
			t.Cleanup(func() { _ = db.Close() })
			payload := []byte(`{"sessions":[{"id":"s-1"}]}`)
			err := (&CloudStore{db: db}).WriteChunk(context.Background(), "project", chunkIDFromPayload(payload), "tester", "", payload)
			if !errors.Is(err, tt.indexErr) || (tt.indexErr != nil && !strings.Contains(err.Error(), `index session "s-1"`)) {
				t.Fatalf("replay error = %v, want index error %v", err, tt.indexErr)
			}
			if state.inserts != 1 {
				t.Fatalf("index insert count = %d, want 1", state.inserts)
			}
		})
	}
}

func TestWriteChunkMaterializesRelationMutationIntoCloudMutations(t *testing.T) {
	cs := openTestCloudStore(t)
	project := "test-chunk-relation-" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "-")
	payload, err := chunkcodec.CanonicalizeForProject([]byte(`{
		"observations":[
			{"sync_id":"obs-a","session_id":"s-1","type":"decision","title":"A","content":"A","scope":"project","created_at":"2026-04-29T10:01:00Z","updated_at":"2026-04-29T10:01:00Z"},
			{"sync_id":"obs-b","session_id":"s-1","type":"decision","title":"B","content":"B","scope":"project","created_at":"2026-04-29T10:01:00Z","updated_at":"2026-04-29T10:01:00Z"}
		],
		"mutations":[
			{"entity":"relation","entity_key":"rel-1","op":"upsert","payload":"{\"sync_id\":\"rel-1\",\"source_id\":\"obs-a\",\"target_id\":\"obs-b\",\"relation\":\"related\",\"judgment_status\":\"judged\",\"marked_by_actor\":\"agent-a\",\"marked_by_kind\":\"agent\"}"}
		]
	}`), project)
	if err != nil {
		t.Fatalf("canonicalize chunk: %v", err)
	}
	chunkID := chunkIDFromPayload(payload)

	if err := cs.WriteChunk(context.Background(), project, chunkID, "tester", "2026-04-29T10:03:00Z", payload); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}

	mutations, _, _, err := cs.ListMutationsSince(context.Background(), 0, 100, []string{project})
	if err != nil {
		t.Fatalf("ListMutationsSince: %v", err)
	}
	foundRelation := false
	for _, m := range mutations {
		if m.Entity == store.SyncEntityRelation && m.EntityKey == "rel-1" {
			foundRelation = true
			if m.Project != project || m.Op != store.SyncOpUpsert {
				t.Fatalf("unexpected relation mutation: %+v", m)
			}
		}
	}
	if !foundRelation {
		t.Fatalf("expected relation materialized into cloud_mutations, got %+v", mutations)
	}

	// Replay must stay idempotent — no duplicate relation row.
	if err := cs.WriteChunk(context.Background(), project, chunkID, "tester", "2026-04-29T10:03:00Z", payload); err != nil {
		t.Fatalf("replay WriteChunk: %v", err)
	}
	after, _, _, err := cs.ListMutationsSince(context.Background(), 0, 100, []string{project})
	if err != nil {
		t.Fatalf("ListMutationsSince after replay: %v", err)
	}
	relCount := 0
	for _, m := range after {
		if m.Entity == store.SyncEntityRelation && m.EntityKey == "rel-1" {
			relCount++
		}
	}
	if relCount != 1 {
		t.Fatalf("expected exactly one relation row after replay, got %d", relCount)
	}
}

func TestWriteChunkRejectsIncompleteRelationBeforePersistence(t *testing.T) {
	cs := openTestCloudStore(t)
	project := "test-invalid-chunk-relation-" + strings.ReplaceAll(t.Name(), "/", "-")
	payload := []byte(`{
		"mutations":[
			{"entity":"relation","entity_key":"rel-1","op":"upsert","payload":"{\"source_id\":\"obs-a\",\"target_id\":\"obs-b\",\"relation\":\"related\",\"judgment_status\":\"judged\",\"marked_by_actor\":\"agent-a\",\"marked_by_kind\":\"agent\"}"}
		]
	}`)

	err := cs.WriteChunk(context.Background(), project, chunkIDFromPayload(payload), "tester", "2026-04-29T10:03:00Z", payload)
	if err == nil || !strings.Contains(err.Error(), "mutations[0].payload.sync_id is required") {
		t.Fatalf("expected missing relation sync_id error, got %v", err)
	}

	var chunks, mutations int
	if err := cs.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM cloud_chunks WHERE project_name = $1`, project).Scan(&chunks); err != nil {
		t.Fatalf("count chunks: %v", err)
	}
	if err := cs.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM cloud_mutations WHERE project = $1`, project).Scan(&mutations); err != nil {
		t.Fatalf("count mutations: %v", err)
	}
	if chunks != 0 || mutations != 0 {
		t.Fatalf("expected no persisted chunk or mutation after validation failure, got chunks=%d mutations=%d", chunks, mutations)
	}
}

func TestWriteChunkMaterializesMutationsAndIsReplayIdempotent(t *testing.T) {
	cs := openTestCloudStore(t)
	project := "test-chunk-materialize-" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "-")
	payload, err := chunkcodec.CanonicalizeForProject([]byte(`{
		"sessions":[{"id":"s-1","directory":"/tmp/s-1","started_at":"2026-04-29T10:00:00Z"}],
		"observations":[{"sync_id":"obs-1","session_id":"s-1","type":"decision","title":"Decision","content":"Content","scope":"project","created_at":"2026-04-29T10:01:00Z","updated_at":"2026-04-29T10:01:00Z"}],
		"prompts":[{"sync_id":"prompt-1","session_id":"s-1","content":"Prompt","created_at":"2026-04-29T10:02:00Z"}]
	}`), project)
	if err != nil {
		t.Fatalf("canonicalize chunk: %v", err)
	}
	chunkID := chunkIDFromPayload(payload)

	if err := cs.WriteChunk(context.Background(), project, chunkID, "tester", "2026-04-29T10:03:00Z", payload); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}
	stored, err := cs.ReadChunk(context.Background(), project, chunkID)
	if err != nil {
		t.Fatalf("ReadChunk: %v", err)
	}
	if string(normalizeJSON(stored)) != string(normalizeJSON(payload)) {
		t.Fatalf("stored chunk payload mismatch")
	}

	mutations, _, _, err := cs.ListMutationsSince(context.Background(), 0, 100, []string{project})
	if err != nil {
		t.Fatalf("ListMutationsSince: %v", err)
	}
	if len(mutations) != 3 {
		t.Fatalf("expected 3 materialized mutations, got %d: %+v", len(mutations), mutations)
	}
	if mutations[0].Entity != store.SyncEntitySession || mutations[1].Entity != store.SyncEntityObservation || mutations[2].Entity != store.SyncEntityPrompt {
		t.Fatalf("expected session/observation/prompt order, got %+v", mutations)
	}
	if mutations[1].EntityKey != "obs-1" || mutations[1].Op != store.SyncOpUpsert || mutations[1].Project != project {
		t.Fatalf("unexpected observation mutation: %+v", mutations[1])
	}

	if err := cs.WriteChunk(context.Background(), project, chunkID, "tester", "2026-04-29T10:03:00Z", payload); err != nil {
		t.Fatalf("replay WriteChunk: %v", err)
	}
	mutationsAfterReplay, _, _, err := cs.ListMutationsSince(context.Background(), 0, 100, []string{project})
	if err != nil {
		t.Fatalf("ListMutationsSince after replay: %v", err)
	}
	if len(mutationsAfterReplay) != 3 {
		t.Fatalf("expected replay not to duplicate mutations, got %d: %+v", len(mutationsAfterReplay), mutationsAfterReplay)
	}
}

func TestWriteChunkMaterializesCanonicalMutationOnlyUpserts(t *testing.T) {
	cs := openTestCloudStore(t)
	project := uniqueCloudstoreTestProject("mutation-only-upserts")
	cleanupCloudstoreProject(t, cs, project)
	payload, err := chunkcodec.CanonicalizeForProject([]byte(`{"mutations":[
		{"entity":"session","entity_key":"sess-1","op":"upsert","payload":"{\"id\":\"sess-1\",\"project\":\"`+project+`\",\"directory\":\"/work\",\"started_at\":\"2026-05-04T09:00:00Z\"}"},
		{"entity":"observation","entity_key":"obs-1","op":"upsert","payload":"{\"sync_id\":\"obs-1\",\"session_id\":\"sess-1\",\"project\":\"`+project+`\",\"type\":\"decision\",\"title\":\"Mutation only\",\"content\":\"materialized\",\"scope\":\"project\",\"created_at\":\"2026-05-04T09:01:00Z\"}"},
		{"entity":"prompt","entity_key":"prompt-1","op":"upsert","payload":"{\"sync_id\":\"prompt-1\",\"session_id\":\"sess-1\",\"project\":\"`+project+`\",\"content\":\"mutation prompt\",\"created_at\":\"2026-05-04T09:02:00Z\"}"}
	]}`), project)
	if err != nil {
		t.Fatalf("canonicalize chunk: %v", err)
	}
	ctx, chunkID := context.Background(), chunkIDFromPayload(payload)
	if err := cs.WriteChunk(ctx, project, chunkID, "tester", "2026-05-04T09:03:00Z", payload); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}
	mutations, _, _, err := cs.ListMutationsSince(ctx, 0, 10, []string{project})
	if err != nil || len(mutations) != 3 {
		t.Fatalf("expected three materialized mutations, got %+v, %v", mutations, err)
	}
	seen := map[string]int{}
	for _, mutation := range mutations {
		seen[mutation.Entity+"/"+mutation.EntityKey]++
	}
	for _, key := range []string{"session/sess-1", "observation/obs-1", "prompt/prompt-1"} {
		if seen[key] != 1 {
			t.Fatalf("expected one materialized %s, got %+v", key, seen)
		}
	}
	known, err := cs.KnownSessionIDs(ctx, project)
	if err != nil || !containsSessionID(known, "sess-1") {
		t.Fatalf("expected indexed mutation-only session, got %+v, %v", known, err)
	}
	if err := cs.WriteChunk(ctx, project, chunkID, "tester", "2026-05-04T09:03:00Z", payload); err != nil {
		t.Fatalf("replay WriteChunk: %v", err)
	}
	if mutations, _, _, err = cs.ListMutationsSince(ctx, 0, 10, []string{project}); err != nil || len(mutations) != 3 {
		t.Fatalf("expected idempotent replay, got %+v, %v", mutations, err)
	}
}

func containsSessionID(ids map[string]struct{}, id string) bool {
	_, ok := ids[id]
	return ok
}

func TestBackfillMutationChunksMaterializesExistingMutationRows(t *testing.T) {
	cs := openTestCloudStore(t)
	ctx := context.Background()
	project := uniqueCloudstoreTestProject("mutation-backfill")
	cleanupCloudstoreProject(t, cs, project)

	insertLegacyCloudMutation(t, cs, project, store.SyncEntitySession, "sess-backfill", store.SyncOpUpsert, `{"id":"sess-backfill","directory":"/work/backfill","started_at":"2026-05-04T01:45:00Z"}`)
	insertLegacyCloudMutation(t, cs, project, store.SyncEntityObservation, "obs-backfill", store.SyncOpUpsert, `{"sync_id":"obs-backfill","session_id":"sess-backfill","type":"decision","title":"Backfilled observation","content":"must be reconstructed from chunks","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)

	dryRun, err := cs.BackfillMutationChunks(ctx, project, false)
	if err != nil {
		t.Fatalf("BackfillMutationChunks dry-run: %v", err)
	}
	if dryRun.Applied || dryRun.CandidateMutations != 2 || dryRun.ChunksPlanned != 1 || dryRun.ChunksInserted != 0 {
		t.Fatalf("unexpected dry-run report: %+v", dryRun)
	}
	if got := countCloudChunksForProject(t, cs, project); got != 0 {
		t.Fatalf("dry-run must not insert chunks, got %d", got)
	}

	report, err := cs.BackfillMutationChunks(ctx, project, true)
	if err != nil {
		t.Fatalf("BackfillMutationChunks apply: %v", err)
	}
	if !report.Applied || report.CandidateMutations != 2 || report.ChunksPlanned != 1 || report.ChunksInserted != 1 {
		t.Fatalf("unexpected apply report: %+v", report)
	}

	chunks := readCloudChunksForProject(t, cs, project)
	if len(chunks) != 1 {
		t.Fatalf("expected one repair chunk, got %d", len(chunks))
	}
	var chunk engramsync.ChunkData
	if err := json.Unmarshal(chunks[0], &chunk); err != nil {
		t.Fatalf("decode repair chunk: %v", err)
	}
	if len(chunk.Sessions) != 1 || chunk.Sessions[0].ID != "sess-backfill" {
		t.Fatalf("expected session upsert in repair chunk, got %+v", chunk.Sessions)
	}
	if len(chunk.Observations) != 1 || chunk.Observations[0].SyncID != "obs-backfill" {
		t.Fatalf("expected observation upsert in payload.observations after repair, got %+v", chunk.Observations)
	}
	if len(chunk.Mutations) != 2 {
		t.Fatalf("expected original mutation replay entries retained, got %d", len(chunk.Mutations))
	}
}

func TestBackfillMutationChunksIsIdempotent(t *testing.T) {
	cs := openTestCloudStore(t)
	ctx := context.Background()
	project := uniqueCloudstoreTestProject("mutation-backfill-idempotent")
	cleanupCloudstoreProject(t, cs, project)

	insertLegacyCloudMutation(t, cs, project, store.SyncEntityObservation, "obs-idempotent", store.SyncOpUpsert, `{"sync_id":"obs-idempotent","session_id":"sess-idempotent","type":"decision","title":"Idempotent observation","content":"materialize once","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)

	first, err := cs.BackfillMutationChunks(ctx, project, true)
	if err != nil {
		t.Fatalf("first BackfillMutationChunks: %v", err)
	}
	if first.ChunksInserted != 1 {
		t.Fatalf("expected first repair to insert one chunk, got %+v", first)
	}
	var progress []string
	second, err := cs.BackfillMutationChunksWithProgress(ctx, project, true, func(phase string, rows int) {
		progress = append(progress, fmt.Sprintf("%s/%d", phase, rows))
	})
	if err != nil {
		t.Fatalf("second BackfillMutationChunks: %v", err)
	}
	if second.ChunksPlanned != 0 || second.ChunksInserted != 0 || second.AlreadyMaterialized != 1 {
		t.Fatalf("expected second repair to be noop, got %+v", second)
	}
	if !slices.Equal(progress, []string{"chunks/1", "journal/1"}) {
		t.Errorf("repair progress = %v, want [chunks/1 journal/1]", progress)
	}
	if got := countCloudChunksForProject(t, cs, project); got != 1 {
		t.Fatalf("expected no duplicate chunks after rerun, got %d", got)
	}
}

// Issue #2506: backfill chunks were inserted without created_at, so every
// chunk in the repair transaction shared the transaction's NOW() value and
// the manifest (ORDER BY created_at, chunk_id) listed them in chunk-hash
// order instead of mutation seq order. The stamp must be explicit,
// distinct, and strictly increasing in chunk (seq) order.
func TestBackfillMutationChunksAssignsMonotonicCreatedAt(t *testing.T) {
	const project = "proj-backfill-created-at"
	state := &backfillStampDriver{dbNow: time.Now().UTC()}
	for i := 0; i < 205; i++ {
		syncID := fmt.Sprintf("obs-%03d", i)
		payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"sess-1","type":"decision","title":"Title %03d","content":"Content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`, syncID, i)
		state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, syncID, store.SyncOpUpsert, payload})
	}
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })

	report, err := (&CloudStore{db: db}).BackfillMutationChunks(context.Background(), project, true)
	if err != nil {
		t.Fatalf("BackfillMutationChunks: %v", err)
	}
	if report.ChunksPlanned != 3 || report.ChunksInserted != 3 {
		t.Fatalf("expected 3 planned/inserted backfill chunks, got %+v", report)
	}
	if len(state.chunkInserts) != 3 {
		t.Fatalf("expected 3 chunk inserts, got %d", len(state.chunkInserts))
	}
	stamps := make([]time.Time, 0, len(state.chunkInserts))
	seenIDs := make(map[string]struct{})
	for i, insert := range state.chunkInserts {
		if !strings.Contains(insert.query, "created_at") {
			t.Fatalf("chunk insert %d does not set created_at explicitly: %s", i, insert.query)
		}
		var stamp *time.Time
		for _, arg := range insert.args {
			if ts, ok := arg.(time.Time); ok {
				stamp = &ts
			}
		}
		if stamp == nil {
			t.Fatalf("chunk insert %d carries no explicit created_at timestamp arg: %v", i, insert.args)
		}
		stamps = append(stamps, *stamp)
		if len(insert.args) > 1 {
			if id, ok := insert.args[1].(string); ok {
				if _, dup := seenIDs[id]; dup {
					t.Fatalf("chunk insert %d repeats chunk id %q", i, id)
				}
				seenIDs[id] = struct{}{}
			}
		}
	}
	for i := 1; i < len(stamps); i++ {
		if !stamps[i].After(stamps[i-1]) {
			t.Fatalf("backfill created_at not strictly increasing at %d: %v after %v (all: %v)", i, stamps[i], stamps[i-1], stamps)
		}
	}
}

// Issue #2506 review: the shared repair base must come from the database
// clock inside the repair transaction, not the application clock. When the
// application clock lags PostgreSQL, an app-clock base can sort repaired
// updates before older chunks (for example, an existing observation chunk
// stamped at database time), so the stale mutation applies last on import.
func TestBackfillMutationChunksUsesDatabaseClockBase(t *testing.T) {
	const project = "proj-backfill-db-clock-base"
	dbNow := time.Now().UTC().Add(time.Hour).Truncate(mutationBackfillCreatedAtStep)
	olderChunkCreatedAt := dbNow.Add(-10 * time.Second)
	state := &backfillStampDriver{dbNow: dbNow}
	for i := 0; i < 205; i++ {
		syncID := fmt.Sprintf("obs-%03d", i)
		payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"sess-1","type":"decision","title":"Title %03d","content":"Content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`, syncID, i)
		state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, syncID, store.SyncOpUpsert, payload})
	}
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })

	report, err := (&CloudStore{db: db}).BackfillMutationChunks(context.Background(), project, true)
	if err != nil {
		t.Fatalf("BackfillMutationChunks: %v", err)
	}
	if report.ChunksPlanned != 3 || report.ChunksInserted != 3 {
		t.Fatalf("expected 3 planned/inserted backfill chunks, got %+v", report)
	}
	if state.clockQueries != 1 {
		t.Fatalf("expected one database clock read inside the repair transaction, got %d", state.clockQueries)
	}
	if len(state.chunkInserts) != 3 {
		t.Fatalf("expected 3 chunk inserts, got %d", len(state.chunkInserts))
	}
	for i, insert := range state.chunkInserts {
		var stamp time.Time
		found := false
		for _, arg := range insert.args {
			if ts, ok := arg.(time.Time); ok {
				stamp, found = ts, true
			}
		}
		if !found {
			t.Fatalf("chunk insert %d carries no explicit created_at timestamp arg: %v", i, insert.args)
		}
		want := mutationBackfillChunkCreatedAt(dbNow, i)
		if !stamp.Equal(want) {
			t.Fatalf("chunk insert %d created_at = %v, want database-clock base %v", i, stamp, want)
		}
		if !stamp.After(olderChunkCreatedAt) {
			t.Fatalf("chunk insert %d created_at %v does not sort after existing chunk %v", i, stamp, olderChunkCreatedAt)
		}
	}
}

// Issue #2506 review: the repair transaction reads one database clock value
// before inserting any chunk. If that clock read fails the repair must surface
// the wrapped error, roll back the transaction, and insert no chunks.
func TestBackfillMutationChunksClockReadErrorRollsBack(t *testing.T) {
	const project = "proj-backfill-clock-error"
	clockErr := errors.New("database clock unavailable")
	state := &backfillStampDriver{dbNow: time.Now().UTC(), clockErr: clockErr}
	payload := `{"sync_id":"obs-001","session_id":"sess-1","type":"decision","title":"Title","content":"Content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, "obs-001", store.SyncOpUpsert, payload})
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })

	report, err := (&CloudStore{db: db}).BackfillMutationChunks(context.Background(), project, true)
	if err == nil {
		t.Fatalf("expected clock-read error, got report %+v", report)
	}
	if !errors.Is(err, clockErr) {
		t.Fatalf("clock-read error = %v, want wrapped %v", err, clockErr)
	}
	if !strings.Contains(err.Error(), "cloudstore: read mutation chunk backfill database clock") {
		t.Fatalf("clock-read error = %q, want clock-read context", err)
	}
	if state.committed {
		t.Fatal("clock-read failure must not commit the repair transaction")
	}
	if !state.rolledBack {
		t.Fatal("clock-read failure must roll back the repair transaction")
	}
	if state.clockQueries != 1 {
		t.Fatalf("clock read attempts = %d, want 1", state.clockQueries)
	}
	if len(state.chunkInserts) != 0 {
		t.Fatalf("clock-read failure recorded %d chunk inserts, want 0", len(state.chunkInserts))
	}
}

// Issue #2506 review: a live chunk write must sort after every already stored
// chunk for its project even when the database clock lags a repaired chunk.
func TestWriteChunkCreatedAtAdvancesPastExistingChunks(t *testing.T) {
	const project = "proj-write-chunk-created-at"
	dbNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	maxExisting := dbNow.Add(time.Second)
	state := &backfillStampDriver{dbNow: dbNow, maxCreatedAt: &maxExisting}
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })
	payload := []byte(`{"sessions":[{"id":"s-1"}]}`)

	if err := (&CloudStore{db: db}).WriteChunk(context.Background(), project, chunkIDFromPayload(payload), "tester", "", payload); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}
	if len(state.chunkInserts) != 1 {
		t.Fatalf("expected 1 chunk insert, got %d", len(state.chunkInserts))
	}
	insert := state.chunkInserts[0]
	if !strings.Contains(insert.query, "created_at") {
		t.Fatalf("chunk insert does not set created_at explicitly: %s", insert.query)
	}
	var stamp time.Time
	found := false
	for _, arg := range insert.args {
		if ts, ok := arg.(time.Time); ok {
			stamp, found = ts, true
		}
	}
	if !found {
		t.Fatalf("chunk insert carries no explicit created_at timestamp arg: %v", insert.args)
	}
	want := maxExisting.Add(mutationBackfillCreatedAtStep)
	if !stamp.Equal(want) {
		t.Fatalf("WriteChunk created_at = %v, want advancing past existing chunk to %v", stamp, want)
	}
	if !state.committed {
		t.Fatal("expected successful WriteChunk to commit its transaction")
	}
}

func TestInsertMutationBatchLocksProjectBeforeJournalInsert(t *testing.T) {
	const project = "proj-batch-lock-order"
	state := &backfillStampDriver{dbNow: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })
	cs := &CloudStore{db: db}

	seqs, err := cs.InsertMutationBatch(context.Background(), []MutationEntry{{
		Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert,
		Payload:   json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Lock first","content":"Body","scope":"project","created_at":"2026-05-04T01:49:52Z"}`),
		CreatedBy: "live-writer",
	}})
	if err != nil {
		t.Fatalf("InsertMutationBatch: %v", err)
	}
	if len(seqs) != 1 {
		t.Fatalf("InsertMutationBatch returned %d sequences, want 1", len(seqs))
	}
	if len(state.events) < 2 || state.events[0] != "lock" || state.events[1] != "journal" {
		t.Fatalf("mutation batch transaction order = %v, want project lock before journal insert", state.events)
	}
}

func TestMutationChunkTimestampAllocationFailuresRollBackAndRetry(t *testing.T) {
	newBatch := func(project string) []MutationEntry {
		return []MutationEntry{{
			Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert,
			Payload:   json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Batch retry","content":"Body","scope":"project","created_at":"2026-05-04T01:49:52Z"}`),
			CreatedBy: "live-writer",
		}}
	}
	for _, tc := range []struct {
		name                string
		lockFailure         bool
		wantContext         string
		wantFirstMaxQueries int
		wantRetryMaxQueries int
	}{
		{name: "lock failure", lockFailure: true, wantContext: "lock mutation chunk order", wantRetryMaxQueries: 1},
		{name: "max lookup failure", wantContext: "read latest mutation chunk created_at", wantFirstMaxQueries: 1, wantRetryMaxQueries: 2},
	} {
		t.Run("mutation batch/"+tc.name, func(t *testing.T) {
			const project = "proj-batch-allocation-failure"
			previous := time.Date(2026, 12, 16, 12, 0, 1, 0, time.UTC)
			cause := errors.New("injected mutation batch allocation failure")
			state := &backfillStampDriver{dbNow: previous.Add(-time.Second), maxCreatedAt: &previous}
			if tc.lockFailure {
				state.lockErr = cause
			} else {
				state.maxErr = cause
			}
			db := sql.OpenDB(state)
			t.Cleanup(func() { _ = db.Close() })
			cs := &CloudStore{db: db}

			seqs, err := cs.InsertMutationBatch(context.Background(), newBatch(project))
			if err == nil {
				t.Fatalf("expected injeced failure, got sequences %v", seqs)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("InsertMutationBatch error = %v, want wrapped %v", err, cause)
			}
			if !strings.Contains(err.Error(), tc.wantContext) {
				t.Fatalf("InsertMutationBatch error = %q, want context %q", err, tc.wantContext)
			}
			if len(seqs) != 0 {
				t.Fatalf("failed batch accepted sequences %v, want none", seqs)
			}
			if state.committed || state.commitCount != 0 {
				t.Fatal("failed batch must not commit its transaction")
			}
			if !state.rolledBack {
				t.Fatal("failed batch must roll back its transaction")
			}
			if state.committedJournalInserts != 0 || state.committedChunkInserts != 0 {
				t.Fatalf("failed batch committed journal=%d chunks=%d, want 0/0", state.committedJournalInserts, state.committedChunkInserts)
			}
			if len(state.chunkInserts) != 0 {
				t.Fatalf("failed batch inserted %d chunks, want 0", len(state.chunkInserts))
			}
			if state.maxQueries != tc.wantFirstMaxQueries {
				t.Fatalf("max timestamp queries before retry = %d, want %d", state.maxQueries, tc.wantFirstMaxQueries)
			}
			if tc.lockFailure && state.journalInserts != 0 {
				t.Fatalf("lock failure still attempted %d journal inserts, want 0", state.journalInserts)
			}

			state.lockErr = nil
			state.maxErr = nil
			state.rolledBack = false
			seqs, err = cs.InsertMutationBatch(context.Background(), newBatch(project))
			if err != nil {
				t.Fatalf("retry InsertMutationBatch: %v", err)
			}
			if len(seqs) != 1 {
				t.Fatalf("retry accepted %d sequences, want 1", len(seqs))
			}
			if state.maxQueries != tc.wantRetryMaxQueries {
				t.Fatalf("max timestamp queries = %d, want %d", state.maxQueries, tc.wantRetryMaxQueries)
			}
			if !state.committed || state.commitCount != 1 {
				t.Fatalf("retry commit count = %d committed=%v, want one commit", state.commitCount, state.committed)
			}
			if state.rolledBack {
				t.Fatal("successful retry must not roll back")
			}
			if state.committedJournalInserts != 1 || state.committedChunkInserts != 1 {
				t.Fatalf("retry committed journal=%d chunks=%d, want 1/1", state.committedJournalInserts, state.committedChunkInserts)
			}
			if len(state.chunkInserts) != 1 {
				t.Fatalf("retry inserted %d chunks, want 1", len(state.chunkInserts))
			}
			var stamp time.Time
			found := false
			for _, arg := range state.chunkInserts[0].args {
				if ts, ok := arg.(time.Time); ok {
					stamp, found = ts, true
				}
			}
			if !found {
				t.Fatalf("retry chunk carries no created_at timestamp: %v", state.chunkInserts[0].args)
			}
			if want := previous.Add(mutationBackfillCreatedAtStep); !stamp.Equal(want) || !stamp.After(previous) {
				t.Fatalf("retry chunk created_at = %v, want %v after previous chunk %v", stamp, want, previous)
			}
		})
	}

	for _, tc := range []struct {
		name           string
		lockFailure    bool
		wantContext    string
		wantClockReads int
		wantMaxQueries int
	}{
		{name: "lock failure", lockFailure: true, wantContext: "lock mutation chunk order"},
		{name: "max lookup failure", wantContext: "read latest mutation chunk created_at", wantClockReads: 1, wantMaxQueries: 1},
	} {
		t.Run("direct write/"+tc.name, func(t *testing.T) {
			payload := []byte(`{"sessions":[{"id":"s-1"}]}`)
			cause := errors.New("injected direct write allocation failure")
			state := &backfillStampDriver{dbNow: time.Now().UTC()}
			if tc.lockFailure {
				state.lockErr = cause
			} else {
				state.maxErr = cause
			}
			db := sql.OpenDB(state)
			t.Cleanup(func() { _ = db.Close() })
			err := (&CloudStore{db: db}).WriteChunk(context.Background(), "proj-write-allocation-failure", chunkIDFromPayload(payload), "tester", "", payload)
			if err == nil {
				t.Fatal("expected injected direct write allocation failure")
			}
			if !errors.Is(err, cause) {
				t.Fatalf("WriteChunk error = %v, want wrapped %v", err, cause)
			}
			if !strings.Contains(err.Error(), tc.wantContext) {
				t.Fatalf("WriteChunk error = %q, want context %q", err, tc.wantContext)
			}
			if state.committed || !state.rolledBack {
				t.Fatal("direct write allocation failure must roll back without committing")
			}
			if state.clockQueries != tc.wantClockReads || state.maxQueries != tc.wantMaxQueries {
				t.Fatalf("clock=%d max=%d reads, want %d/%d", state.clockQueries, state.maxQueries, tc.wantClockReads, tc.wantMaxQueries)
			}
			if len(state.chunkInserts) != 0 {
				t.Fatalf("direct write allocation failure inserted %d chunks, want 0", len(state.chunkInserts))
			}
		})

		t.Run("repair/"+tc.name, func(t *testing.T) {
			const project = "proj-repair-allocation-failure"
			cause := errors.New("injected repair allocation failure")
			state := &backfillStampDriver{dbNow: time.Now().UTC()}
			if tc.lockFailure {
				state.lockErr = cause
			} else {
				state.maxErr = cause
			}
			payload := `{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Repair retry","content":"Body","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
			state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, "obs-1", store.SyncOpUpsert, payload})
			db := sql.OpenDB(state)
			t.Cleanup(func() { _ = db.Close() })
			report, err := (&CloudStore{db: db}).BackfillMutationChunks(context.Background(), project, true)
			if err == nil {
				t.Fatalf("expected injected repair allocation failure, got report %+v", report)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("BackfillMutationChunks error = %v, want wrapped %v", err, cause)
			}
			if !strings.Contains(err.Error(), tc.wantContext) {
				t.Fatalf("BackfillMutationChunks error = %q, want context %q", err, tc.wantContext)
			}
			if report.ChunksInserted != 0 {
				t.Fatalf("failed repair reported inserted chunks = %d, want 0", report.ChunksInserted)
			}
			if state.committed || !state.rolledBack {
				t.Fatal("repair allocation failure must roll back without committing")
			}
			if state.clockQueries != tc.wantClockReads || state.maxQueries != tc.wantMaxQueries {
				t.Fatalf("clock=%d max=%d reads, want %d/%d", state.clockQueries, state.maxQueries, tc.wantClockReads, tc.wantMaxQueries)
			}
			if len(state.chunkInserts) != 0 {
				t.Fatalf("repair allocation failure inserted %d chunks, want 0", len(state.chunkInserts))
			}
		})
	}
}

// Issue #2506 review: the repair transaction must not rely on the server's
// default isolation. Under REPEATABLE READ the snapshot is taken at the first
// statement (the project advisory lock), so a writer that commits while repair
// waits for the lock is invisible to the post-lock fingerprint and timestamp
// floor reads. READ COMMITTED takes a fresh snapshot per statement and sees it.
func TestBackfillMutationChunksRepairTransactionUsesReadCommitted(t *testing.T) {
	const project = "proj-repair-isolation"
	state := &backfillStampDriver{dbNow: time.Now().UTC()}
	payload := `{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Isolation","content":"Body","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, "obs-1", store.SyncOpUpsert, payload})
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })

	if _, err := (&CloudStore{db: db}).BackfillMutationChunks(context.Background(), project, true); err != nil {
		t.Fatalf("BackfillMutationChunks: %v", err)
	}
	if len(state.txIsolations) != 1 {
		t.Fatalf("repair opened %d transactions, want 1", len(state.txIsolations))
	}
	if want := driver.IsolationLevel(sql.LevelReadCommitted); state.txIsolations[0] != want {
		t.Fatalf("repair transaction isolation = %v, want READ COMMITTED (%v)", state.txIsolations[0], want)
	}
}

func TestRetryMutationChunkBackfillStalePlanBounded(t *testing.T) {
	stale := fmt.Errorf("%w: project changed", ErrMutationChunkBackfillStalePlan)
	t.Run("retries to success", func(t *testing.T) {
		calls := 0
		want := MutationChunkBackfillReport{Project: "proj", ChunksInserted: 2}
		report, err := retryMutationChunkBackfillStalePlan(context.Background(), 4, func() (MutationChunkBackfillReport, error) {
			calls++
			if calls < 3 {
				return MutationChunkBackfillReport{}, stale
			}
			return want, nil
		})
		if err != nil {
			t.Fatalf("retry error = %v, want nil", err)
		}
		if calls != 3 || report != want {
			t.Fatalf("calls=%d report=%+v, want calls=3 report=%+v", calls, report, want)
		}
	})
	t.Run("bounded attempts", func(t *testing.T) {
		calls := 0
		_, err := retryMutationChunkBackfillStalePlan(context.Background(), 3, func() (MutationChunkBackfillReport, error) {
			calls++
			return MutationChunkBackfillReport{}, stale
		})
		if calls != 3 {
			t.Fatalf("retry calls = %d, want bounded 3", calls)
		}
		if !errors.Is(err, ErrMutationChunkBackfillStalePlan) {
			t.Fatalf("bounded retry error = %v, want wrapped stale plan error", err)
		}
	})
	t.Run("does not retry other errors", func(t *testing.T) {
		cause := errors.New("database unavailable")
		calls := 0
		_, err := retryMutationChunkBackfillStalePlan(context.Background(), 4, func() (MutationChunkBackfillReport, error) {
			calls++
			return MutationChunkBackfillReport{}, fmt.Errorf("repair failed: %w", cause)
		})
		if calls != 1 {
			t.Fatalf("retry calls = %d, want 1 for non-stale error", calls)
		}
		if !errors.Is(err, cause) {
			t.Fatalf("non-stale error = %v, want wrapped %v", err, cause)
		}
	})
	t.Run("stops on canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		_, err := retryMutationChunkBackfillStalePlan(ctx, 4, func() (MutationChunkBackfillReport, error) {
			calls++
			cancel()
			return MutationChunkBackfillReport{}, stale
		})
		if calls != 1 {
			t.Fatalf("retry calls after context cancel = %d, want 1", calls)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled retry error = %v, want context.Canceled", err)
		}
	})
}

func TestBackfillMutationChunksRetainsNewerUnmatchedVersionThroughSQLiteImport(t *testing.T) {
	const project = "proj-backfill-reverse-history"
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	sessionPayload := `{"id":"sess-1","directory":"/work","started_at":"2026-05-04T01:45:00Z"}`
	olderObsPayload := `{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Older title","content":"Older content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	newerObsPayload := `{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Newer title","content":"Newer content","scope":"project","created_at":"2026-05-04T01:50:52Z"}`
	sessionEntry := MutationEntry{Project: project, Entity: store.SyncEntitySession, EntityKey: "sess-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(sessionPayload)}
	olderObsEntry := MutationEntry{Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(olderObsPayload)}
	existingPayload, _, err := materializedMutationBatchChunk([]MutationEntry{sessionEntry, olderObsEntry})
	if err != nil {
		t.Fatalf("materialize existing chunk: %v", err)
	}
	state := newBackfillOrderDriver(start)
	state.disableClockRendezvous = true
	state.maxByProject[project] = start
	state.chunks = append(state.chunks, backfillOrderChunk{project: project, createdBy: "live-writer", stamp: start, payload: existingPayload})
	state.entries = append(state.entries,
		[]driver.Value{project, store.SyncEntitySession, "sess-1", store.SyncOpUpsert, sessionPayload},
		[]driver.Value{project, store.SyncEntityObservation, "obs-1", store.SyncOpUpsert, olderObsPayload},
		[]driver.Value{project, store.SyncEntityObservation, "obs-1", store.SyncOpUpsert, newerObsPayload},
	)
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })

	report, err := (&CloudStore{db: db}).BackfillMutationChunks(context.Background(), project, true)
	if err != nil {
		t.Fatalf("BackfillMutationChunks: %v", err)
	}
	if report.ChunksPlanned != 1 || report.ChunksInserted != 1 {
		t.Fatalf("repair planned/inserted %d/%d chunks, want 1/1 for newer unmatched observation", report.ChunksPlanned, report.ChunksInserted)
	}

	state.mu.Lock()
	chunks := append([]backfillOrderChunk(nil), state.chunks...)
	state.mu.Unlock()
	slices.SortFunc(chunks, func(a, b backfillOrderChunk) int {
		if !a.stamp.Equal(b.stamp) {
			if a.stamp.Before(b.stamp) {
				return -1
			}
			return 1
		}
		return strings.Compare(chunkIDFromPayload(a.payload), chunkIDFromPayload(b.payload))
	})
	transport := newCaptureTransport()
	transport.manifest = &engramsync.Manifest{Version: 2, Chunks: make([]engramsync.ChunkEntry, 0, len(chunks))}
	for _, chunk := range chunks {
		id := chunkIDFromPayload(chunk.payload)
		transport.manifest.Chunks = append(transport.manifest.Chunks, engramsync.ChunkEntry{
			ID: id, CreatedBy: chunk.createdBy, CreatedAt: chunk.stamp.UTC().Format(time.RFC3339),
		})
		transport.chunks[id] = chunk.payload
	}
	local := newPropagationTestStore(t)
	if err := local.EnrollProject(project); err != nil {
		t.Fatalf("enroll project: %v", err)
	}
	if _, err := engramsync.NewCloudWithTransport(local, transport, project).Import(); err != nil {
		t.Fatalf("import repaired manifest through SQLite: %v", err)
	}
	observation, err := local.GetObservationBySyncID("obs-1")
	if err != nil {
		t.Fatalf("stored observation lookup: %v", err)
	}
	if observation.Title != "Newer title" {
		t.Fatalf("stored observation title = %q, want newer unmatched version %q", observation.Title, "Newer title")
	}
}

func TestBackfillMutationChunksRetryPublishesUnrelatedPendingWork(t *testing.T) {
	const project = "proj-backfill-retry-pending"
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	state := newBackfillOrderDriver(start)
	state.disableClockRendezvous = true
	state.pauseFirstBegin()
	t.Cleanup(state.releaseFirstBegin)
	oldPayload := `{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Old title","content":"Old content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	otherPayload := `{"sync_id":"obs-2","session_id":"sess-1","type":"decision","title":"Unrelated pending","content":"Other content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	state.entries = append(state.entries,
		[]driver.Value{project, store.SyncEntityObservation, "obs-1", store.SyncOpUpsert, oldPayload},
		[]driver.Value{project, store.SyncEntityObservation, "obs-2", store.SyncOpUpsert, otherPayload},
	)
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })
	cs := &CloudStore{db: db}

	type repairResult struct {
		report MutationChunkBackfillReport
		err    error
	}
	repairDone := make(chan repairResult, 1)
	repairCtx, cancelRepair := context.WithCancel(context.Background())
	t.Cleanup(cancelRepair)
	go func() {
		report, err := cs.BackfillMutationChunksWithProgressRetry(repairCtx, project, true, nil)
		repairDone <- repairResult{report: report, err: err}
	}()

	select {
	case <-state.pauseBeginStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first repair attempt to begin")
	}
	livePayload := json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Live title","content":"Live content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)
	if _, err := cs.InsertMutationBatch(context.Background(), []MutationEntry{{
		Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert,
		Payload: livePayload, CreatedBy: "live-writer",
	}}); err != nil {
		t.Fatalf("InsertMutationBatch live writer: %v", err)
	}
	state.releaseFirstBegin()

	var res repairResult
	select {
	case res = <-repairDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stale-plan retry to finish")
	}
	if res.err != nil {
		t.Fatalf("BackfillMutationChunksWithProgressRetry: %v", res.err)
	}
	if res.report.ChunksInserted != 1 {
		t.Fatalf("retry inserted %d chunks, want 1 for unrelated pending observation", res.report.ChunksInserted)
	}
	state.mu.Lock()
	chunks := append([]backfillOrderChunk(nil), state.chunks...)
	state.mu.Unlock()
	repairChunks := 0
	foundUnrelated := false
	for _, chunk := range chunks {
		if chunk.createdBy != "mutation-backfill" {
			continue
		}
		repairChunks++
		var data engramsync.ChunkData
		if err := json.Unmarshal(chunk.payload, &data); err != nil {
			t.Fatalf("decode repair chunk: %v", err)
		}
		for _, observation := range data.Observations {
			if observation.SyncID == "obs-1" {
				t.Fatalf("repair published stale obs-1 version %q after live update", observation.Title)
			}
			if observation.SyncID == "obs-2" && observation.Title == "Unrelated pending" {
				foundUnrelated = true
			}
		}
	}
	if repairChunks != 1 {
		t.Fatalf("repair published %d chunks, want 1", repairChunks)
	}
	if !foundUnrelated {
		t.Fatal("successful retry did not publish unrelated pending observation obs-2")
	}
}

type backfillChunkInsertRecord struct {
	query string
	args  []any
}

type backfillStampDriver struct {
	entries                 [][]driver.Value
	chunkInserts            []backfillChunkInsertRecord
	committed               bool
	rolledBack              bool
	dbNow                   time.Time
	maxCreatedAt            *time.Time
	clockQueries            int
	clockErr                error
	lockErr                 error
	maxErr                  error
	maxQueries              int
	journalInserts          int
	committedJournalInserts int
	committedChunkInserts   int
	pendingJournalInserts   int
	pendingChunkInserts     int
	commitCount             int
	seq                     int64
	events                  []string
	txIsolations            []driver.IsolationLevel
	inTx                    bool
}

func (d *backfillStampDriver) Open(string) (driver.Conn, error) {
	return &backfillStampConn{state: d}, nil
}
func (d *backfillStampDriver) Connect(context.Context) (driver.Conn, error) { return d.Open("") }
func (d *backfillStampDriver) Driver() driver.Driver                        { return d }

type backfillStampConn struct{ state *backfillStampDriver }

func (c *backfillStampConn) Prepare(string) (driver.Stmt, error) {
	return nil, driver.ErrSkip
}
func (c *backfillStampConn) Close() error { return nil }
func (c *backfillStampConn) Begin() (driver.Tx, error) {
	c.state.inTx = true
	c.state.pendingJournalInserts = 0
	c.state.pendingChunkInserts = 0
	return &backfillStampTx{state: c.state}, nil
}
func (c *backfillStampConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.state.txIsolations = append(c.state.txIsolations, opts.Isolation)
	return c.Begin()
}
func (c *backfillStampConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "SELECT NOW()"):
		if !c.state.inTx {
			return nil, fmt.Errorf("database clock query outside transaction: %s", query)
		}
		c.state.clockQueries++
		if c.state.clockErr != nil {
			return nil, c.state.clockErr
		}
		return &backfillStampRows{columns: []string{"now"}, values: [][]driver.Value{{c.state.dbNow}}}, nil
	case strings.Contains(query, "SELECT COUNT(*), MAX(created_at) FROM cloud_chunks"):
		return &backfillStampRows{columns: []string{"count", "max"}, values: [][]driver.Value{{int64(0), nil}}}, nil
	case strings.Contains(query, "SELECT MAX(created_at) FROM cloud_chunks"):
		c.state.maxQueries++
		if c.state.maxErr != nil {
			return nil, c.state.maxErr
		}
		var value any
		if c.state.maxCreatedAt != nil {
			value = *c.state.maxCreatedAt
		}
		return &backfillStampRows{columns: []string{"max"}, values: [][]driver.Value{{value}}}, nil
	case strings.Contains(query, "SELECT payload FROM cloud_chunks WHERE project_name"):
		return &backfillStampRows{columns: []string{"payload"}}, nil
	case strings.Contains(query, "SELECT payload::text FROM cloud_chunks WHERE project_name"):
		return &backfillStampRows{columns: []string{"payload"}}, nil
	case strings.Contains(query, "INSERT INTO cloud_mutations"):
		if !c.state.inTx {
			return nil, fmt.Errorf("journal insert outside transaction: %s", query)
		}
		c.state.journalInserts++
		c.state.pendingJournalInserts++
		c.state.seq++
		c.state.events = append(c.state.events, "journal")
		return &backfillStampRows{columns: []string{"seq"}, values: [][]driver.Value{{c.state.seq}}}, nil
	case strings.Contains(query, "FROM cloud_mutations"):
		if !strings.Contains(query, "SELECT seq,") {
			return &backfillStampRows{
				columns: []string{"project", "entity", "entity_key", "op", "payload"},
				values:  c.state.entries,
			}, nil
		}
		values := make([][]driver.Value, 0, len(c.state.entries))
		for i, entry := range c.state.entries {
			row := make([]driver.Value, 0, len(entry)+1)
			row = append(row, int64(i+1))
			row = append(row, entry...)
			values = append(values, row)
		}
		return &backfillStampRows{
			columns: []string{"seq", "project", "entity", "entity_key", "op", "payload"},
			values:  values,
		}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}
func (c *backfillStampConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.Contains(query, "pg_advisory_xact_lock"):
		c.state.events = append(c.state.events, "lock")
		if c.state.lockErr != nil {
			return nil, c.state.lockErr
		}
		return driver.RowsAffected(0), nil
	case strings.Contains(query, "INSERT INTO cloud_chunks"):
		values := make([]any, 0, len(args))
		for _, arg := range args {
			values = append(values, arg.Value)
		}
		c.state.pendingChunkInserts++
		c.state.events = append(c.state.events, "chunk")
		c.state.chunkInserts = append(c.state.chunkInserts, backfillChunkInsertRecord{query: query, args: values})
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "INSERT INTO cloud_project_sessions"):
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "INSERT INTO cloud_mutations"):
		return driver.RowsAffected(1), nil
	default:
		return nil, fmt.Errorf("unexpected exec: %s", query)
	}
}

type backfillStampTx struct{ state *backfillStampDriver }

func (tx *backfillStampTx) Commit() error {
	tx.state.committed = true
	tx.state.commitCount++
	tx.state.committedJournalInserts += tx.state.pendingJournalInserts
	tx.state.committedChunkInserts += tx.state.pendingChunkInserts
	tx.state.pendingJournalInserts = 0
	tx.state.pendingChunkInserts = 0
	tx.state.inTx = false
	return nil
}
func (tx *backfillStampTx) Rollback() error {
	tx.state.pendingJournalInserts = 0
	tx.state.pendingChunkInserts = 0
	tx.state.inTx = false
	tx.state.rolledBack = true
	return nil
}

// Issue #2506 review: a concurrent live mutation batch must never sort before
// a repair chunk planned in the same window. The repair holds the project
// manifest-order advisory lock from before its clock read through its chunk
// inserts, and both writers stamp chunks past the latest stored timestamp, so a
// live batch that starts after the repair clock read sorts after every repaired
// chunk.
func TestBackfillMutationChunksConcurrentLiveBatchSortsAfterRepair(t *testing.T) {
	const project = "proj-backfill-live-order"
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	state := newBackfillOrderDriver(start)
	// Materialized parent session, repaired in the first chunk, so the real
	// SQLite importer below can apply the observations instead of deferring them.
	sessionPayload := `{"id":"sess-1","directory":"/work","started_at":"2026-05-04T01:45:00Z"}`
	state.entries = append(state.entries, []driver.Value{project, store.SyncEntitySession, "sess-1", store.SyncOpUpsert, sessionPayload})
	for i := 0; i < 205; i++ {
		syncID := fmt.Sprintf("obs-%03d", i)
		payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"sess-1","type":"decision","title":"Title %03d","content":"Content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`, syncID, i)
		state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, syncID, store.SyncOpUpsert, payload})
	}
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })
	cs := &CloudStore{db: db}

	type repairResult struct {
		report MutationChunkBackfillReport
		err    error
	}
	repairDone := make(chan repairResult, 1)
	repairCtx, cancelRepair := context.WithCancel(context.Background())
	t.Cleanup(cancelRepair)
	go func() {
		report, err := cs.BackfillMutationChunks(repairCtx, project, true)
		repairDone <- repairResult{report: report, err: err}
	}()

	select {
	case <-state.clockRead:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for repair database clock read")
	}

	livePayload := `{"sync_id":"obs-204","session_id":"sess-1","type":"decision","title":"Live title","content":"Live content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	liveDone := make(chan error, 1)
	go func() {
		_, err := cs.InsertMutationBatch(context.Background(), []MutationEntry{{
			Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-204",
			Op: store.SyncOpUpsert, Payload: json.RawMessage(livePayload), CreatedBy: "live-writer",
		}})
		liveDone <- err
	}()

	var liveFinished bool
	var liveErr error
	select {
	case <-state.waitsStarted:
		// The live batch is serialized behind the repair transaction.
	case <-state.liveInserted:
		// Pre-fix behavior: the live batch inserted while the repair was still
		// between its clock read and its chunk inserts.
	case liveErr = <-liveDone:
		liveFinished = true
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for live batch to reach the repair window")
	}
	if liveFinished && liveErr != nil {
		t.Fatalf("InsertMutationBatch failed before the repair window: %v", liveErr)
	}
	close(state.proceedRepair)

	repairRes := <-repairDone
	if repairRes.err != nil {
		t.Fatalf("BackfillMutationChunks: %v", repairRes.err)
	}
	if repairRes.report.ChunksPlanned != 3 || repairRes.report.ChunksInserted != 3 {
		t.Fatalf("expected 3 planned/inserted repair chunks, got %+v", repairRes.report)
	}
	if !liveFinished {
		if err := <-liveDone; err != nil {
			t.Fatalf("InsertMutationBatch: %v", err)
		}
	}

	state.mu.Lock()
	chunks := append([]backfillOrderChunk(nil), state.chunks...)
	state.mu.Unlock()

	repairStamps := make([]time.Time, 0, 3)
	var liveStamps []time.Time
	for _, chunk := range chunks {
		if chunk.createdBy == "mutation-backfill" {
			repairStamps = append(repairStamps, chunk.stamp)
		} else {
			liveStamps = append(liveStamps, chunk.stamp)
		}
	}
	if len(repairStamps) != 3 || len(liveStamps) != 1 {
		t.Fatalf("recorded chunks repair=%d live=%d, want repair=3 live=1", len(repairStamps), len(liveStamps))
	}
	for i := 1; i < len(repairStamps); i++ {
		if !repairStamps[i].After(repairStamps[i-1]) {
			t.Fatalf("repair created_at not strictly increasing at %d: %v after %v", i, repairStamps[i], repairStamps[i-1])
		}
	}
	if !repairStamps[len(repairStamps)-1].Before(liveStamps[0]) {
		t.Fatalf("concurrent live chunk created_at %v sorts before repair chunk %v; repair would apply after live", liveStamps[0], repairStamps[len(repairStamps)-1])
	}

	// Timestamp order alone is a simulated fold; run the repaired manifest
	// through the real SQLite importer and check the persisted title. The live
	// chunk for obs-204 must apply after the repair chunk carrying "Title 204",
	// so the stored title stays the live one (thread 4950213169).
	slices.SortFunc(chunks, func(a, b backfillOrderChunk) int {
		if !a.stamp.Equal(b.stamp) {
			if a.stamp.Before(b.stamp) {
				return -1
			}
			return 1
		}
		return strings.Compare(chunkIDFromPayload(a.payload), chunkIDFromPayload(b.payload))
	})
	transport := newCaptureTransport()
	transport.manifest = &engramsync.Manifest{Version: 2, Chunks: make([]engramsync.ChunkEntry, 0, len(chunks))}
	for _, chunk := range chunks {
		id := chunkIDFromPayload(chunk.payload)
		transport.manifest.Chunks = append(transport.manifest.Chunks, engramsync.ChunkEntry{
			ID: id, CreatedBy: chunk.createdBy, CreatedAt: chunk.stamp.UTC().Format(time.RFC3339Nano),
		})
		transport.chunks[id] = chunk.payload
	}
	local := newPropagationTestStore(t)
	if err := local.EnrollProject(project); err != nil {
		t.Fatalf("enroll project: %v", err)
	}
	if _, err := engramsync.NewCloudWithTransport(local, transport, project).Import(); err != nil {
		t.Fatalf("import repaired manifest through SQLite: %v", err)
	}
	first, err := local.GetObservationBySyncID("obs-000")
	if err != nil {
		t.Fatalf("stored repair observation lookup: %v", err)
	}
	if first.Title != "Title 000" {
		t.Fatalf("stored repair observation title = %q, want %q (repair chunks must be imported)", first.Title, "Title 000")
	}
	live, err := local.GetObservationBySyncID("obs-204")
	if err != nil {
		t.Fatalf("stored concurrent observation lookup: %v", err)
	}
	if live.Title != "Live title" {
		t.Fatalf("stored concurrent observation title = %q, want live title %q; repair chunk overwrote the concurrent live write", live.Title, "Live title")
	}
}

func TestBackfillMutationChunksStalePlanDoesNotOverwriteLiveTitle(t *testing.T) {
	const project = "proj-backfill-stale-plan"
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	state := newBackfillOrderDriver(start)
	state.disableClockRendezvous = true
	state.pauseFirstBegin()
	t.Cleanup(state.releaseFirstBegin)
	// Materialized parent session (already present in a chunk, as in the
	// reverse-history importer test) so the real SQLite importer below can
	// apply the live observation instead of deferring it for a missing parent.
	sessionPayload := `{"id":"sess-1","directory":"/work","started_at":"2026-05-04T01:45:00Z"}`
	sessionEntry := MutationEntry{Project: project, Entity: store.SyncEntitySession, EntityKey: "sess-1", Op: store.SyncOpUpsert, Payload: json.RawMessage(sessionPayload)}
	existingPayload, _, err := materializedMutationBatchChunk([]MutationEntry{sessionEntry})
	if err != nil {
		t.Fatalf("materialize existing session chunk: %v", err)
	}
	state.maxByProject[project] = start
	state.chunks = append(state.chunks, backfillOrderChunk{project: project, createdBy: "live-writer", stamp: start, payload: existingPayload})
	state.entries = append(state.entries, []driver.Value{project, store.SyncEntitySession, "sess-1", store.SyncOpUpsert, sessionPayload})
	oldPayload := `{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Old title","content":"Old content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`
	state.entries = append(state.entries, []driver.Value{project, store.SyncEntityObservation, "obs-1", store.SyncOpUpsert, oldPayload})
	db := sql.OpenDB(state)
	t.Cleanup(func() { _ = db.Close() })
	cs := &CloudStore{db: db}

	type repairResult struct {
		report MutationChunkBackfillReport
		err    error
	}
	repairDone := make(chan repairResult, 1)
	repairCtx, cancelRepair := context.WithCancel(context.Background())
	t.Cleanup(cancelRepair)
	go func() {
		report, err := cs.BackfillMutationChunks(repairCtx, project, true)
		repairDone <- repairResult{report: report, err: err}
	}()

	select {
	case <-state.pauseBeginStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for repair plan to reach transaction begin")
	}

	livePayload := json.RawMessage(`{"sync_id":"obs-1","session_id":"sess-1","type":"decision","title":"Live title","content":"Live content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)
	if _, err := cs.InsertMutationBatch(context.Background(), []MutationEntry{{
		Project: project, Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert,
		Payload: livePayload, CreatedBy: "live-writer",
	}}); err != nil {
		t.Fatalf("InsertMutationBatch live writer: %v", err)
	}
	state.releaseFirstBegin()

	res := <-repairDone
	if res.err == nil {
		t.Fatalf("expected stale repair plan to stop, got report %+v", res.report)
	}
	if !errors.Is(res.err, ErrMutationChunkBackfillStalePlan) {
		t.Fatalf("stale repair plan error = %v, want wrapped %v", res.err, ErrMutationChunkBackfillStalePlan)
	}
	if res.report.ChunksInserted != 0 {
		t.Fatalf("stale repair plan inserted %d chunks, want 0", res.report.ChunksInserted)
	}

	retryReport, err := cs.BackfillMutationChunks(context.Background(), project, true)
	if err != nil {
		t.Fatalf("retry BackfillMutationChunks: %v", err)
	}
	if retryReport.ChunksPlanned != 0 || retryReport.ChunksInserted != 0 {
		t.Fatalf("retry planned/inserted %d/%d chunks for a superseded mutation, want 0/0", retryReport.ChunksPlanned, retryReport.ChunksInserted)
	}

	state.mu.Lock()
	chunks := append([]backfillOrderChunk(nil), state.chunks...)
	state.mu.Unlock()
	for _, chunk := range chunks {
		if chunk.createdBy == "mutation-backfill" {
			t.Fatalf("repair published a stale chunk at %v", chunk.stamp)
		}
	}
	slices.SortFunc(chunks, func(a, b backfillOrderChunk) int {
		if !a.stamp.Equal(b.stamp) {
			if a.stamp.Before(b.stamp) {
				return -1
			}
			return 1
		}
		return strings.Compare(chunkIDFromPayload(a.payload), chunkIDFromPayload(b.payload))
	})
	// Timestamps and the stale-plan assertions above are not enough: run the
	// same manifest through the real SQLite importer and check the persisted
	// title, so a stale repair chunk applying after the live chunk would be
	// caught in stored state (thread 4950213169, planning-window case).
	transport := newCaptureTransport()
	transport.manifest = &engramsync.Manifest{Version: 2, Chunks: make([]engramsync.ChunkEntry, 0, len(chunks))}
	for _, chunk := range chunks {
		id := chunkIDFromPayload(chunk.payload)
		transport.manifest.Chunks = append(transport.manifest.Chunks, engramsync.ChunkEntry{
			ID: id, CreatedBy: chunk.createdBy, CreatedAt: chunk.stamp.UTC().Format(time.RFC3339Nano),
		})
		transport.chunks[id] = chunk.payload
	}
	local := newPropagationTestStore(t)
	if err := local.EnrollProject(project); err != nil {
		t.Fatalf("enroll project: %v", err)
	}
	if _, err := engramsync.NewCloudWithTransport(local, transport, project).Import(); err != nil {
		t.Fatalf("import repaired manifest through SQLite: %v", err)
	}
	stored, err := local.GetObservationBySyncID("obs-1")
	if err != nil {
		t.Fatalf("stored observation lookup: %v", err)
	}
	if stored.Title != "Live title" {
		t.Fatalf("stored observation title = %q, want live title %q; stale repair plan overwrote the concurrent live write", stored.Title, "Live title")
	}
}

type backfillOrderChunk struct {
	project   string
	createdBy string
	stamp     time.Time
	payload   []byte
}

type backfillOrderTx struct {
	state        *backfillOrderDriver
	conn         *backfillOrderConn
	now          time.Time
	lockProjects []string
	committed    bool
	rolledBack   bool
}

type backfillOrderDriver struct {
	mu   sync.Mutex
	cond *sync.Cond

	entries [][]driver.Value

	logicalNow   time.Time
	chunks       []backfillOrderChunk
	maxByProject map[string]time.Time
	locks        map[string]*backfillOrderTx
	seq          int64

	waitsStarted  chan struct{}
	waitsOnce     sync.Once
	clockRead     chan struct{}
	proceedRepair chan struct{}
	clockSignaled bool
	liveInserted  chan struct{}
	liveOnce      sync.Once

	disableClockRendezvous bool
	pauseBeginStarted      chan struct{}
	pauseBeginProceed      chan struct{}
	pauseBeginClaimed      bool
	proceedBeginOnce       sync.Once
	txIsolations           []driver.IsolationLevel
}

func newBackfillOrderDriver(start time.Time) *backfillOrderDriver {
	d := &backfillOrderDriver{
		logicalNow:    start,
		maxByProject:  make(map[string]time.Time),
		locks:         make(map[string]*backfillOrderTx),
		waitsStarted:  make(chan struct{}),
		clockRead:     make(chan struct{}),
		proceedRepair: make(chan struct{}),
		liveInserted:  make(chan struct{}),
	}
	d.cond = sync.NewCond(&d.mu)
	return d
}

func (d *backfillOrderDriver) pauseFirstBegin() {
	d.pauseBeginStarted = make(chan struct{})
	d.pauseBeginProceed = make(chan struct{})
}

func (d *backfillOrderDriver) releaseFirstBegin() {
	d.proceedBeginOnce.Do(func() {
		if d.pauseBeginProceed != nil {
			close(d.pauseBeginProceed)
		}
	})
}

func (d *backfillOrderDriver) Open(string) (driver.Conn, error) {
	return &backfillOrderConn{state: d}, nil
}
func (d *backfillOrderDriver) Connect(context.Context) (driver.Conn, error) {
	return d.Open("")
}
func (d *backfillOrderDriver) Driver() driver.Driver { return d }

type backfillOrderConn struct {
	state *backfillOrderDriver
	tx    *backfillOrderTx
}

func (c *backfillOrderConn) Prepare(string) (driver.Stmt, error) {
	return nil, driver.ErrSkip
}
func (c *backfillOrderConn) Close() error { return nil }
func driverValueString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return fmt.Sprint(typed)
	}
}
func (c *backfillOrderConn) Begin() (driver.Tx, error) {
	d := c.state
	d.mu.Lock()
	txNow := d.logicalNow
	d.logicalNow = d.logicalNow.Add(mutationBackfillCreatedAtStep)
	tx := &backfillOrderTx{state: d, conn: c, now: txNow}
	shouldPause := d.pauseBeginStarted != nil && !d.pauseBeginClaimed
	if shouldPause {
		d.pauseBeginClaimed = true
	}
	d.mu.Unlock()
	c.tx = tx
	if shouldPause {
		close(d.pauseBeginStarted)
		<-d.pauseBeginProceed
	}
	return tx, nil
}
func (c *backfillOrderConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.txIsolations = append(c.state.txIsolations, opts.Isolation)
	c.state.mu.Unlock()
	return c.Begin()
}
func (c *backfillOrderConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	d := c.state
	switch {
	case strings.Contains(query, "SELECT NOW()"):
		if c.tx == nil {
			return nil, fmt.Errorf("database clock query outside transaction: %s", query)
		}
		d.mu.Lock()
		now := c.tx.now
		first := !d.clockSignaled
		if first {
			d.clockSignaled = true
		}
		d.mu.Unlock()
		if first && !d.disableClockRendezvous {
			close(d.clockRead)
			select {
			case <-d.proceedRepair:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &backfillStampRows{columns: []string{"now"}, values: [][]driver.Value{{now}}}, nil
	case strings.Contains(query, "SELECT COUNT(*), MAX(created_at) FROM cloud_chunks"):
		project, _ := args[0].Value.(string)
		d.mu.Lock()
		var count int64
		var maxAt time.Time
		found := false
		for _, chunk := range d.chunks {
			if chunk.project != project {
				continue
			}
			count++
			if !found || chunk.stamp.After(maxAt) {
				maxAt, found = chunk.stamp, true
			}
		}
		d.mu.Unlock()
		var value any
		if found {
			value = maxAt
		}
		return &backfillStampRows{columns: []string{"count", "max"}, values: [][]driver.Value{{count, value}}}, nil
	case strings.Contains(query, "SELECT MAX(created_at) FROM cloud_chunks"):
		project, _ := args[0].Value.(string)
		d.mu.Lock()
		maxAt, ok := d.maxByProject[project]
		d.mu.Unlock()
		var value any
		if ok {
			value = maxAt
		}
		return &backfillStampRows{columns: []string{"max"}, values: [][]driver.Value{{value}}}, nil
	case strings.Contains(query, "INSERT INTO cloud_mutations"):
		d.mu.Lock()
		d.seq++
		seq := d.seq
		if len(args) >= 5 {
			d.entries = append(d.entries, []driver.Value{
				driverValueString(args[0].Value), driverValueString(args[1].Value), driverValueString(args[2].Value),
				driverValueString(args[3].Value), driverValueString(args[4].Value),
			})
		}
		d.mu.Unlock()
		return &backfillStampRows{columns: []string{"seq"}, values: [][]driver.Value{{seq}}}, nil
	case strings.Contains(query, "SELECT payload FROM cloud_chunks WHERE project_name"):
		project, _ := args[0].Value.(string)
		d.mu.Lock()
		values := make([][]driver.Value, 0)
		for _, chunk := range d.chunks {
			if chunk.project != project || len(chunk.payload) == 0 {
				continue
			}
			values = append(values, []driver.Value{chunk.payload})
		}
		d.mu.Unlock()
		return &backfillStampRows{columns: []string{"payload"}, values: values}, nil
	case strings.Contains(query, "FROM cloud_mutations"):
		d.mu.Lock()
		if !strings.Contains(query, "SELECT seq,") {
			entries := make([][]driver.Value, len(c.state.entries))
			copy(entries, c.state.entries)
			d.mu.Unlock()
			return &backfillStampRows{
				columns: []string{"project", "entity", "entity_key", "op", "payload"},
				values:  entries,
			}, nil
		}
		values := make([][]driver.Value, 0, len(c.state.entries))
		for i, entry := range c.state.entries {
			row := make([]driver.Value, 0, len(entry)+1)
			row = append(row, int64(i+1))
			row = append(row, entry...)
			values = append(values, row)
		}
		d.mu.Unlock()
		return &backfillStampRows{
			columns: []string{"seq", "project", "entity", "entity_key", "op", "payload"},
			values:  values,
		}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}
func (c *backfillOrderConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	d := c.state
	switch {
	case strings.Contains(query, "pg_advisory_xact_lock"):
		if c.tx == nil {
			return nil, fmt.Errorf("advisory lock outside transaction: %s", query)
		}
		project := ""
		if len(args) > 0 {
			if value, ok := args[0].Value.(string); ok {
				project = value
			}
		}
		d.mu.Lock()
		for d.locks[project] != nil && d.locks[project] != c.tx {
			d.waitsOnce.Do(func() { close(d.waitsStarted) })
			d.cond.Wait()
		}
		d.locks[project] = c.tx
		c.tx.lockProjects = append(c.tx.lockProjects, project)
		d.mu.Unlock()
		return driver.RowsAffected(0), nil
	case strings.Contains(query, "INSERT INTO cloud_chunks"):
		project, _ := args[0].Value.(string)
		createdBy := ""
		if len(args) > 2 {
			createdBy, _ = args[2].Value.(string)
		}
		var stamp time.Time
		hasExplicit := false
		var payload []byte
		for _, arg := range args {
			if ts, ok := arg.Value.(time.Time); ok {
				stamp = ts
				hasExplicit = true
			}
			if data, ok := arg.Value.([]byte); ok && len(payload) == 0 {
				payload = append([]byte(nil), data...)
			}
		}
		d.mu.Lock()
		if !hasExplicit {
			if c.tx != nil {
				stamp = c.tx.now
			} else {
				stamp = d.logicalNow
			}
		}
		if current, ok := d.maxByProject[project]; !ok || stamp.After(current) {
			d.maxByProject[project] = stamp
		}
		d.chunks = append(d.chunks, backfillOrderChunk{project: project, createdBy: createdBy, stamp: stamp, payload: payload})
		d.mu.Unlock()
		if createdBy != "mutation-backfill" {
			d.liveOnce.Do(func() { close(d.liveInserted) })
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(query, "INSERT INTO cloud_project_sessions"):
		return driver.RowsAffected(1), nil
	default:
		return nil, fmt.Errorf("unexpected exec: %s", query)
	}
}

func (tx *backfillOrderTx) releaseLocksLocked() {
	for _, project := range tx.lockProjects {
		if tx.state.locks[project] == tx {
			delete(tx.state.locks, project)
		}
	}
	tx.lockProjects = nil
	tx.state.cond.Broadcast()
}
func (tx *backfillOrderTx) Commit() error {
	d := tx.state
	d.mu.Lock()
	tx.committed = true
	tx.releaseLocksLocked()
	d.mu.Unlock()
	return nil
}
func (tx *backfillOrderTx) Rollback() error {
	d := tx.state
	d.mu.Lock()
	tx.rolledBack = true
	tx.releaseLocksLocked()
	d.mu.Unlock()
	return nil
}

type backfillStampRows struct {
	columns []string
	values  [][]driver.Value
}

func (r *backfillStampRows) Columns() []string { return r.columns }
func (r *backfillStampRows) Close() error      { return nil }
func (r *backfillStampRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}

// Postgres-level pin for #2506 (skips without CLOUDSTORE_TEST_DSN): stored
// backfill chunks must carry distinct created_at values and read back in
// mutation order under the manifest ordering (created_at, chunk_id).
func TestBackfillMutationChunksCreatedAtDistinctAndOrdered(t *testing.T) {
	cs := openTestCloudStore(t)
	ctx := context.Background()
	project := uniqueCloudstoreTestProject("mutation-backfill-created-at")
	cleanupCloudstoreProject(t, cs, project)

	for i := 0; i < 101; i++ {
		syncID := fmt.Sprintf("obs-%03d", i)
		payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"sess-1","type":"decision","title":"Title %03d","content":"Content","scope":"project","created_at":"2026-05-04T01:49:52Z"}`, syncID, i)
		insertLegacyCloudMutation(t, cs, project, store.SyncEntityObservation, syncID, store.SyncOpUpsert, payload)
	}

	report, err := cs.BackfillMutationChunks(ctx, project, true)
	if err != nil {
		t.Fatalf("BackfillMutationChunks: %v", err)
	}
	if report.ChunksPlanned != 2 || report.ChunksInserted != 2 {
		t.Fatalf("expected 2 planned/inserted backfill chunks, got %+v", report)
	}
	var total, distinct int
	if err := cs.db.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT created_at) FROM cloud_chunks WHERE project_name = $1`, project).Scan(&total, &distinct); err != nil {
		t.Fatalf("count backfill created_at: %v", err)
	}
	if total != 2 || distinct != 2 {
		t.Fatalf("backfill chunks share created_at: total=%d distinct=%d, want 2/2", total, distinct)
	}
	chunks := readCloudChunksForProject(t, cs, project)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 backfill chunks, got %d", len(chunks))
	}
	wantFirst := []string{"obs-000", "obs-100"}
	for i, raw := range chunks {
		var chunk engramsync.ChunkData
		if err := json.Unmarshal(raw, &chunk); err != nil {
			t.Fatalf("decode backfill chunk %d: %v", i, err)
		}
		if len(chunk.Observations) == 0 || chunk.Observations[0].SyncID != wantFirst[i] {
			t.Fatalf("chunk %d in manifest order starts with %+v, want first observation %q", i, chunk.Observations, wantFirst[i])
		}
	}
}

func TestBackfillMutationChunksSkipsInvalidLegacyMutationPayloads(t *testing.T) {
	cs := openTestCloudStore(t)
	ctx := context.Background()
	project := uniqueCloudstoreTestProject("mutation-backfill-invalid")
	cleanupCloudstoreProject(t, cs, project)

	insertLegacyCloudMutation(t, cs, project, store.SyncEntitySession, "manual-save-engram", store.SyncOpUpsert, `{"id":"manual-save-engram"}`)
	insertLegacyCloudMutation(t, cs, project, store.SyncEntityObservation, "obs-valid", store.SyncOpUpsert, `{"sync_id":"obs-valid","session_id":"sess-valid","type":"decision","title":"Valid observation","content":"materialize this one","scope":"project","created_at":"2026-05-04T01:49:52Z"}`)

	report, err := cs.BackfillMutationChunks(ctx, project, true)
	if err != nil {
		t.Fatalf("BackfillMutationChunks must skip invalid legacy payloads instead of failing: %v", err)
	}
	if !report.Applied || report.CandidateMutations != 2 || report.InvalidMutations != 1 || report.ChunksPlanned != 1 || report.ChunksInserted != 1 {
		t.Fatalf("unexpected report for invalid legacy payload skip: %+v", report)
	}
	chunks := readCloudChunksForProject(t, cs, project)
	if len(chunks) != 1 {
		t.Fatalf("expected valid mutation to still materialize into one chunk, got %d", len(chunks))
	}
	var chunk engramsync.ChunkData
	if err := json.Unmarshal(chunks[0], &chunk); err != nil {
		t.Fatalf("decode repair chunk: %v", err)
	}
	if len(chunk.Sessions) != 0 {
		t.Fatalf("invalid legacy session without directory must not be materialized, got %+v", chunk.Sessions)
	}
	if len(chunk.Observations) != 1 || chunk.Observations[0].SyncID != "obs-valid" {
		t.Fatalf("expected valid observation to materialize, got %+v", chunk.Observations)
	}
}

func uniqueCloudstoreTestProject(prefix string) string {
	return prefix + "-" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "-")
}

func cleanupCloudstoreProject(t *testing.T, cs *CloudStore, project string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = cs.db.ExecContext(context.Background(), `DELETE FROM cloud_chunks WHERE project_name = $1`, project)
		_, _ = cs.db.ExecContext(context.Background(), `DELETE FROM cloud_mutations WHERE project = $1`, project)
		_, _ = cs.db.ExecContext(context.Background(), `DELETE FROM cloud_project_sessions WHERE project_name = $1`, project)
	})
}

func insertLegacyCloudMutation(t *testing.T, cs *CloudStore, project, entity, entityKey, op, payload string) {
	t.Helper()
	_, err := cs.db.ExecContext(context.Background(), `
		INSERT INTO cloud_mutations (project, entity, entity_key, op, payload)
		VALUES ($1, $2, $3, $4, $5)`, project, entity, entityKey, op, []byte(payload))
	if err != nil {
		t.Fatalf("insert legacy cloud mutation %s/%s: %v", entity, entityKey, err)
	}
}

func countCloudChunksForProject(t *testing.T, cs *CloudStore, project string) int {
	t.Helper()
	var count int
	if err := cs.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM cloud_chunks WHERE project_name = $1`, project).Scan(&count); err != nil {
		t.Fatalf("count cloud chunks: %v", err)
	}
	return count
}

func readCloudChunksForProject(t *testing.T, cs *CloudStore, project string) [][]byte {
	t.Helper()
	rows, err := cs.db.QueryContext(context.Background(), `SELECT payload FROM cloud_chunks WHERE project_name = $1 ORDER BY created_at ASC, chunk_id ASC`, project)
	if err != nil {
		t.Fatalf("query cloud chunks: %v", err)
	}
	defer rows.Close()
	var chunks [][]byte
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			t.Fatalf("scan cloud chunk: %v", err)
		}
		chunks = append(chunks, payload)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate cloud chunks: %v", err)
	}
	return chunks
}

func parseMustChunk(t *testing.T, payload []byte) engramsync.ChunkData {
	t.Helper()
	chunk, err := parseChunkData(payload)
	if err != nil {
		t.Fatalf("parse chunk data: %v", err)
	}
	return chunk
}

func TestBuildDashboardReadModelSupportsParityQueries(t *testing.T) {
	chunks := []dashboardChunkRow{
		{
			project:   "proj-a",
			createdBy: "alan@example.com",
			parsed: parseMustChunk(t, []byte(`{
				"sessions":[{"id":"s-1","project":"proj-a","started_at":"2026-04-21T08:00:00Z"}],
				"observations":[{"sync_id":"obs-1","session_id":"s-1","project":"proj-a","type":"decision","title":"Decision A","created_at":"2026-04-21T08:10:00Z"}],
				"prompts":[{"sync_id":"prompt-1","session_id":"s-1","project":"proj-a","content":"Prompt A","created_at":"2026-04-21T08:20:00Z"}]
			}`)),
		},
		{
			project:   "proj-a",
			createdBy: "sofia@example.com",
			parsed: parseMustChunk(t, []byte(`{
				"sessions":[{"id":"s-2","project":"proj-a","started_at":"2026-04-22T08:00:00Z"}],
				"observations":[{"sync_id":"obs-2","session_id":"s-2","project":"proj-a","type":"note","title":"Note B","created_at":"2026-04-22T08:10:00Z"}]
			}`)),
		},
		{
			project:   "proj-b",
			createdBy: "alan@example.com",
			parsed: parseMustChunk(t, []byte(`{
				"sessions":[{"id":"s-3","project":"proj-b","started_at":"2026-04-23T08:00:00Z"}],
				"observations":[{"sync_id":"obs-3","session_id":"s-3","project":"proj-b","type":"decision","title":"Decision C","created_at":"2026-04-23T08:10:00Z"}],
				"prompts":[{"sync_id":"prompt-3","session_id":"s-3","project":"proj-b","content":"Prompt C","created_at":"2026-04-23T08:20:00Z"}]
			}`)),
		},
	}

	model, err := buildDashboardReadModel(chunks)
	if err != nil {
		t.Fatalf("build dashboard read model: %v", err)
	}

	if len(model.projects) != 2 {
		t.Fatalf("expected project metrics for two projects, got %d", len(model.projects))
	}
	if model.admin.Projects != 2 {
		t.Fatalf("expected admin project count=2, got %+v", model.admin)
	}

	projDetail, ok := model.projectDetails["proj-a"]
	if !ok {
		t.Fatalf("expected project detail for proj-a")
	}
	if projDetail.Stats.Sessions != 2 || projDetail.Stats.Observations != 2 {
		t.Fatalf("expected project detail metrics to be queryable, got %+v", projDetail.Stats)
	}

	filteredObservations := model.filterObservations("proj-a", "Decision")
	if len(filteredObservations) != 1 || filteredObservations[0].Title != "Decision A" {
		t.Fatalf("expected queryable browser observations filter, got %+v", filteredObservations)
	}

	contributors := model.listContributors("")
	if len(contributors) != 2 {
		t.Fatalf("expected contributor rows from chunk history backfill, got %d", len(contributors))
	}
}

func TestBuildDashboardReadModelReplaysMutationsInOrder(t *testing.T) {
	chunks := []dashboardChunkRow{
		{
			project:   "proj-replay",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 23, 10, 0, 0, 0, time.UTC),
			parsed: parseMustChunk(t, []byte(`{
				"mutations":[
					{"entity":"observation","entity_key":"obs-1","op":"delete","payload":"{\"sync_id\":\"obs-1\",\"session_id\":\"s-1\",\"deleted\":true,\"hard_delete\":true}"},
					{"entity":"prompt","entity_key":"prompt-2","op":"upsert","payload":"{\"sync_id\":\"prompt-2\",\"session_id\":\"s-1\",\"project\":\"proj-replay\",\"content\":\"Prompt persisted\",\"created_at\":\"2026-04-23T09:40:00Z\"}"}
				]
			}`)),
		},
		{
			project:   "proj-replay",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 22, 10, 0, 0, 0, time.UTC),
			parsed: parseMustChunk(t, []byte(`{
				"mutations":[
					{"entity":"session","entity_key":"s-1","op":"upsert","payload":"{\"id\":\"s-1\",\"project\":\"proj-replay\",\"started_at\":\"2026-04-23T09:30:00Z\"}"},
					{"entity":"observation","entity_key":"obs-1","op":"upsert","payload":"{\"sync_id\":\"obs-1\",\"session_id\":\"s-1\",\"project\":\"proj-replay\",\"type\":\"decision\",\"title\":\"Decision final\",\"created_at\":\"2026-04-23T09:31:00Z\"}"},
					{"entity":"prompt","entity_key":"prompt-1","op":"delete","payload":"{\"sync_id\":\"prompt-1\",\"session_id\":\"s-1\",\"deleted\":true,\"hard_delete\":true}"}
				]
			}`)),
		},
		{
			project:   "proj-replay",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 21, 10, 0, 0, 0, time.UTC),
			parsed: parseMustChunk(t, []byte(`{
				"sessions":[{"id":"s-1","project":"proj-replay","started_at":"2026-04-23T09:00:00Z"}],
				"observations":[{"sync_id":"obs-1","session_id":"s-1","project":"proj-replay","type":"decision","title":"Decision draft","created_at":"2026-04-23T09:10:00Z"}],
				"prompts":[{"sync_id":"prompt-1","session_id":"s-1","project":"proj-replay","content":"Prompt removed","created_at":"2026-04-23T09:20:00Z"}]
			}`)),
		},
	}

	model, err := buildDashboardReadModel(chunks)
	if err != nil {
		t.Fatalf("build dashboard read model: %v", err)
	}

	detail := model.projectDetails["proj-replay"]
	if detail.Stats.Chunks != 3 {
		t.Fatalf("expected 3 chunks counted for project history, got %d", detail.Stats.Chunks)
	}
	if detail.Stats.Sessions != 1 {
		t.Fatalf("expected final replayed session count=1, got %d", detail.Stats.Sessions)
	}
	if detail.Stats.Observations != 0 {
		t.Fatalf("expected replayed observation delete to remove obs-1, got %d", detail.Stats.Observations)
	}
	if detail.Stats.Prompts != 1 {
		t.Fatalf("expected delete-only + upsert replay to keep one prompt, got %d", detail.Stats.Prompts)
	}
	if len(detail.Sessions) != 1 || detail.Sessions[0].StartedAt != "2026-04-23T09:30:00Z" {
		t.Fatalf("expected repeated session upsert to keep newest value, got %+v", detail.Sessions)
	}
	if len(detail.Observations) != 0 {
		t.Fatalf("expected no observations after delete-only chunk, got %+v", detail.Observations)
	}
	if len(detail.Prompts) != 1 || detail.Prompts[0].Content != "Prompt persisted" {
		t.Fatalf("expected prompt-2 to remain after replay, got %+v", detail.Prompts)
	}

	if got := model.filterObservations("proj-replay", ""); len(got) != 0 {
		t.Fatalf("expected browser observations to reflect replay deletes, got %+v", got)
	}
	if got := model.filterPrompts("proj-replay", "persisted"); len(got) != 1 || got[0].Content != "Prompt persisted" {
		t.Fatalf("expected browser prompts query to use replayed current state, got %+v", got)
	}
}

func TestBuildDashboardReadModelProjectDetailContributorChunksAreProjectScoped(t *testing.T) {
	chunks := []dashboardChunkRow{
		{
			project:   "proj-a",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 21, 8, 0, 0, 0, time.UTC),
			parsed:    engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntitySession, EntityKey: "s-a1", Op: store.SyncOpUpsert, Payload: `{"id":"s-a1","project":"proj-a","started_at":"2026-04-21T08:00:00Z"}`}}},
		},
		{
			project:   "proj-a",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 21, 9, 0, 0, 0, time.UTC),
			parsed:    engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: "obs-a", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-a","session_id":"s-a1","project":"proj-a","type":"decision","title":"A","created_at":"2026-04-21T09:00:00Z"}`}}},
		},
		{
			project:   "proj-b",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 22, 8, 0, 0, 0, time.UTC),
			parsed:    engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntitySession, EntityKey: "s-b1", Op: store.SyncOpUpsert, Payload: `{"id":"s-b1","project":"proj-b","started_at":"2026-04-22T08:00:00Z"}`}}},
		},
	}

	model, err := buildDashboardReadModel(chunks)
	if err != nil {
		t.Fatalf("build dashboard read model: %v", err)
	}
	detail, ok := model.projectDetails["proj-a"]
	if !ok {
		t.Fatalf("expected detail for proj-a")
	}
	if len(detail.Contributors) != 1 {
		t.Fatalf("expected one contributor for proj-a, got %+v", detail.Contributors)
	}
	if detail.Contributors[0].Chunks != 2 {
		t.Fatalf("expected contributor chunk count scoped to proj-a=2, got %+v", detail.Contributors[0])
	}

	contributors := model.listContributors("alan")
	if len(contributors) != 1 || contributors[0].Chunks != 3 {
		t.Fatalf("expected global contributor list to keep global chunk count=3, got %+v", contributors)
	}
}

func TestBuildDashboardReadModelUsesStableChunkIDOrderForEqualTimestamps(t *testing.T) {
	timestamp := time.Date(2026, 4, 23, 10, 0, 0, 0, time.UTC)
	base := []dashboardChunkRow{
		{
			chunkID:   "b-chunk",
			project:   "proj-stable",
			createdBy: "alan@example.com",
			createdAt: timestamp,
			parsed:    engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-1","session_id":"s-1","project":"proj-stable","type":"decision","title":"newer","created_at":"2026-04-23T10:00:00Z"}`}}},
		},
		{
			chunkID:   "a-chunk",
			project:   "proj-stable",
			createdBy: "alan@example.com",
			createdAt: timestamp,
			parsed:    engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: `{"sync_id":"obs-1","session_id":"s-1","project":"proj-stable","type":"decision","title":"older","created_at":"2026-04-23T09:59:00Z"}`}}},
		},
	}

	model, err := buildDashboardReadModel(base)
	if err != nil {
		t.Fatalf("build dashboard read model: %v", err)
	}
	rows := model.filterObservations("proj-stable", "")
	if len(rows) != 1 || rows[0].Title != "newer" {
		t.Fatalf("expected deterministic replay winner from chunk-id ordering, got %+v", rows)
	}

	reversed := []dashboardChunkRow{base[1], base[0]}
	modelReversed, err := buildDashboardReadModel(reversed)
	if err != nil {
		t.Fatalf("build dashboard read model reversed: %v", err)
	}
	rowsReversed := modelReversed.filterObservations("proj-stable", "")
	if len(rowsReversed) != 1 || rowsReversed[0].Title != "newer" {
		t.Fatalf("expected stable replay regardless input order, got %+v", rowsReversed)
	}
}

func TestBuildDashboardReadModelRemovesSessionOnUpsertTombstone(t *testing.T) {
	chunks := []dashboardChunkRow{
		{
			project:   "proj-tombstone",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 25, 9, 0, 0, 0, time.UTC),
			parsed: engramsync.ChunkData{Mutations: []store.SyncMutation{{
				Entity:    store.SyncEntitySession,
				EntityKey: "s-tomb",
				Op:        store.SyncOpUpsert,
				Payload:   `{"id":"s-tomb","project":"proj-tombstone","started_at":"2026-04-25T09:00:00Z"}`,
			}}},
		},
		{
			project:   "proj-tombstone",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 25, 10, 0, 0, 0, time.UTC),
			parsed: engramsync.ChunkData{Mutations: []store.SyncMutation{{
				Entity:    store.SyncEntitySession,
				EntityKey: "s-tomb",
				Op:        store.SyncOpUpsert,
				Payload:   `{"id":"s-tomb","project":"proj-tombstone","deleted_at":"2026-04-25T10:00:00Z"}`,
			}}},
		},
	}

	model, err := buildDashboardReadModel(chunks)
	if err != nil {
		t.Fatalf("build dashboard read model: %v", err)
	}

	detail := model.projectDetails["proj-tombstone"]
	if len(detail.Sessions) != 0 {
		t.Fatalf("expected upsert tombstone to remove session from detail list, got %+v", detail.Sessions)
	}
	if detail.Stats.Sessions != 0 {
		t.Fatalf("expected upsert tombstone to remove session from stats, got %d", detail.Stats.Sessions)
	}
	if got := model.filterSessions("proj-tombstone", ""); len(got) != 0 {
		t.Fatalf("expected browser sessions to omit tombstoned session, got %+v", got)
	}
}

func TestBuildDashboardReadModelFailsOnMalformedMutationPayload(t *testing.T) {
	_, err := buildDashboardReadModel([]dashboardChunkRow{{
		chunkID:   "bad-chunk",
		project:   "proj-bad",
		createdBy: "alan@example.com",
		createdAt: time.Date(2026, 4, 23, 10, 0, 0, 0, time.UTC),
		parsed:    engramsync.ChunkData{Mutations: []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: "obs-1", Op: store.SyncOpUpsert, Payload: `{"sync_id":`}}},
	}})
	if err == nil {
		t.Fatal("expected malformed mutation payload to fail read-model replay")
	}
	if !strings.Contains(err.Error(), "invalid dashboard mutation payload") {
		t.Fatalf("expected malformed payload error context, got %v", err)
	}
}

func TestDashboardReadModelScopedFiltersAllowlistAcrossSurfaces(t *testing.T) {
	model, err := buildDashboardReadModel([]dashboardChunkRow{
		{
			chunkID:   "a1",
			project:   "proj-a",
			createdBy: "alan@example.com",
			createdAt: time.Date(2026, 4, 21, 8, 0, 0, 0, time.UTC),
			parsed:    parseMustChunk(t, []byte(`{"sessions":[{"id":"s-a","project":"proj-a","started_at":"2026-04-21T08:00:00Z"}]}`)),
		},
		{
			chunkID:   "b1",
			project:   "proj-b",
			createdBy: "sofia@example.com",
			createdAt: time.Date(2026, 4, 22, 8, 0, 0, 0, time.UTC),
			parsed:    parseMustChunk(t, []byte(`{"sessions":[{"id":"s-b","project":"proj-b","started_at":"2026-04-22T08:00:00Z"}],"observations":[{"sync_id":"obs-b","session_id":"s-b","project":"proj-b","type":"decision","title":"B","created_at":"2026-04-22T08:10:00Z"}]}`)),
		},
	})
	if err != nil {
		t.Fatalf("build dashboard read model: %v", err)
	}

	scoped := model.scoped(map[string]struct{}{"proj-a": {}})
	if len(scoped.projects) != 1 || scoped.projects[0].Project != "proj-a" {
		t.Fatalf("expected projects surface scoped to allowlist, got %+v", scoped.projects)
	}
	if _, ok := scoped.projectDetails["proj-b"]; ok {
		t.Fatalf("expected project detail scope to remove proj-b, got %+v", scoped.projectDetails["proj-b"])
	}
	if rows := scoped.filterSessions("", ""); len(rows) != 1 || rows[0].Project != "proj-a" {
		t.Fatalf("expected browser sessions scoped to allowlist, got %+v", rows)
	}
	contributors := scoped.listContributors("")
	if len(contributors) != 1 || contributors[0].CreatedBy != "alan@example.com" {
		t.Fatalf("expected contributors scoped to allowlist projects, got %+v", contributors)
	}
	if scoped.admin.Projects != 1 || scoped.admin.Contributors != 1 || scoped.admin.Chunks != 1 {
		t.Fatalf("expected admin overview scoped to allowlist, got %+v", scoped.admin)
	}
}

func TestDashboardQuerySurfacesReuseCachedReadModelUntilInvalidated(t *testing.T) {
	loadCalls := 0
	cs := &CloudStore{}
	cs.dashboardReadModelLoad = func(context.Context) (dashboardReadModel, error) {
		loadCalls++
		return dashboardReadModel{
			projects:     []DashboardProjectRow{{Project: "proj-a", Chunks: 1, Sessions: 1, Observations: 1, Prompts: 1}},
			contributors: []DashboardContributorRow{{CreatedBy: "alan@example.com", Chunks: 1, Projects: 1}},
			projectDetails: map[string]DashboardProjectDetail{
				"proj-a": {
					Project:      "proj-a",
					Stats:        DashboardProjectRow{Project: "proj-a", Chunks: 1, Sessions: 1, Observations: 1, Prompts: 1},
					Contributors: []DashboardContributorRow{{CreatedBy: "alan@example.com", Chunks: 1, Projects: 1}},
					Sessions:     []DashboardSessionRow{{Project: "proj-a", SessionID: "s-1", StartedAt: "2026-04-22T10:00:00Z"}},
					Observations: []DashboardObservationRow{{Project: "proj-a", SessionID: "s-1", Type: "decision", Title: "Decision A", CreatedAt: "2026-04-22T10:10:00Z"}},
					Prompts:      []DashboardPromptRow{{Project: "proj-a", SessionID: "s-1", Content: "Prompt A", CreatedAt: "2026-04-22T10:20:00Z"}},
				},
			},
			admin: DashboardAdminOverview{Projects: 1, Contributors: 1, Chunks: 1},
		}, nil
	}

	if rows, err := cs.ListProjects(""); err != nil || len(rows) != 1 {
		t.Fatalf("expected projects from cached model, rows=%+v err=%v", rows, err)
	}
	if rows, err := cs.ListContributors("alan"); err != nil || len(rows) != 1 {
		t.Fatalf("expected contributors from cached model, rows=%+v err=%v", rows, err)
	}
	if detail, err := cs.ProjectDetail("proj-a"); err != nil || detail.Project != "proj-a" {
		t.Fatalf("expected project detail from cached model, detail=%+v err=%v", detail, err)
	}
	if rows, err := cs.ListRecentSessions("proj-a", "", 10); err != nil || len(rows) != 1 {
		t.Fatalf("expected sessions from cached model, rows=%+v err=%v", rows, err)
	}
	if rows, err := cs.ListRecentObservations("proj-a", "", 10); err != nil || len(rows) != 1 {
		t.Fatalf("expected observations from cached model, rows=%+v err=%v", rows, err)
	}
	if rows, err := cs.ListRecentPrompts("proj-a", "", 10); err != nil || len(rows) != 1 {
		t.Fatalf("expected prompts from cached model, rows=%+v err=%v", rows, err)
	}
	if overview, err := cs.AdminOverview(); err != nil || overview.Projects != 1 {
		t.Fatalf("expected admin overview from cached model, overview=%+v err=%v", overview, err)
	}

	if loadCalls != 1 {
		t.Fatalf("expected one read-model load across all dashboard queries, got %d", loadCalls)
	}

	cs.invalidateDashboardReadModel()
	if _, err := cs.ListProjects(""); err != nil {
		t.Fatalf("expected projects query after explicit invalidation, got %v", err)
	}
	if loadCalls != 2 {
		t.Fatalf("expected cache invalidation to force one reload, got %d", loadCalls)
	}
}

func TestSetDashboardAllowedProjectsInvalidatesCachedReadModel(t *testing.T) {
	loadCalls := 0
	cs := &CloudStore{}
	cs.dashboardReadModelLoad = func(context.Context) (dashboardReadModel, error) {
		loadCalls++
		return dashboardReadModel{}, nil
	}

	if _, err := cs.ListProjects(""); err != nil {
		t.Fatalf("expected initial list projects call to succeed, got %v", err)
	}
	if loadCalls != 1 {
		t.Fatalf("expected initial load count=1, got %d", loadCalls)
	}

	cs.SetDashboardAllowedProjects([]string{"proj-a"})
	if _, err := cs.ListProjects(""); err != nil {
		t.Fatalf("expected list projects after allowlist update to succeed, got %v", err)
	}
	if loadCalls != 2 {
		t.Fatalf("expected allowlist update to invalidate read-model cache, got load count %d", loadCalls)
	}
}
