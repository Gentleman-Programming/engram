package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

func mustDefaultConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	return cfg
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}

func enrollTestProject(t *testing.T, s *Store, project string) {
	t.Helper()
	if err := s.EnrollProject(project); err != nil {
		t.Fatalf("enroll %q: %v", project, err)
	}
}

type firstNextBlockingScanner struct {
	rowScanner
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (s *firstNextBlockingScanner) Next() bool {
	next := s.rowScanner.Next()
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return next
}

func TestObservationExpectedProjectGuard(t *testing.T) {
	for _, scope := range []string{"project", "personal", "global"} {
		for _, operation := range []string{"update", "soft-delete", "hard-delete"} {
			t.Run(scope+"/"+operation, func(t *testing.T) {
				s := newTestStore(t)
				if err := s.CreateSession("owner-session", "owner--project", t.TempDir()); err != nil {
					t.Fatal(err)
				}
				enrollTestProject(t, s, "owner-project")
				id, err := s.AddObservation(AddObservationParams{SessionID: "owner-session", Project: "owner-project", Scope: scope, Type: "note", Title: "original", Content: "original"})
				if err != nil {
					t.Fatal(err)
				}
				before, err := s.GetObservation(id)
				if err != nil {
					t.Fatal(err)
				}
				mutationsBefore, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
				if err != nil {
					t.Fatal(err)
				}
				mutate := func(expected string) error {
					if operation == "update" {
						content := "changed"
						_, err := s.UpdateObservationForProject(id, expected, UpdateObservationParams{Content: &content})
						return err
					}
					return s.DeleteObservationForProject(id, expected, operation == "hard-delete")
				}
				for _, tc := range []struct {
					expected string
					want     error
				}{
					{"", ErrExpectedProjectRequired},
					{" \t ", ErrExpectedProjectRequired},
					{"../owner-project", ErrExpectedProjectRequired},
					{"owner\x00project", ErrExpectedProjectRequired},
					{"other-project", ErrObservationProjectMismatch},
				} {
					if err := mutate(tc.expected); !errors.Is(err, tc.want) {
						t.Fatalf("expectation %q: error = %v, want %v", tc.expected, err, tc.want)
					}
					after, err := s.GetObservation(id)
					if err != nil || !reflect.DeepEqual(before, after) {
						t.Fatalf("rejected mutation changed record: %#v, %v", after, err)
					}
					mutationsAfter, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
					if err != nil || !reflect.DeepEqual(mutationsBefore, mutationsAfter) {
						t.Fatalf("rejected mutation changed sync queue: %v", err)
					}
				}
				if err := mutate(" OWNER--PROJECT "); err != nil {
					t.Fatalf("matching normalized owner: %v", err)
				}
				if operation == "update" {
					after, err := s.GetObservation(id)
					if err != nil || after.Content != "changed" || after.RevisionCount != before.RevisionCount+1 || derefString(after.Project) != "owner-project" {
						t.Fatalf("matching update = %#v, %v", after, err)
					}
				} else {
					if _, err := s.GetObservation(id); err == nil {
						t.Fatal("matching deletion left a live observation")
					}
					if operation == "soft-delete" {
						if err := s.DeleteObservationForProject(id, "other-project", true); !errors.Is(err, ErrObservationProjectMismatch) {
							t.Fatalf("hard deletion of tombstoned record bypassed owner: %v", err)
						}
						if err := s.DeleteObservationForProject(id, "owner-project", true); err != nil {
							t.Fatalf("matching hard deletion of tombstoned record: %v", err)
						}
					}
				}
			})
		}
	}
	s := newTestStore(t)
	if _, err := s.UpdateObservationForProject(999, "owner", UpdateObservationParams{}); !errors.Is(err, ErrObservationNotFound) {
		t.Fatalf("missing update error = %v", err)
	}
	for _, hard := range []bool{false, true} {
		if err := s.DeleteObservationForProject(999, "owner", hard); !errors.Is(err, ErrObservationNotFound) {
			t.Fatalf("missing delete error = %v", err)
		}
	}
}

func TestStoreDataDir(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if got := s.DataDir(); got != cfg.DataDir {
		t.Fatalf("data directory = %q, want %q", got, cfg.DataDir)
	}
}

// Characterization: the plan holds withReadTx open. modernc.org/sqlite v1.45.0
// must let ReadOnly override the DSN's immediate mode, so this writer proceeds.
func TestWithReadTxReadOnlyDoesNotReserveWriterLockDuringRepairPlan(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour

	planner, err := New(cfg)
	if err != nil {
		t.Fatalf("open planner store: %v", err)
	}
	t.Cleanup(func() { _ = planner.Close() })
	writer, err := New(cfg)
	if err != nil {
		t.Fatalf("open writer store: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	if _, err := writer.DB().Exec("PRAGMA busy_timeout = 0"); err != nil {
		t.Fatalf("disable writer busy timeout: %v", err)
	}
	oldBackoffs := sqliteWriteRetryBackoffs
	sqliteWriteRetryBackoffs = nil
	t.Cleanup(func() { sqliteWriteRetryBackoffs = oldBackoffs })

	originalQueryIt := planner.hooks.queryIt
	plannerEnteredQuery := make(chan struct{})
	releasePlanner := make(chan struct{})
	var releasePlannerOnce sync.Once
	release := func() { releasePlannerOnce.Do(func() { close(releasePlanner) }) }
	t.Cleanup(release)
	planner.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
		rows, err := originalQueryIt(db, query, args...)
		if err != nil {
			return nil, err
		}
		if strings.Contains(query, "FROM sync_mutations WHERE target_key") {
			return &firstNextBlockingScanner{rowScanner: rows, entered: plannerEnteredQuery, release: releasePlanner}, nil
		}
		return rows, nil
	}
	t.Cleanup(func() { planner.hooks.queryIt = originalQueryIt })

	plannerDone := make(chan error, 1)
	go func() {
		_, err := planner.RepairObservationMutationTitles("project-a", false)
		plannerDone <- err
	}()

	select {
	case <-plannerEnteredQuery:
	case <-time.After(time.Second):
		t.Fatal("read-only planner did not reach its query")
	}

	if err := writer.CreateSession("writer-session", "project-a", "/work/project-a"); err != nil {
		t.Fatalf("writer blocked by read-only planner: %v", err)
	}

	release()
	select {
	case err := <-plannerDone:
		if err != nil {
			t.Fatalf("run read-only planner: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("read-only planner did not finish")
	}
}

func TestCloudSyncSummaryUsesProjectScopedCloudState(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("project-a"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}
	if _, err := s.db.Exec(`
		INSERT INTO sync_state (target_key, lifecycle, last_success_at, last_error, updated_at) VALUES
			('cloud', 'degraded', '2099-01-01T00:00:00Z', 'legacy error', '2099-01-01T00:00:00Z'),
			('cloud:project-a', 'healthy', '2026-08-30T10:00:00Z', NULL, '2026-08-30T10:00:00Z'),
			('cloud:project-b', 'degraded', '2026-08-31T10:00:00Z', 'project-b error', '2026-08-31T11:00:00Z')
		ON CONFLICT(target_key) DO UPDATE SET
			lifecycle = excluded.lifecycle,
			last_success_at = excluded.last_success_at,
			last_error = excluded.last_error,
			updated_at = excluded.updated_at;
		INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, disposition) VALUES
			('cloud:project-a', 'observation', 'pending-a', 'upsert', '{}', 'local', 'project-a', 'pending'),
			('cloud:project-b', 'observation', 'pending-b', 'upsert', '{}', 'local', 'project-b', 'pending');
	`); err != nil {
		t.Fatalf("seed project-scoped cloud state: %v", err)
	}

	summary, err := s.CloudSyncSummary()
	if err != nil {
		t.Fatalf("cloud sync summary: %v", err)
	}
	if summary.LastSuccessAt != "2026-08-31T10:00:00Z" || summary.LastError != "project-b error" || summary.PendingMutations != 1 {
		t.Fatalf("cloud summary = %+v", summary)
	}
}

func TestProjectIdentityAdmissionRejectsEmptyWritesWithoutJournalState(t *testing.T) {
	s := newTestStore(t)
	assertCounts := func(wantSessions, wantObservations, wantPrompts, wantMutations int) {
		t.Helper()
		for table, want := range map[string]int{"sessions": wantSessions, "observations": wantObservations, "user_prompts": wantPrompts, "sync_mutations": wantMutations} {
			var got int
			if err := s.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&got); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			if got != want {
				t.Fatalf("%s count = %d, want %d", table, got, want)
			}
		}
	}

	if err := s.CreateSession("missing-project", " ", "/tmp"); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("CreateSession error = %v, want ErrProjectRequired", err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "missing-project", Type: "note", Title: "title", Content: "content"}); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("AddObservation error = %v, want ErrProjectRequired", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{SessionID: "missing-project", Content: "content"}); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("AddPrompt error = %v, want ErrProjectRequired", err)
	}
	if _, _, err := s.AddPromptIfMissing(AddPromptParams{SessionID: "missing-project", Content: "content"}); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("AddPromptIfMissing error = %v, want ErrProjectRequired", err)
	}
	assertCounts(0, 0, 0, 0)
}

func newTestStoreWithNullableLegacySessions(t *testing.T, sessions ...struct{ id, project string }) *Store {
	t.Helper()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	raw, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		project TEXT,
		directory TEXT NOT NULL,
		started_at TEXT NOT NULL DEFAULT (datetime('now')),
		ended_at TEXT,
		summary TEXT
	)`); err != nil {
		_ = raw.Close()
		t.Fatalf("create legacy sessions: %v", err)
	}
	for _, session := range sessions {
		var project any = session.project
		if session.project == "<NULL>" {
			project = nil
		}
		if _, err := raw.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, session.id, project, "/tmp"); err != nil {
			_ = raw.Close()
			t.Fatalf("seed legacy session %q: %v", session.id, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("open migrated legacy database: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestProjectIdentityAdmissionRejectsNullableLegacySessionProjects(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t,
		legacySession{"null-session", "<NULL>"},
		legacySession{"blank-session", " \t"},
	)

	tests := []struct {
		name string
		run  func(string) error
	}{
		{"observation with NULL project", func(sessionID string) error {
			_, err := s.AddObservation(AddObservationParams{SessionID: sessionID, Type: "note", Title: "title", Content: "content"})
			return err
		}},
		{"prompt with blank project", func(sessionID string) error {
			_, err := s.AddPrompt(AddPromptParams{SessionID: sessionID, Content: "content"})
			return err
		}},
		{"deduplicated prompt with NULL project", func(sessionID string) error {
			_, _, err := s.AddPromptIfMissing(AddPromptParams{SessionID: sessionID, Content: "content"})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionID := "null-session"
			if strings.Contains(tt.name, "blank") {
				sessionID = "blank-session"
			}
			if err := tt.run(sessionID); !errors.Is(err, ErrProjectRequired) {
				t.Fatalf("error = %v, want ErrProjectRequired", err)
			}
		})
	}
}

func TestContentTruncationMeasuresRedactedBytes(t *testing.T) {
	s := newTestStore(t)
	s.cfg.MaxObservationLength = len("ok[REDACTED]")

	metadata := s.ContentTruncation("ok<private>" + strings.Repeat("secret", 10) + "</private>")
	if metadata.OriginalBytes != len("ok[REDACTED]") {
		t.Fatalf("original bytes = %d, want %d", metadata.OriginalBytes, len("ok[REDACTED]"))
	}
	if metadata.LimitBytes != s.cfg.MaxObservationLength {
		t.Fatalf("limit bytes = %d, want %d", metadata.LimitBytes, s.cfg.MaxObservationLength)
	}
	if metadata.Truncated {
		t.Fatal("redacted content at the byte limit must not report truncation")
	}
}

func TestTruncateContentPreservesUTF8BytePrefix(t *testing.T) {
	const marker = "... [truncated]"

	for _, tc := range []struct {
		name    string
		content string
		max     int
		want    string
	}{
		{name: "under limit", content: "hello", max: 6, want: "hello"},
		{name: "exact limit", content: "hello", max: 5, want: "hello"},
		{name: "oversized ASCII", content: "abcdef", max: 4, want: "abcd" + marker},
		{name: "two-byte rune before boundary", content: "a¢z", max: 1, want: "a" + marker},
		{name: "two-byte rune inside boundary", content: "a¢z", max: 2, want: "a" + marker},
		{name: "two-byte rune after boundary", content: "a¢z", max: 3, want: "a¢" + marker},
		{name: "three-byte rune before boundary", content: "a€z", max: 1, want: "a" + marker},
		{name: "three-byte rune inside boundary", content: "a€z", max: 2, want: "a" + marker},
		{name: "three-byte rune after boundary", content: "a€z", max: 4, want: "a€" + marker},
		{name: "four-byte rune before boundary", content: "a😀z", max: 1, want: "a" + marker},
		{name: "four-byte rune inside boundary", content: "a😀z", max: 3, want: "a" + marker},
		{name: "four-byte rune after boundary", content: "a😀z", max: 5, want: "a😀" + marker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateContent(tc.content, tc.max)
			if got != tc.want {
				t.Fatalf("truncateContent(%q, %d) = %q, want %q", tc.content, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncateContent(%q, %d) returned invalid UTF-8: %q", tc.content, tc.max, got)
			}
			if len(tc.content) > tc.max && !strings.HasSuffix(got, marker) {
				t.Fatalf("truncated content does not preserve marker: %q", got)
			}
			if len(tc.content) > tc.max && len(strings.TrimSuffix(got, marker)) > tc.max {
				t.Fatalf("truncated prefix exceeds byte cap %d: %q", tc.max, got)
			}
		})
	}
}

func TestProjectIdentityAdmissionAllowsOwnedWritesAndRejectsReassignment(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "project")
	if err := s.CreateSession("owned-session", "Project", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "owned-session", Type: "note", Title: "title", Content: "content", Project: "Project"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	other := "other"
	if _, err := s.UpdateObservation(id, UpdateObservationParams{Project: &other}); !errors.Is(err, ErrObservationProjectImmutable) {
		t.Fatalf("UpdateObservation error = %v, want ErrObservationProjectImmutable", err)
	}
	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}
	if obs.Project == nil || *obs.Project != "project" {
		t.Fatalf("project = %v, want project", obs.Project)
	}
	var mutations int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM sync_mutations").Scan(&mutations); err != nil {
		t.Fatalf("count sync mutations: %v", err)
	}
	if mutations != 2 {
		t.Fatalf("sync mutations = %d, want 2", mutations)
	}
}

func TestCreateProjectOwnedSessionRejectsMismatchWithoutMutation(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSessionWithOwnershipMode("owned-session", "alpha", "/tmp/alpha", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("create owned session: %v", err)
	}

	var mutationsBefore int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM sync_mutations").Scan(&mutationsBefore); err != nil {
		t.Fatalf("count initial mutations: %v", err)
	}
	if err := s.CreateSessionWithOwnershipMode("owned-session", "beta", "/tmp/beta", SessionOwnershipProjectOwned); !errors.Is(err, ErrSessionOwnershipMismatch) {
		t.Fatalf("CreateSessionWithOwnershipMode error = %v, want ErrSessionOwnershipMismatch", err)
	}

	session, err := s.GetSession("owned-session")
	if err != nil {
		t.Fatalf("get owned session: %v", err)
	}
	if session.Project != "alpha" || session.OwnershipMode != SessionOwnershipProjectOwned {
		t.Fatalf("session = %#v, want project alpha and project-owned mode", session)
	}
	var observations, prompts, mutationsAfter int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM observations").Scan(&observations); err != nil {
		t.Fatalf("count observations: %v", err)
	}
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM user_prompts").Scan(&prompts); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM sync_mutations").Scan(&mutationsAfter); err != nil {
		t.Fatalf("count mutations: %v", err)
	}
	if observations != 0 || prompts != 0 || mutationsAfter != mutationsBefore {
		t.Fatalf("mismatch persisted observations=%d prompts=%d mutations=%d, want observations=0 prompts=0 mutations=%d", observations, prompts, mutationsAfter, mutationsBefore)
	}

	if err := s.CreateSessionWithOwnershipMode("owned-session", "ALPHA", "/tmp/alpha", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("matching normalized project should succeed: %v", err)
	}
}

func TestCreateProjectOwnedSessionAdoptsLegacyUnownedProject(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t,
		legacySession{"null-session", "<NULL>"},
		legacySession{"empty-session", ""},
		legacySession{"blank-session", " "},
	)

	for _, sessionID := range []string{"null-session", "empty-session", "blank-session"} {
		t.Run(sessionID, func(t *testing.T) {
			if err := s.CreateSessionWithOwnershipMode(sessionID, "target", "/tmp/target", SessionOwnershipProjectOwned); err != nil {
				t.Fatalf("CreateSessionWithOwnershipMode: %v", err)
			}
			session, err := s.GetSession(sessionID)
			if err != nil {
				t.Fatalf("get adopted session: %v", err)
			}
			if session.Project != "target" || session.OwnershipMode != SessionOwnershipProjectOwned {
				t.Fatalf("session = %#v, want project target and project-owned mode", session)
			}
		})
	}
}

func TestAddObservationRejectsProjectOwnedSessionMismatchWithoutMutation(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSessionWithOwnershipMode("owned-session", "alpha", "/tmp/alpha", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("create owned session: %v", err)
	}

	var mutationsBefore int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM sync_mutations").Scan(&mutationsBefore); err != nil {
		t.Fatalf("count initial mutations: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "owned-session", Type: "note", Title: "mismatch", Content: "must not persist", Project: "beta"}); !errors.Is(err, ErrSessionOwnershipMismatch) {
		t.Fatalf("AddObservation error = %v, want ErrSessionOwnershipMismatch", err)
	}

	session, err := s.GetSession("owned-session")
	if err != nil {
		t.Fatalf("get owned session: %v", err)
	}
	if session.Project != "alpha" || session.OwnershipMode != SessionOwnershipProjectOwned {
		t.Fatalf("session = %#v, want project alpha and project-owned mode", session)
	}
	var observations, prompts, mutationsAfter int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM observations").Scan(&observations); err != nil {
		t.Fatalf("count observations: %v", err)
	}
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM user_prompts").Scan(&prompts); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM sync_mutations").Scan(&mutationsAfter); err != nil {
		t.Fatalf("count mutations: %v", err)
	}
	if observations != 0 || prompts != 0 || mutationsAfter != mutationsBefore {
		t.Fatalf("mismatch persisted observations=%d prompts=%d mutations=%d, want observations=0 prompts=0 mutations=%d", observations, prompts, mutationsAfter, mutationsBefore)
	}
}

func TestRescueNullProjectOwnershipRequiresExplicitScope(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target"}); !errors.Is(err, ErrProjectRescueInvalidRequest) {
		t.Fatalf("empty rescue scope error = %v, want ErrProjectRescueInvalidRequest", err)
	}
	if _, err := s.RescueNullProjectOwnership(ProjectRescueParams{ObservationIDs: []int64{1}}); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("missing target error = %v, want ErrProjectRequired", err)
	}
	if _, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", PromptIDs: []int64{0}}); !errors.Is(err, ErrProjectRescueInvalidRequest) {
		t.Fatalf("invalid record id error = %v, want ErrProjectRescueInvalidRequest", err)
	}
	if _, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", SessionIDs: []string{" "}}); !errors.Is(err, ErrProjectRescueInvalidRequest) {
		t.Fatalf("blank session id error = %v, want ErrProjectRescueInvalidRequest", err)
	}
}

func TestRescueNullProjectOwnershipDoesNotReportSuppressedUnenrolledJournal(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"legacy-session", "<NULL>"})

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", SessionIDs: []string{"legacy-session"}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.Journaled {
		t.Fatalf("rescue result = %#v, want Journaled false when enrollment suppresses the local mutation", result)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ? AND acked_at IS NULL`, "target").Scan(&mutations); err != nil || mutations != 0 {
		t.Fatalf("pending target mutations = %d, err=%v, want 0", mutations, err)
	}
}

func TestRescueNullProjectOwnershipRescuesLegacyNullableSessionAndJournalsOnce(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"legacy-session", "<NULL>"})
	enrollTestProject(t, s, "target")

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", SessionIDs: []string{"legacy-session"}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.RescuedSessions != 1 || result.Rescued() != 1 || !result.Journaled {
		t.Fatalf("rescue result = %#v, want one rescued journaled session", result)
	}
	var project string
	if err := s.DB().QueryRow(`SELECT project FROM sessions WHERE id = ?`, "legacy-session").Scan(&project); err != nil || project != "target" {
		t.Fatalf("rescued session project = %q, err=%v, want target", project, err)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND project = ? AND acked_at IS NULL`, SyncEntitySession, "legacy-session", "target").Scan(&mutations); err != nil || mutations != 1 {
		t.Fatalf("canonical session mutations = %d, err=%v, want 1", mutations, err)
	}
}

func TestRescueNullProjectOwnershipStampsMissingSameProjectOwnershipMode(t *testing.T) {
	for _, tc := range []struct {
		name, sessionID, project, pendingProject, wantMode string
		ownershipMode                                      any
	}{
		{"manual save session", "manual-save-target", "target", "target", SessionOwnershipProjectOwned, ""},
		{"manual save session with non-canonical suffix", "manual-save-Target", "target", "target", SessionOwnershipProjectOwned, ""},
		{"shared session", "agent-session", "target", "target", SessionOwnershipShared, ""},
		{"legacy NULL mode", "legacy-null-mode", "target", "target", SessionOwnershipShared, nil},
		{"whitespace-only mode", "whitespace-mode", "target", "target", SessionOwnershipShared, " \t "},
		{"padded pending project", "padded-target", " target ", " target ", SessionOwnershipShared, ""},
		{"blank pending project", "blank-target", "target", "", SessionOwnershipShared, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			enrollTestProject(t, s, "target")
			if err := s.CreateSessionWithOwnershipMode(tc.sessionID, "target", "/tmp", SessionOwnershipShared); err != nil {
				t.Fatalf("CreateSessionWithOwnershipMode: %v", err)
			}
			if _, err := s.DB().Exec(`UPDATE sessions SET project = ?, ownership_mode = ? WHERE id = ?`, tc.project, tc.ownershipMode, tc.sessionID); err != nil {
				t.Fatalf("seed missing ownership mode: %v", err)
			}
			if _, err := s.DB().Exec(`UPDATE sync_mutations SET project = ?, payload = ? WHERE entity = ? AND entity_key = ?`, tc.pendingProject, `{"id":"`+tc.sessionID+`","project":"target"}`, SyncEntitySession, tc.sessionID); err != nil {
				t.Fatalf("seed stale session mutation: %v", err)
			}

			params := ProjectRescueParams{TargetProject: "target", SessionIDs: []string{tc.sessionID}}
			result, err := s.RescueNullProjectOwnership(params)
			if err != nil {
				t.Fatalf("RescueNullProjectOwnership: %v", err)
			}
			if result.RescuedSessions != 1 || !result.Journaled || !result.Complete {
				t.Fatalf("rescue result = %#v, want one complete journaled mode stamp", result)
			}
			session, err := s.GetSession(tc.sessionID)
			if err != nil || session.Project != "target" || session.OwnershipMode != tc.wantMode {
				t.Fatalf("rescued session = %#v, err=%v, want canonical target project and ownership mode %q", session, err, tc.wantMode)
			}
			var rawPayload string
			if err := s.DB().QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ? AND acked_at IS NULL`, SyncEntitySession, tc.sessionID).Scan(&rawPayload); err != nil {
				t.Fatalf("read session mutation payload: %v", err)
			}
			var payload syncSessionPayload
			if err := json.Unmarshal([]byte(rawPayload), &payload); err != nil {
				t.Fatalf("decode session mutation payload: %v", err)
			}
			if payload.Project != "target" || payload.OwnershipMode != tc.wantMode {
				t.Fatalf("session mutation payload = %#v, want canonical target project and ownership mode %q", payload, tc.wantMode)
			}

			again, err := s.RescueNullProjectOwnership(params)
			if err != nil {
				t.Fatalf("repeat RescueNullProjectOwnership: %v", err)
			}
			if again.RescuedSessions != 0 || again.SkippedRecords != 1 || !again.Journaled {
				t.Fatalf("repeat rescue result = %#v, want one skipped canonical session", again)
			}
			var mutations int
			if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND acked_at IS NULL`, SyncEntitySession, tc.sessionID).Scan(&mutations); err != nil || mutations != 1 {
				t.Fatalf("pending session mutations = %d, err=%v, want 1", mutations, err)
			}
			if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND project = ? AND acked_at IS NULL AND json_extract(payload, '$.project') = ?`, SyncEntitySession, tc.sessionID, "target", "target").Scan(&mutations); err != nil || mutations != 1 {
				t.Fatalf("canonical pending session mutations = %d, err=%v, want 1", mutations, err)
			}
		})
	}
}

func TestRescuedManualSessionRejectsForeignRegistrationWithoutMutation(t *testing.T) {
	for _, sessionID := range []string{"manual-save-athlos", "manual-save-Athlos"} {
		t.Run(sessionID, func(t *testing.T) {
			s := newTestStore(t)
			enrollTestProject(t, s, "athlos")
			enrollTestProject(t, s, "other")
			if err := s.CreateSession(sessionID, "Athlos", "/original"); err != nil {
				t.Fatal(err)
			}
			// NULL reproduces the pre-ownership state; all behavior below uses
			// the public store interface rather than inspecting SQL storage.
			if _, err := s.DB().Exec(`UPDATE sessions SET ownership_mode = NULL WHERE id = ?`, sessionID); err != nil {
				t.Fatal(err)
			}
			result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "athlos", SessionIDs: []string{sessionID}})
			if err != nil || result.RescuedSessions != 1 || !result.Complete || !result.Journaled {
				t.Fatalf("rescue = %#v, err=%v", result, err)
			}
			before, err := s.GetSession(sessionID)
			if err != nil || before.Project != "athlos" || before.OwnershipMode != SessionOwnershipProjectOwned {
				t.Fatalf("rescued session = %#v, err=%v", before, err)
			}
			mutationsBefore, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
			if err != nil || len(mutationsBefore) != 1 {
				t.Fatalf("rescued mutations = %#v, err=%v", mutationsBefore, err)
			}
			for _, mode := range []string{SessionOwnershipShared, SessionOwnershipProjectOwned} {
				err := s.CreateSessionWithOwnershipMode(sessionID, "other", "/foreign", mode)
				if !errors.Is(err, ErrSessionOwnershipMismatch) {
					t.Fatalf("foreign %s registration = %v, want ownership mismatch", mode, err)
				}
				if mode == SessionOwnershipProjectOwned {
					var conflict *SessionProjectConflictError
					if !errors.As(err, &conflict) || conflict.SessionID != sessionID || conflict.OwnerProject != "athlos" || conflict.RequestedProject != "other" {
						t.Fatalf("foreign strict registration = %v, want structured athlos ownership conflict", err)
					}
				} else {
					want := fmt.Sprintf("%s: session %q belongs to %q, not %q", ErrSessionOwnershipMismatch, sessionID, "athlos", "other")
					if err.Error() != want {
						t.Fatalf("foreign shared registration error = %q, want %q", err, want)
					}
				}
				after, err := s.GetSession(sessionID)
				if err != nil || !reflect.DeepEqual(after, before) {
					t.Fatalf("foreign %s registration changed session: before=%#v after=%#v err=%v", mode, before, after, err)
				}
				mutationsAfter, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
				if err != nil || !reflect.DeepEqual(mutationsAfter, mutationsBefore) {
					t.Fatalf("foreign %s registration changed journal: before=%#v after=%#v err=%v", mode, mutationsBefore, mutationsAfter, err)
				}
			}
		})
	}
}

func TestRescuePreservesAlreadySharedManualSession(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "athlos")
	const sessionID = "manual-save-Athlos"
	if err := s.CreateSession(sessionID, "athlos", "/original"); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetSession(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	mutationsBefore, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "athlos", SessionIDs: []string{sessionID}})
	if err != nil || result.RescuedSessions != 0 || result.SkippedRecords != 1 {
		t.Fatalf("already-shared rescue = %#v, err=%v, want one skipped session", result, err)
	}
	after, err := s.GetSession(sessionID)
	if err != nil || after.OwnershipMode != SessionOwnershipShared || !reflect.DeepEqual(after, before) {
		t.Fatalf("already-shared rescue changed session: before=%#v after=%#v err=%v", before, after, err)
	}
	mutationsAfter, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil || !reflect.DeepEqual(mutationsAfter, mutationsBefore) {
		t.Fatalf("already-shared rescue changed journal: before=%#v after=%#v err=%v", mutationsBefore, mutationsAfter, err)
	}
}

type rescueRowsAffectedResult struct {
	affected int64
	err      error
}

func (r rescueRowsAffectedResult) LastInsertId() (int64, error) { return 0, nil }
func (r rescueRowsAffectedResult) RowsAffected() (int64, error) { return r.affected, r.err }

func TestRescueNullProjectOwnershipRollsBackWhenOwnershipModeSealCannotConfirmOneRow(t *testing.T) {
	rowsAffectedErr := errors.New("rows affected unavailable")
	for _, tc := range []struct {
		name    string
		result  sql.Result
		wantErr string
	}{
		{"rows affected error", rescueRowsAffectedResult{err: rowsAffectedErr}, rowsAffectedErr.Error()},
		{"zero rows affected", rescueRowsAffectedResult{}, "updated 0 rows, want 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSessionWithOwnershipMode("claimed-session", "legacy", "/tmp", SessionOwnershipShared); err != nil {
				t.Fatalf("create claimed session: %v", err)
			}
			if err := s.CreateSessionWithOwnershipMode("stamp-session", "target", "/tmp", SessionOwnershipShared); err != nil {
				t.Fatalf("create stamp session: %v", err)
			}
			if _, err := s.DB().Exec(`UPDATE sessions SET project = '' WHERE id = ?`, "claimed-session"); err != nil {
				t.Fatalf("seed unowned claimed session: %v", err)
			}
			if _, err := s.DB().Exec(`UPDATE sessions SET ownership_mode = ? WHERE id = ?`, " \t ", "stamp-session"); err != nil {
				t.Fatalf("seed blank stamp mode: %v", err)
			}

			originalExec := s.hooks.exec
			hookCalled := false
			s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
				if query == rescueSessionQuery.stampOwnershipMode {
					hookCalled = true
					return tc.result, nil
				}
				return originalExec(db, query, args...)
			}
			t.Cleanup(func() { s.hooks.exec = originalExec })

			_, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", SessionIDs: []string{"claimed-session", "stamp-session"}})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("RescueNullProjectOwnership error = %v, want %q", err, tc.wantErr)
			}
			if !hookCalled {
				t.Fatal("expected ownership mode seal to use exec hook")
			}

			var claimedProject, stampedMode string
			if err := s.DB().QueryRow(`SELECT project FROM sessions WHERE id = ?`, "claimed-session").Scan(&claimedProject); err != nil {
				t.Fatalf("read claimed session after rollback: %v", err)
			}
			if err := s.DB().QueryRow(`SELECT ownership_mode FROM sessions WHERE id = ?`, "stamp-session").Scan(&stampedMode); err != nil {
				t.Fatalf("read stamped session after rollback: %v", err)
			}
			if claimedProject != "" || stampedMode != " \t " {
				t.Fatalf("ownership persisted after rollback: project=%q mode=%q", claimedProject, stampedMode)
			}
		})
	}
}

func TestRescueNullProjectOwnershipBlocksBlankModeForeignSession(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSessionWithOwnershipMode("foreign-session", "other", "/tmp", SessionOwnershipShared); err != nil {
		t.Fatalf("CreateSessionWithOwnershipMode: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET ownership_mode = '' WHERE id = 'foreign-session'`); err != nil {
		t.Fatalf("seed blank ownership mode: %v", err)
	}

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", SessionIDs: []string{"foreign-session"}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.RescuedSessions != 0 || result.ConflictingRecords != 1 || len(result.Blocked) != 1 || result.Blocked[0].Reason != RescueBlockedOwnedByOtherProject {
		t.Fatalf("rescue result = %#v, want the foreign session blocked", result)
	}
	session, err := s.GetSession("foreign-session")
	if err != nil || session.Project != "other" || session.OwnershipMode != "" {
		t.Fatalf("foreign session = %#v, err=%v, want unchanged foreign ownership", session, err)
	}
}

// seedForeignOwnedObservationTx inserts an observation directly, bypassing the
// write paths, so a test can construct the legacy shape where an unowned session
// already parents a record owned by a different project.
func seedForeignOwnedObservation(t *testing.T, s *Store, sessionID, project, title string) int64 {
	t.Helper()
	res, err := s.DB().Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope) VALUES (?, ?, 'note', ?, 'content', ?, 'project')`,
		"obs-seed-"+title, sessionID, title, project,
	)
	if err != nil {
		t.Fatalf("seed foreign-owned observation: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("seed foreign-owned observation id: %v", err)
	}
	return id
}

func sessionProjectOrNull(t *testing.T, s *Store, sessionID string) string {
	t.Helper()
	var project sql.NullString
	if err := s.DB().QueryRow(`SELECT project FROM sessions WHERE id = ?`, sessionID).Scan(&project); err != nil {
		t.Fatalf("read session project: %v", err)
	}
	if !project.Valid {
		return "<NULL>"
	}
	return project.String
}

// A legacy session that carries no ownership must not permanently reject writes.
// The write already knows its own project, so the session adopts it instead of
// the record being rejected or silently split from its parent.
func TestAddObservationAdoptsUnownedLegacySessionProject(t *testing.T) {
	type legacySession struct{ id, project string }
	for _, tc := range []struct{ name, sessionID string }{
		{"null project", "null-session"},
		{"blank project", "blank-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStoreWithNullableLegacySessions(t,
				legacySession{"null-session", "<NULL>"},
				legacySession{"blank-session", " "},
			)
			enrollTestProject(t, s, "target")

			id, err := s.AddObservation(AddObservationParams{SessionID: tc.sessionID, Type: "note", Title: "upgraded", Content: "content", Project: "target"})
			if err != nil {
				t.Fatalf("AddObservation on unowned legacy session = %v, want success", err)
			}
			if id == 0 {
				t.Fatal("AddObservation returned id 0")
			}
			if got := sessionProjectOrNull(t, s, tc.sessionID); got != "target" {
				t.Fatalf("session project = %q, want target (session must adopt the write's project)", got)
			}
			obs, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("GetObservation: %v", err)
			}
			if obs.Project == nil || *obs.Project != "target" {
				t.Fatalf("observation project = %v, want target", obs.Project)
			}
			// The adopted session must be journaled so the cloud sees the same
			// ownership the local store now holds.
			var mutations int
			if err := s.DB().QueryRow(
				`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND project = ? AND acked_at IS NULL`,
				SyncEntitySession, tc.sessionID, "target",
			).Scan(&mutations); err != nil {
				t.Fatalf("count session mutations: %v", err)
			}
			if mutations != 1 {
				t.Fatalf("adopted session mutations = %d, want 1", mutations)
			}
		})
	}
}

func TestPromptInboxIdentityStore(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("inbox-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	p := AddPromptParams{SessionID: "inbox-session", Project: "engram", Content: "same", SourceInboxID: "inbox-1"}
	first, inserted, err := s.AddPromptWithResult(p)
	if err != nil || !inserted {
		t.Fatalf("first: %d %v %v", first, inserted, err)
	}
	var before int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	again, inserted, err := s.AddPromptWithResult(p)
	if err != nil || inserted || again != first {
		t.Fatalf("replay: %d %v %v", again, inserted, err)
	}
	var after int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&after); err != nil || after != before {
		t.Fatalf("mutations: %d -> %d: %v", before, after, err)
	}
	if err := s.CreateSession("other-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	other := p
	other.SessionID = "other-session"
	otherID, otherInserted, err := s.AddPromptWithResult(other)
	if err != nil || !otherInserted || otherID == first {
		t.Fatalf("same inbox ID in another session: %d %v %v", otherID, otherInserted, err)
	}
	p.SourceInboxID = "inbox-2"
	second, inserted, err := s.AddPromptWithResult(p)
	if err != nil || !inserted || second == first {
		t.Fatalf("distinct: %d %v %v", second, inserted, err)
	}
	p.SourceInboxID = ""
	third, err := s.AddPrompt(p)
	if err != nil {
		t.Fatal(err)
	}
	fourth, err := s.AddPrompt(p)
	if err != nil || fourth == third {
		t.Fatalf("legacy: %d %d %v", third, fourth, err)
	}
}

func TestPromptInboxIdentitySyncRoundTrip(t *testing.T) {
	source := newTestStore(t)
	remote := newTestStore(t)
	if err := source.CreateSession("sync-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	sessionBackup, err := source.Export()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Import(sessionBackup); err != nil {
		t.Fatal(err)
	}
	enrollTestProject(t, remote, "engram")
	enrollTestProject(t, source, "engram")
	for _, id := range []string{"a", "b"} {
		if _, _, err := source.AddPromptWithResult(AddPromptParams{SessionID: "sync-inbox", Project: "engram", Content: "same", SourceInboxID: id}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := source.DB().Query(`SELECT payload FROM sync_mutations WHERE entity = ? AND op = ? ORDER BY seq`, SyncEntityPrompt, SyncOpUpsert)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close prompt sync mutations: %v", err)
		}
	}()
	nextSeq := int64(1)
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		var wire syncPromptPayload
		if err := json.Unmarshal([]byte(payload), &wire); err != nil {
			t.Fatal(err)
		}
		if wire.SourceInboxID == "" {
			t.Fatalf("missing inbox identity: %s", payload)
		}
		if err := remote.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: nextSeq, Entity: SyncEntityPrompt, EntityKey: wire.SyncID, Op: SyncOpUpsert, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		nextSeq++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := remote.DB().QueryRow(`SELECT count(*) FROM user_prompts WHERE session_id = ? AND source_inbox_id IN ('a','b')`, "sync-inbox").Scan(&count); err != nil || count != 2 {
		t.Fatalf("remote identities: %d %v", count, err)
	}
	before, inserted, err := remote.AddPromptWithResult(AddPromptParams{SessionID: "sync-inbox", Project: "engram", Content: "same", SourceInboxID: "a"})
	if err != nil || inserted || before == 0 {
		t.Fatalf("replay: %d %v %v", before, inserted, err)
	}
}

func TestPromptInboxIdentitySyncConflict(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("conflict-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "conflict-session", Project: "engram", Content: "original", SourceInboxID: "shared"}); err != nil {
		t.Fatal(err)
	}
	payload := `{"sync_id":"different-sync-id","session_id":"conflict-session","content":"replacement","source_inbox_id":"shared"}`
	err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "different-sync-id", Op: SyncOpUpsert, Payload: payload})
	if err == nil || !strings.Contains(err.Error(), "prompt inbox identity conflict") {
		t.Fatalf("expected explicit identity conflict, got %v", err)
	}
}

func TestPromptInboxIdentityRejectsSameSyncIDRebinding(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("rebind-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	id, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "rebind-session", Project: "engram", Content: "original", SourceInboxID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, id).Scan(&syncID); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"rebind-session","content":"replacement","source_inbox_id":"b"}`, syncID)
	err = s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpUpsert, Payload: payload})
	if err == nil || !strings.Contains(err.Error(), "prompt inbox identity conflict") {
		t.Fatalf("expected explicit identity conflict, got %v", err)
	}
	var identity, content string
	if err := s.DB().QueryRow(`SELECT source_inbox_id, content FROM user_prompts WHERE id = ?`, id).Scan(&identity, &content); err != nil {
		t.Fatal(err)
	}
	if identity != "a" || content != "original" {
		t.Fatalf("prompt after rejected rebind = (%q, %q)", identity, content)
	}
	var cursor int64
	if err := s.DB().QueryRow(`SELECT last_pulled_seq FROM sync_state WHERE target_key = ?`, DefaultSyncTargetKey).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if cursor != 0 {
		t.Fatalf("pull cursor after rejected rebind = %d", cursor)
	}
	got, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "rebind-session", Project: "engram", Content: "replay", SourceInboxID: "a"})
	if err != nil || inserted || got != id {
		t.Fatalf("replay A = (%d, %v, %v), want (%d, false, nil)", got, inserted, err, id)
	}
}

func TestPromptInboxIdentityRejectsSessionMove(t *testing.T) {
	for _, tc := range []struct {
		name, incomingID string
	}{
		{name: "same ID", incomingID: "a"},
		{name: "omitted ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			for _, session := range []string{"s1", "s2"} {
				if err := s.CreateSession(session, "engram", "/tmp"); err != nil {
					t.Fatal(err)
				}
			}
			id, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "s1", Project: "engram", Content: "original", SourceInboxID: "a"})
			if err != nil {
				t.Fatal(err)
			}
			var syncID string
			if err := s.DB().QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, id).Scan(&syncID); err != nil {
				t.Fatal(err)
			}
			payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"s2","content":"replacement","source_inbox_id":%q}`, syncID, tc.incomingID)
			err = s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpUpsert, Payload: payload})
			if err == nil || !strings.Contains(err.Error(), "prompt inbox identity conflict") {
				t.Fatalf("expected explicit identity conflict, got %v", err)
			}
			var session, identity, content string
			if err := s.DB().QueryRow(`SELECT session_id, source_inbox_id, content FROM user_prompts WHERE id = ?`, id).Scan(&session, &identity, &content); err != nil {
				t.Fatal(err)
			}
			if session != "s1" || identity != "a" || content != "original" {
				t.Fatalf("prompt after rejected move = (%q, %q, %q)", session, identity, content)
			}
			var cursor int64
			if err := s.DB().QueryRow(`SELECT last_pulled_seq FROM sync_state WHERE target_key = ?`, DefaultSyncTargetKey).Scan(&cursor); err != nil {
				t.Fatal(err)
			}
			if cursor != 0 {
				t.Fatalf("pull cursor after rejected move = %d", cursor)
			}
			got, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "s1", Project: "engram", Content: "replay", SourceInboxID: "a"})
			if err != nil || inserted || got != id {
				t.Fatalf("replay s1/a = (%d, %v, %v), want (%d, false, nil)", got, inserted, err, id)
			}
		})
	}
}

func TestPromptInboxIdentityLegacyUpgradeAndMove(t *testing.T) {
	s := newTestStore(t)
	for _, session := range []string{"legacy-s1", "legacy-s2"} {
		if err := s.CreateSession(session, "engram", "/tmp"); err != nil {
			t.Fatal(err)
		}
	}
	id, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "legacy-s1", Project: "engram", Content: "original"})
	if err != nil {
		t.Fatal(err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, id).Scan(&syncID); err != nil {
		t.Fatal(err)
	}
	for seq, payload := range []string{
		fmt.Sprintf(`{"sync_id":%q,"session_id":"legacy-s2","content":"moved"}`, syncID),
		fmt.Sprintf(`{"sync_id":%q,"session_id":"legacy-s2","content":"upgraded","source_inbox_id":"a"}`, syncID),
	} {
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: int64(seq + 1), Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpUpsert, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	var session, identity, content string
	if err := s.DB().QueryRow(`SELECT session_id, source_inbox_id, content FROM user_prompts WHERE id = ?`, id).Scan(&session, &identity, &content); err != nil {
		t.Fatal(err)
	}
	if session != "legacy-s2" || identity != "a" || content != "upgraded" {
		t.Fatalf("upgraded prompt = (%q, %q, %q)", session, identity, content)
	}
	got, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "legacy-s2", Project: "engram", Content: "replay", SourceInboxID: "a"})
	if err != nil || inserted || got != id {
		t.Fatalf("replay upgraded identity = (%d, %v, %v), want (%d, false, nil)", got, inserted, err, id)
	}
}

func TestPromptInboxIdentityLegacyPayload(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "legacy-inbox", Project: "engram", Content: "original", SourceInboxID: "retained"}); err != nil {
		t.Fatal(err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM user_prompts WHERE session_id = ?`, "legacy-inbox").Scan(&syncID); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"legacy-inbox","content":"updated"}`, syncID)
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpUpsert, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	var identity string
	if err := s.DB().QueryRow(`SELECT source_inbox_id FROM user_prompts WHERE sync_id = ?`, syncID).Scan(&identity); err != nil || identity != "retained" {
		t.Fatalf("legacy update identity = %q, err %v", identity, err)
	}
	id, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "legacy-inbox", Project: "engram", Content: "replay", SourceInboxID: "retained"})
	if err != nil || inserted || id == 0 {
		t.Fatalf("replay = %d, %v, %v", id, inserted, err)
	}
}

func TestPromptInboxIdentityExportImport(t *testing.T) {
	source := newTestStore(t)
	if err := source.CreateSession("export-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, _, err := source.AddPromptWithResult(AddPromptParams{SessionID: "export-inbox", Project: "engram", Content: "same", SourceInboxID: id}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := source.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Prompts) != 2 || data.Prompts[0].SourceInboxID != "a" || data.Prompts[1].SourceInboxID != "b" {
		t.Fatalf("export identities: %+v", data.Prompts)
	}
	restored := newTestStore(t)
	if _, err := restored.Import(data); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := restored.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	_, inserted, err := restored.AddPromptWithResult(AddPromptParams{SessionID: "export-inbox", Project: "engram", Content: "same", SourceInboxID: "a"})
	if err != nil || inserted {
		t.Fatalf("restored replay: %v %v", inserted, err)
	}
	var after int
	if err := restored.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&after); err != nil || after != before {
		t.Fatalf("mutation count %d -> %d: %v", before, after, err)
	}
}

func TestPromptInboxIdentityDeletedLocal(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("deleted-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	p := AddPromptParams{SessionID: "deleted-inbox", Project: "engram", Content: "same", SourceInboxID: "one"}
	id, _, err := s.AddPromptWithResult(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePrompt(id); err != nil {
		t.Fatal(err)
	}
	var before, after int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	replayID, inserted, err := s.AddPromptWithResult(p)
	if !errors.Is(err, ErrPromptInboxDeleted) || replayID != 0 || inserted {
		t.Fatalf("deleted replay: %d %v %v", replayID, inserted, err)
	}
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&after); err != nil || after != before {
		t.Fatalf("mutations %d -> %d: %v", before, after, err)
	}
	p.SourceInboxID = "two"
	if _, inserted, err := s.AddPromptWithResult(p); err != nil || !inserted {
		t.Fatalf("new inbox ID: %v %v", inserted, err)
	}
}

func TestPromptInboxIdentityDeletedSession(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("deleted-session-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	p := AddPromptParams{SessionID: "deleted-session-inbox", Project: "engram", Content: "same", SourceInboxID: "one"}
	if _, _, err := s.AddPromptWithResult(p); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession(p.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(p.SessionID, "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if id, inserted, err := s.AddPromptWithResult(p); !errors.Is(err, ErrPromptInboxDeleted) || id != 0 || inserted {
		t.Fatalf("session replay: %d %v %v", id, inserted, err)
	}
}

func TestPromptInboxIdentityDeletedPulled(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("pulled-deleted-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	deletion := `{"sync_id":"old-sync","session_id":"pulled-deleted-inbox","source_inbox_id":"one","deleted":true}`
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "old-sync", Op: SyncOpDelete, Payload: deletion}); err != nil {
		t.Fatal(err)
	}
	upsert := `{"sync_id":"fresh-sync","session_id":"pulled-deleted-inbox","content":"same","source_inbox_id":"one"}`
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 2, Entity: SyncEntityPrompt, EntityKey: "fresh-sync", Op: SyncOpUpsert, Payload: upsert}); err != nil {
		t.Fatalf("pulled replay: %v", err)
	}
	var count int
	if err := s.DB().QueryRow(`SELECT count(*) FROM user_prompts WHERE session_id = ?`, "pulled-deleted-inbox").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rows: %d %v", count, err)
	}
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, "fresh-sync").Scan(&count); err != nil || count != 0 {
		t.Fatalf("new mutations: %d %v", count, err)
	}
}

func TestPromptInboxIdentityPulledDeleteUsesLiveIdentity(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("live-delete-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	id, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "live-delete-session", Project: "engram", Content: "original", SourceInboxID: "live-key"})
	if err != nil || !inserted {
		t.Fatalf("create prompt: id=%d inserted=%v err=%v", id, inserted, err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, id).Scan(&syncID); err != nil {
		t.Fatal(err)
	}
	deletion := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete,
		Payload: fmt.Sprintf(`{"sync_id":%q,"session_id":"wrong-session","source_inbox_id":"wrong-key","project":"engram","deleted":true}`, syncID)}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	var sessionID, inboxID string
	if err := s.DB().QueryRow(`SELECT session_id, source_inbox_id FROM prompt_tombstones WHERE sync_id = ?`, syncID).Scan(&sessionID, &inboxID); err != nil {
		t.Fatal(err)
	}
	if sessionID != "live-delete-session" || inboxID != "live-key" {
		t.Fatalf("delete recorded payload identity instead of live identity: session=%q inbox=%q", sessionID, inboxID)
	}
	if id, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "live-delete-session", Project: "engram", Content: "replay", SourceInboxID: "live-key"}); !errors.Is(err, ErrPromptInboxDeleted) || id != 0 || inserted {
		t.Fatalf("deleted identity was reused: id=%d inserted=%v err=%v", id, inserted, err)
	}
}

func TestPromptInboxIdentityDeletedPulledAgainWithoutSession(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("repeated-delete-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	first := `{"sync_id":"old-sync","session_id":"repeated-delete-inbox","source_inbox_id":"one","deleted":true}`
	deletion := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "old-sync", Op: SyncOpDelete, Payload: first}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	deletion.Seq = 2
	deletion.Payload = `{"sync_id":"old-sync","deleted":true}`
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	var sessionID, inboxID string
	if err := s.DB().QueryRow(`SELECT session_id, source_inbox_id FROM prompt_tombstones WHERE sync_id = ?`, "old-sync").Scan(&sessionID, &inboxID); err != nil {
		t.Fatal(err)
	}
	if sessionID != "repeated-delete-inbox" || inboxID != "one" {
		t.Fatalf("repeated deletion lost identity: session=%q inbox=%q", sessionID, inboxID)
	}
	p := AddPromptParams{SessionID: sessionID, Project: "engram", Content: "same", SourceInboxID: inboxID}
	if id, inserted, err := s.AddPromptWithResult(p); !errors.Is(err, ErrPromptInboxDeleted) || id != 0 || inserted {
		t.Fatalf("local replay: %d %v %v", id, inserted, err)
	}
}

func TestPromptSparseDeleteRetainsProjectAfterSessionRemoval(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "sparse-project-session"
	const syncID = "sparse-project-prompt"
	if err := s.CreateSession(sessionID, "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	deletion := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete,
		Payload: `{"sync_id":"sparse-project-prompt","session_id":"sparse-project-session","project":"engram","source_inbox_id":"one","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession(sessionID); err != nil {
		t.Fatal(err)
	}
	deletion.Seq = 2
	deletion.Payload = `{"sync_id":"sparse-project-prompt","deleted":true}`
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	exported, err := s.ExportProject("engram")
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.PromptTombstones) != 1 || exported.PromptTombstones[0].SyncID != syncID ||
		exported.PromptTombstones[0].SessionID != sessionID || exported.PromptTombstones[0].SourceInboxID != "one" ||
		exported.PromptTombstones[0].Project == nil || *exported.PromptTombstones[0].Project != "engram" {
		t.Fatalf("project export lost scoped tombstone: %+v", exported.PromptTombstones)
	}
	fresh := newTestStore(t)
	if _, err := fresh.Import(exported); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CreateSession(sessionID, "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if id, inserted, err := fresh.AddPromptWithResult(AddPromptParams{SessionID: sessionID, Project: "engram", Content: "stale", SourceInboxID: "one"}); !errors.Is(err, ErrPromptInboxDeleted) || id != 0 || inserted {
		t.Fatalf("stale inbox replay: id=%d inserted=%v err=%v", id, inserted, err)
	}
}

func TestPulledSparsePromptDeleteSurvivesSessionRemoval(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("sparse-owner", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	deletion := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "sparse-key", Op: SyncOpDelete, Payload: `{"sync_id":"sparse-key","session_id":"sparse-owner","source_inbox_id":"inbox","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession("sparse-owner"); err != nil {
		t.Fatal(err)
	}
	exported, err := s.ExportProject("engram")
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.PromptTombstones) != 1 || exported.PromptTombstones[0].SyncID != "sparse-key" {
		t.Fatalf("missing project delete: %+v", exported.PromptTombstones)
	}
	other, err := s.ExportProject("other")
	if err != nil {
		t.Fatal(err)
	}
	if len(other.PromptTombstones) != 0 {
		t.Fatalf("cross-project delete: %+v", other.PromptTombstones)
	}
	fresh := newTestStore(t)
	if _, err := fresh.Import(exported); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CreateSession("sparse-owner", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fresh.AddPromptWithResult(AddPromptParams{SessionID: "sparse-owner", Project: "engram", SourceInboxID: "inbox", Content: "replay"}); !errors.Is(err, ErrPromptInboxDeleted) {
		t.Fatalf("replay: %v", err)
	}
}

func TestPulledSparsePromptDeleteAfterSessionRemoval(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "removed-before-prompt-delete"
	const syncID = "late-sparse-delete"
	if err := s.CreateSession(sessionID, "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession(sessionID); err != nil {
		t.Fatal(err)
	}
	deletion := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete,
		Payload: `{"sync_id":"late-sparse-delete","session_id":"removed-before-prompt-delete","source_inbox_id":"inbox","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatalf("pulled delete after session removal: %v", err)
	}
	owner, err := s.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(owner.PromptTombstones) != 1 || owner.PromptTombstones[0].SyncID != syncID || owner.PromptTombstones[0].Project == nil || *owner.PromptTombstones[0].Project != "alpha" {
		t.Fatalf("owner export lost late prompt delete: %+v", owner.PromptTombstones)
	}
	other, err := s.ExportProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if len(other.PromptTombstones) != 0 {
		t.Fatalf("late prompt delete leaked to other project: %+v", other.PromptTombstones)
	}
	fresh := newTestStore(t)
	if _, err := fresh.Import(owner); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CreateSession(sessionID, "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fresh.AddPromptWithResult(AddPromptParams{SessionID: sessionID, Project: "alpha", SourceInboxID: "inbox", Content: "replay"}); !errors.Is(err, ErrPromptInboxDeleted) {
		t.Fatalf("restoration replay: %v", err)
	}
}

func TestExportProjectLegacyPromptDeleteUsesSessionTombstone(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "legacy-sparse-owner"
	const syncID = "legacy-sparse-key"
	if err := s.CreateSession(sessionID, "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	deletion := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete, Payload: `{"sync_id":"legacy-sparse-key","session_id":"legacy-sparse-owner","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession(sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE prompt_tombstones SET project = NULL WHERE sync_id = ?`, syncID); err != nil {
		t.Fatal(err)
	}
	owner, err := s.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(owner.PromptTombstones) != 1 || owner.PromptTombstones[0].SyncID != syncID || owner.PromptTombstones[0].Project == nil || *owner.PromptTombstones[0].Project != "alpha" {
		t.Fatalf("legacy prompt delete missing resolved owner: %+v", owner.PromptTombstones)
	}
	fresh := newTestStore(t)
	if _, err := fresh.Import(owner); err != nil {
		t.Fatal(err)
	}
	reexported, err := fresh.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(reexported.PromptTombstones) != 1 || reexported.PromptTombstones[0].SyncID != syncID || reexported.PromptTombstones[0].Project == nil || *reexported.PromptTombstones[0].Project != "alpha" {
		t.Fatalf("roundtrip lost legacy prompt delete owner: %+v", reexported.PromptTombstones)
	}
	unscoped, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(unscoped.PromptTombstones) != 1 || unscoped.PromptTombstones[0].Project == nil || *unscoped.PromptTombstones[0].Project != "alpha" {
		t.Fatalf("full export lost legacy tombstone owner: %+v", unscoped.PromptTombstones)
	}
	fullRestore := newTestStore(t)
	if _, err := fullRestore.Import(unscoped); err != nil {
		t.Fatal(err)
	}
	fullOwner, err := fullRestore.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(fullOwner.PromptTombstones) != 1 || fullOwner.PromptTombstones[0].SyncID != syncID || fullOwner.PromptTombstones[0].Project == nil || *fullOwner.PromptTombstones[0].Project != "alpha" {
		t.Fatalf("full export roundtrip lost tombstone owner: %+v", fullOwner.PromptTombstones)
	}
	fullOther, err := fullRestore.ExportProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if len(fullOther.PromptTombstones) != 0 {
		t.Fatalf("full export roundtrip leaked tombstone: %+v", fullOther.PromptTombstones)
	}
	other, err := s.ExportProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if len(other.PromptTombstones) != 0 {
		t.Fatalf("legacy prompt delete leaked to other project: %+v", other.PromptTombstones)
	}
}

func TestPulledSparsePromptDeletePrefersLivePromptProject(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("cross-owner", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	const syncID = "cross-project-prompt"
	upsert := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpUpsert, Payload: `{"sync_id":"cross-project-prompt","session_id":"cross-owner","project":"beta","content":"cross","source_inbox_id":"inbox"}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, upsert); err != nil {
		t.Fatal(err)
	}
	deletion := SyncMutation{Seq: 2, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete, Payload: `{"sync_id":"cross-project-prompt","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deletion); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession("cross-owner"); err != nil {
		t.Fatal(err)
	}
	beta, err := s.ExportProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if len(beta.PromptTombstones) != 1 || beta.PromptTombstones[0].SyncID != syncID || beta.PromptTombstones[0].Project == nil || *beta.PromptTombstones[0].Project != "beta" {
		t.Fatalf("beta lost prompt delete: %+v", beta.PromptTombstones)
	}
	alpha, err := s.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(alpha.PromptTombstones) != 0 {
		t.Fatalf("alpha leaked beta delete: %+v", alpha.PromptTombstones)
	}
}

func TestPulledSparsePromptDeleteRetainsOwnTombstoneProjectWhileSessionLives(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("cross-owner", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	const syncID = "cross-project-repeat"
	for _, mutation := range []SyncMutation{
		{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpUpsert, Payload: `{"sync_id":"cross-project-repeat","session_id":"cross-owner","project":"beta","content":"cross","source_inbox_id":"inbox"}`},
		{Seq: 2, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete, Payload: `{"sync_id":"cross-project-repeat","deleted":true}`},
		{Seq: 3, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete, Payload: `{"sync_id":"cross-project-repeat","session_id":"cross-owner","deleted":true}`},
	} {
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
			t.Fatal(err)
		}
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastPulledSeq != 3 {
		t.Fatalf("cursor=%+v, err=%v", state, err)
	}
	dead, err := s.ListDeferred(ListDeferredOptions{Status: "dead"})
	if err != nil || len(dead) != 0 {
		t.Fatalf("dead letters=%+v, err=%v", dead, err)
	}
	if got := scalarString(t, s, `SELECT project FROM prompt_tombstones WHERE sync_id = 'cross-project-repeat'`); got != "beta" {
		t.Fatalf("tombstone project=%q", got)
	}
	beta, err := s.ExportProject("beta")
	if err != nil || len(beta.PromptTombstones) != 1 || beta.PromptTombstones[0].SyncID != syncID {
		t.Fatalf("beta export=%+v, err=%v", beta, err)
	}
	alpha, err := s.ExportProject("alpha")
	if err != nil || len(alpha.PromptTombstones) != 0 {
		t.Fatalf("alpha export=%+v, err=%v", alpha, err)
	}
}

func TestPulledPromptDeleteQuarantinesInboxWithoutSession(t *testing.T) {
	for _, session := range []string{"", " \t "} {
		t.Run(fmt.Sprintf("session_%q", session), func(t *testing.T) {
			s := newTestStore(t)
			payload := fmt.Sprintf(`{"sync_id":"bad-key","session_id":%q,"source_inbox_id":"inbox","deleted":true}`, session)
			if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "bad-key", Op: SyncOpDelete, Payload: payload}); err != nil {
				t.Fatalf("quarantine invalid inbox identity: %v", err)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "bad-key"); got != 0 {
				t.Fatalf("persisted invalid tombstone: %d", got)
			}
		})
	}
	s := newTestStore(t)
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "legacy-key", Op: SyncOpDelete, Payload: `{"sync_id":"legacy-key","deleted":true}`}); err != nil {
		t.Fatalf("legacy delete: %v", err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "legacy-key"); got != 1 {
		t.Fatalf("legacy tombstone: %d", got)
	}
}

func TestPromptInboxIdentityDeletedPulledBackfill(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("pulled-backfill-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	p := AddPromptParams{SessionID: "pulled-backfill-inbox", Project: "engram", Content: "same", SourceInboxID: "one"}
	id, _, err := s.AddPromptWithResult(p)
	if err != nil {
		t.Fatal(err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, id).Scan(&syncID); err != nil {
		t.Fatal(err)
	}
	deletion := fmt.Sprintf(`{"sync_id":%q,"session_id":"pulled-backfill-inbox","deleted":true}`, syncID)
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: syncID, Op: SyncOpDelete, Payload: deletion}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddPromptWithResult(p); !errors.Is(err, ErrPromptInboxDeleted) {
		t.Fatalf("backfilled deletion: %v", err)
	}
	mutations, err := s.ExportLocalDeleteTombstones("engram")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, mutation := range mutations {
		if mutation.Entity != SyncEntityPrompt || mutation.EntityKey != syncID {
			continue
		}
		var payload syncPromptPayload
		if err := json.Unmarshal([]byte(mutation.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		found = payload.SourceInboxID == "one"
	}
	if !found {
		t.Fatal("backfilled inbox ID missing from delete export")
	}
}

func TestPromptInboxIdentityDeletedEnrollmentBackfill(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("enrollment-deleted-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	id, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "enrollment-deleted-inbox", Project: "engram", Content: "same", SourceInboxID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePrompt(id); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatal(err)
	}
	var payloadJSON string
	err = s.DB().QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND op = ? ORDER BY seq DESC LIMIT 1`, SyncEntityPrompt, SyncOpDelete).Scan(&payloadJSON)
	if err != nil {
		t.Fatal(err)
	}
	var payload syncPromptPayload
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.SourceInboxID != "one" {
		t.Fatalf("backfilled delete inbox ID: %q", payload.SourceInboxID)
	}
}

func TestPromptInboxIdentityDeletedLegacyBackupJSON(t *testing.T) {
	var backup ExportData
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"version":%q,"sessions":[],"observations":[],"prompts":[]}`, currentExportVersion)), &backup); err != nil {
		t.Fatal(err)
	}
	if len(backup.PromptTombstones) != 0 {
		t.Fatalf("unexpected tombstones: %v", backup.PromptTombstones)
	}
	s := newTestStore(t)
	if _, err := s.Import(&backup); err != nil {
		t.Fatal(err)
	}
}

func TestPromptInboxIdentityDeletedLegacyBackup(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-deleted-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	backup := &ExportData{Version: currentExportVersion, PromptTombstones: []PromptTombstone{{SyncID: "legacy-deleted", SessionID: "legacy-deleted-inbox", DeletedAt: Now()}}}
	if _, err := s.Import(backup); err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "legacy-deleted-inbox", Project: "engram", Content: "new", SourceInboxID: "one"}); err != nil || !inserted {
		t.Fatalf("legacy tombstone blocks unrelated ID: %v %v", inserted, err)
	}
}

func TestImportRejectsInboxTombstoneWithoutSessionAtomically(t *testing.T) {
	for _, sessionID := range []string{"", " \t "} {
		t.Run(fmt.Sprintf("session_%q", sessionID), func(t *testing.T) {
			s := newTestStore(t)
			backup := &ExportData{
				Version:          currentExportVersion,
				Sessions:         []Session{{ID: "partial-import-session", Project: "engram", Directory: "/tmp", StartedAt: Now()}},
				PromptTombstones: []PromptTombstone{{SyncID: "invalid-inbox-delete", SessionID: sessionID, SourceInboxID: "inbox-1", DeletedAt: Now()}},
			}
			if _, err := s.Import(backup); err == nil || !strings.Contains(err.Error(), "invalid-inbox-delete") {
				t.Fatalf("import error = %v, want sync ID context", err)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM sessions WHERE id = ?`, "partial-import-session"); got != 0 {
				t.Fatalf("partial session persisted: %d", got)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "invalid-inbox-delete"); got != 0 {
				t.Fatalf("invalid tombstone persisted: %d", got)
			}
		})
	}
}

func TestImportLegacyEmptySessionTombstone(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Import(&ExportData{Version: currentExportVersion, PromptTombstones: []PromptTombstone{{SyncID: "legacy-empty-session", DeletedAt: Now()}}}); err != nil {
		t.Fatal(err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "legacy-empty-session"); got != 1 {
		t.Fatalf("legacy tombstone count = %d, want 1", got)
	}
	backup, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.PromptTombstones) != 1 || backup.PromptTombstones[0].Project == nil || *backup.PromptTombstones[0].Project != "" {
		t.Fatalf("unowned legacy tombstone export: %+v", backup.PromptTombstones)
	}
}

func TestPromptInboxIdentityDeletedBackup(t *testing.T) {
	source := newTestStore(t)
	if err := source.CreateSession("backup-deleted-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	p := AddPromptParams{SessionID: "backup-deleted-inbox", Project: "engram", Content: "same", SourceInboxID: "one"}
	id, _, err := source.AddPromptWithResult(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.DeletePrompt(id); err != nil {
		t.Fatal(err)
	}
	backup, err := source.Export()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(backup)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ExportData
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	restored := newTestStore(t)
	if _, err := restored.Import(&decoded); err != nil {
		t.Fatal(err)
	}
	if id, inserted, err := restored.AddPromptWithResult(p); !errors.Is(err, ErrPromptInboxDeleted) || id != 0 || inserted {
		t.Fatalf("restored replay: %d %v %v", id, inserted, err)
	}
}

func TestPromptInboxIdentityStoreRetryReplaysCompetingWrite(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("retry-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	p := AddPromptParams{SessionID: "retry-inbox", Project: "engram", Content: "attempt", SourceInboxID: "inbox-1"}
	competing, err := sql.Open("sqlite", storeDSN(filepath.Join(s.cfg.DataDir, "engram.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := competing.Close(); err != nil {
			t.Errorf("close competing prompt database: %v", err)
		}
	}()

	originalCommit := s.hooks.commit
	attempts := 0
	var competingID int64
	s.hooks.commit = func(tx *sql.Tx) error {
		attempts++
		if attempts != 1 {
			return originalCommit(tx)
		}
		var pending int
		if err := tx.QueryRow(`SELECT count(*) FROM user_prompts WHERE session_id = ? AND source_inbox_id = ?`, p.SessionID, p.SourceInboxID).Scan(&pending); err != nil {
			return err
		}
		if pending != 1 {
			t.Fatalf("first attempt prompt count = %d, want 1", pending)
		}
		if err := tx.Rollback(); err != nil {
			return err
		}
		res, err := competing.ExecContext(context.Background(),
			`INSERT INTO user_prompts (sync_id, session_id, content, project, source_inbox_id) VALUES (?, ?, ?, ?, ?)`,
			"competing-prompt", p.SessionID, "competing", p.Project, p.SourceInboxID)
		if err != nil {
			return err
		}
		competingID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		return errors.New("database is locked")
	}
	t.Cleanup(func() { s.hooks.commit = originalCommit })

	id, inserted, err := s.AddPromptWithResult(p)
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || id != competingID || inserted {
		t.Fatalf("attempts=%d id=%d competingID=%d inserted=%t; want two attempts, competing ID and false", attempts, id, competingID, inserted)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE session_id='retry-inbox' AND source_inbox_id='inbox-1'`); got != 1 {
		t.Fatalf("persisted prompts = %d, want 1", got)
	}
}

func TestPromptInboxIdentityStoreConcurrentReplay(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("concurrent-inbox", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	enrollTestProject(t, s, "engram")
	const workers = 12
	start := make(chan struct{})
	type result struct {
		id       int64
		inserted bool
		err      error
	}
	results := make(chan result, workers)
	p := AddPromptParams{SessionID: "concurrent-inbox", Project: "engram", Content: "same", SourceInboxID: "shared"}
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			id, inserted, err := s.AddPromptWithResult(p)
			results <- result{id, inserted, err}
		}()
	}
	close(start)
	var first int64
	var inserts int
	for i := 0; i < workers; i++ {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if first == 0 {
			first = r.id
		} else if r.id != first {
			t.Fatalf("concurrent replay returned %d, want %d", r.id, first)
		}
		if r.inserted {
			inserts++
		}
	}
	if inserts != 1 {
		t.Fatalf("inserted %d times, want one", inserts)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = 'prompt'`).Scan(&mutations); err != nil {
		t.Fatal(err)
	}
	if mutations != 1 {
		t.Fatalf("prompt sync mutations = %d, want one", mutations)
	}
}

func TestAddPromptAdoptsUnownedLegacySessionProject(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"null-session", "<NULL>"})

	if _, err := s.AddPrompt(AddPromptParams{SessionID: "null-session", Content: "prompt", Project: "target"}); err != nil {
		t.Fatalf("AddPrompt on unowned legacy session = %v, want success", err)
	}
	if got := sessionProjectOrNull(t, s, "null-session"); got != "target" {
		t.Fatalf("session project = %q, want target", got)
	}

	if _, _, err := s.AddPromptIfMissing(AddPromptParams{SessionID: "null-session", Content: "prompt", Project: "target"}); err != nil {
		t.Fatalf("AddPromptIfMissing on adopted session = %v, want success", err)
	}
}

// Adoption must never create the mirror split: an unowned session that already
// parents a record owned by a different project is genuinely ambiguous, so the
// write is refused rather than guessed.
func TestAddObservationRefusesAdoptionWhenSessionParentsForeignOwnedRecord(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"null-session", "<NULL>"})
	seedForeignOwnedObservation(t, s, "null-session", "other", "foreign")

	_, err := s.AddObservation(AddObservationParams{SessionID: "null-session", Type: "note", Title: "new", Content: "content", Project: "target"})
	if !errors.Is(err, ErrProjectOwnershipAmbiguous) {
		t.Fatalf("AddObservation error = %v, want ErrProjectOwnershipAmbiguous", err)
	}
	if !strings.Contains(err.Error(), "engram projects rescue-ownership") {
		t.Fatalf("error %q must name the concrete repair command", err)
	}
	if got := sessionProjectOrNull(t, s, "null-session"); got != "<NULL>" {
		t.Fatalf("session project = %q, want it left untouched", got)
	}
}

// The residual hard-fail (no project on the request and none derivable from the
// session) must name a repair the operator can actually run.
func TestAddObservationUnownedSessionErrorNamesReachableRepair(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"null-session", "<NULL>"})

	_, err := s.AddObservation(AddObservationParams{SessionID: "null-session", Type: "note", Title: "t", Content: "c"})
	if !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("error = %v, want ErrProjectRequired", err)
	}
	for _, want := range []string{"null-session", "engram projects rescue-ownership"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q must mention %q", err, want)
		}
	}
}

// A legacy NULL project must be readable; otherwise every caller that inspects
// the session before writing dies on an opaque scan error.
func TestGetSessionReadsLegacyNullProject(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"null-session", "<NULL>"})

	sess, err := s.GetSession("null-session")
	if err != nil {
		t.Fatalf("GetSession on legacy NULL project = %v, want success", err)
	}
	if sess.Project != "" {
		t.Fatalf("session project = %q, want empty string for NULL ownership", sess.Project)
	}
}

// Finding 3, mirror direction: the session pass must not move a session out from
// under a record that the record pass will classify as conflicting.
func TestRescueNullProjectOwnershipDoesNotSplitSessionFromForeignOwnedRecord(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"legacy-session", "<NULL>"})
	foreignID := seedForeignOwnedObservation(t, s, "legacy-session", "other", "foreign")

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{
		TargetProject:  "target",
		SessionIDs:     []string{"legacy-session"},
		ObservationIDs: []int64{foreignID},
	})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if got := sessionProjectOrNull(t, s, "legacy-session"); got != "<NULL>" {
		t.Fatalf("session project = %q, want <NULL>: the session must not move away from its foreign-owned record", got)
	}
	if result.RescuedSessions != 0 {
		t.Fatalf("rescued sessions = %d, want 0", result.RescuedSessions)
	}
	if result.Complete {
		t.Fatal("result.Complete = true, want false when records are left behind")
	}
	if len(result.Blocked) == 0 {
		t.Fatal("result.Blocked is empty, want the exact records left behind")
	}
	var sawSession, sawObservation bool
	for _, blocked := range result.Blocked {
		if blocked.Kind == "session" && blocked.ID == "legacy-session" {
			sawSession = true
		}
		if blocked.Kind == "observation" && blocked.OwnedBy == "other" {
			sawObservation = true
		}
	}
	if !sawSession || !sawObservation {
		t.Fatalf("blocked = %#v, want both the session and its foreign-owned observation", result.Blocked)
	}
}

// The safe outcome must remain distinguishable from the partial one.
func TestRescueNullProjectOwnershipReportsCompleteWhenNothingIsLeftBehind(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"legacy-session", "<NULL>"})

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", SessionIDs: []string{"legacy-session"}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if !result.Complete {
		t.Fatalf("result.Complete = false, want true when everything moved: %#v", result)
	}
	if len(result.Blocked) != 0 {
		t.Fatalf("blocked = %#v, want empty", result.Blocked)
	}
}

func TestRescueNullProjectOwnershipRescuesOnlyNullRecordsAndJournalsOnce(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-session", "legacy", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	observationID, err := s.AddObservation(AddObservationParams{SessionID: "legacy-session", Type: "note", Title: "legacy", Content: "content", Project: "legacy"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	promptID, err := s.AddPrompt(AddPromptParams{SessionID: "legacy-session", Content: "prompt", Project: "legacy"})
	if err != nil {
		t.Fatalf("AddPrompt: %v", err)
	}
	if err := s.CreateSession("owned-session", "other", "/tmp"); err != nil {
		t.Fatalf("CreateSession owned: %v", err)
	}
	ownedID, err := s.AddObservation(AddObservationParams{SessionID: "owned-session", Type: "note", Title: "owned", Content: "content", Project: "other"})
	if err != nil {
		t.Fatalf("AddObservation owned: %v", err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`UPDATE sessions SET project = '' WHERE id = ?`, []any{"legacy-session"}},
		{`UPDATE observations SET project = NULL WHERE id = ?`, []any{observationID}},
		{`UPDATE user_prompts SET project = NULL WHERE id = ?`, []any{promptID}},
		{`DELETE FROM sync_mutations WHERE entity_key = (SELECT sync_id FROM observations WHERE id = ?)`, []any{observationID}},
		{`DELETE FROM sync_mutations WHERE entity_key = (SELECT sync_id FROM user_prompts WHERE id = ?)`, []any{promptID}},
	} {
		if _, err := s.DB().Exec(statement.query, statement.args...); err != nil {
			t.Fatalf("seed legacy ownership: %v", err)
		}
	}

	enrollTestProject(t, s, "target")
	params := ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{observationID, ownedID}, PromptIDs: []int64{promptID}}
	result, err := s.RescueNullProjectOwnership(params)
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	// The unowned session moves with its two records; the owned record stays put
	// because its own session belongs to another project.
	if result.Rescued() != 3 || result.RescuedSessions != 1 || result.ConflictingRecords != 1 || !result.Journaled {
		t.Fatalf("unexpected rescue result: %#v", result)
	}
	for _, query := range []string{
		`SELECT project FROM sessions WHERE id = 'legacy-session'`,
		`SELECT project FROM observations WHERE id = ` + fmt.Sprint(observationID),
		`SELECT project FROM user_prompts WHERE id = ` + fmt.Sprint(promptID),
	} {
		var project string
		if err := s.DB().QueryRow(query).Scan(&project); err != nil || project != "target" {
			t.Fatalf("rescued project query %q = %q, %v", query, project, err)
		}
	}
	var ownedProject string
	if err := s.DB().QueryRow(`SELECT project FROM observations WHERE id = ?`, ownedID).Scan(&ownedProject); err != nil || ownedProject != "other" {
		t.Fatalf("owned record changed to %q, err=%v", ownedProject, err)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = 'target'`).Scan(&mutations); err != nil || mutations != 3 {
		t.Fatalf("target mutations = %d, err=%v, want 3", mutations, err)
	}

	again, err := s.RescueNullProjectOwnership(params)
	if err != nil {
		t.Fatalf("repeat rescue: %v", err)
	}
	if again.Rescued() != 0 || again.ConflictingRecords != 1 || again.SkippedRecords != 2 || !again.Journaled {
		t.Fatalf("repeat rescue result = %#v", again)
	}
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = 'target'`).Scan(&mutations); err != nil || mutations != 3 {
		t.Fatalf("repeat target mutations = %d, err=%v, want 3", mutations, err)
	}
}

func TestRescueNullProjectOwnershipReplacesStaleAcknowledgedJournal(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-session", "legacy", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "legacy-session", Type: "note", Title: "legacy", Content: "content", Project: "legacy"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, id).Scan(&syncID); err != nil {
		t.Fatalf("read observation sync id: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE observations SET project = NULL WHERE id = ?`, id); err != nil {
		t.Fatalf("seed NULL ownership: %v", err)
	}
	// The parent session is unowned too, so the rescue is allowed to move both.
	if _, err := s.DB().Exec(`UPDATE sessions SET project = '' WHERE id = ?`, "legacy-session"); err != nil {
		t.Fatalf("seed unowned parent session: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sync_mutations SET project = 'stale', payload = '{"project":"stale"}', acked_at = datetime('now') WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, syncID); err != nil {
		t.Fatalf("seed stale journal: %v", err)
	}
	enrollTestProject(t, s, "target")
	params := ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{id}}
	result, err := s.RescueNullProjectOwnership(params)
	if err != nil || !result.Journaled {
		t.Fatalf("rescue result = %#v, err=%v", result, err)
	}
	assertCanonical := func() {
		t.Helper()
		var pending int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ? AND project = 'target' AND acked_at IS NULL AND json_extract(payload, '$.project') = 'target'`, SyncEntityObservation, syncID, SyncOpUpsert).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("canonical pending mutations = %d, err=%v, want 1", pending, err)
		}
	}
	assertCanonical()
	if _, err := s.RescueNullProjectOwnership(params); err != nil {
		t.Fatalf("repeat rescue: %v", err)
	}
	assertCanonical()
}

func TestRescueNullProjectOwnershipEnqueuesDeleteDespitePendingOppositeOperation(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "legacy")
	if err := s.CreateSession("legacy-session", "legacy", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "legacy-session", Type: "note", Title: "legacy", Content: "content", Project: "legacy"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	var syncID string
	if err := s.DB().QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, id).Scan(&syncID); err != nil {
		t.Fatalf("read observation sync id: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE observations SET project = NULL, deleted_at = datetime('now') WHERE id = ?`, id); err != nil {
		t.Fatalf("seed soft-deleted NULL ownership: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET project = '' WHERE id = ?`, "legacy-session"); err != nil {
		t.Fatalf("seed unowned parent session: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sync_mutations SET project = 'target', payload = json_set(payload, '$.project', 'target') WHERE entity = ? AND entity_key = ? AND op = ?`, SyncEntityObservation, syncID, SyncOpUpsert); err != nil {
		t.Fatalf("seed pending opposite mutation: %v", err)
	}

	enrollTestProject(t, s, "target")
	params := ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{id}}
	assertCanonicalDelete := func() {
		t.Helper()
		var deletes int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ? AND project = 'target' AND acked_at IS NULL AND json_extract(payload, '$.project') = 'target'`, SyncEntityObservation, syncID, SyncOpDelete).Scan(&deletes); err != nil || deletes != 1 {
			t.Fatalf("canonical pending deletes = %d, err=%v, want 1", deletes, err)
		}
	}

	result, err := s.RescueNullProjectOwnership(params)
	if err != nil || !result.Journaled {
		t.Fatalf("rescue result = %#v, err=%v", result, err)
	}
	assertCanonicalDelete()
	result, err = s.RescueNullProjectOwnership(params)
	if err != nil || !result.Journaled {
		t.Fatalf("repeat rescue result = %#v, err=%v", result, err)
	}
	assertCanonicalDelete()
}

func TestRescueNullProjectOwnershipRollsBackWhenJournalEnqueueFails(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "target")
	if err := s.CreateSession("legacy-session", "legacy", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "legacy-session", Type: "note", Title: "legacy", Content: "content", Project: "legacy"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE observations SET project = NULL WHERE id = ?`, id); err != nil {
		t.Fatalf("seed legacy observation ownership: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET project = '' WHERE id = ?`, "legacy-session"); err != nil {
		t.Fatalf("seed unowned parent session: %v", err)
	}
	if _, err := s.DB().Exec(`DELETE FROM sync_mutations WHERE entity_key = (SELECT sync_id FROM observations WHERE id = ?)`, id); err != nil {
		t.Fatalf("seed legacy observation: %v", err)
	}
	originalExec := s.hooks.exec
	s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
		if strings.Contains(query, "INSERT INTO sync_mutations") {
			return nil, errors.New("journal unavailable")
		}
		return originalExec(db, query, args...)
	}
	t.Cleanup(func() { s.hooks.exec = originalExec })
	if _, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{id}}); err == nil {
		t.Fatal("expected journal failure")
	}
	var project sql.NullString
	if err := s.DB().QueryRow(`SELECT project FROM observations WHERE id = ?`, id).Scan(&project); err != nil {
		t.Fatalf("read rolled back observation: %v", err)
	}
	if project.Valid {
		t.Fatalf("ownership persisted after rollback: %q", project.String)
	}
}

// seedUnownedObservationTx inserts an observation whose ownership is NULL under
// an existing session, mirroring rows written before project identity was
// mandatory.
func seedUnownedObservation(t *testing.T, s *Store, sessionID, syncID, title string) int64 {
	t.Helper()
	res, err := s.DB().Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope) VALUES (?, ?, 'note', ?, 'content', NULL, 'project')`,
		syncID, sessionID, title,
	)
	if err != nil {
		t.Fatalf("seed unowned observation: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("read seeded observation id: %v", err)
	}
	return id
}

func assertNoBlankOwnedMutations(t *testing.T, s *Store) {
	t.Helper()
	var blank int
	if err := s.DB().QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE ifnull(project, '') = '' OR ifnull(json_extract(payload, '$.project'), '') = ''`,
	).Scan(&blank); err != nil {
		t.Fatalf("count blank-owned mutations: %v", err)
	}
	if blank != 0 {
		t.Fatalf("blank-owned sync mutations = %d, want 0", blank)
	}
}

func TestRescueNullProjectOwnershipMovesDependentSessionOwnershipAtomically(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t, legacySession{"legacy-session", "<NULL>"})
	enrollTestProject(t, s, "target")
	observationID := seedUnownedObservation(t, s, "legacy-session", "obs-legacy", "legacy")

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{observationID}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.RescuedObservations != 1 || result.RescuedSessions != 1 || !result.Journaled {
		t.Fatalf("rescue result = %#v, want the dependent session rescued alongside the observation", result)
	}
	var sessionProject string
	if err := s.DB().QueryRow(`SELECT ifnull(project, '') FROM sessions WHERE id = ?`, "legacy-session").Scan(&sessionProject); err != nil || sessionProject != "target" {
		t.Fatalf("dependent session project = %q, err=%v, want target", sessionProject, err)
	}
	var sessionMutations int
	if err := s.DB().QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND project = 'target' AND acked_at IS NULL`,
		SyncEntitySession, "legacy-session",
	).Scan(&sessionMutations); err != nil || sessionMutations != 1 {
		t.Fatalf("dependent session mutations = %d, err=%v, want 1", sessionMutations, err)
	}
	assertNoBlankOwnedMutations(t, s)
}

func TestRescueNullProjectOwnershipMovesBlankOwnedDependentSessionAtomically(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("blank-session", "legacy", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	observationID := seedUnownedObservation(t, s, "blank-session", "obs-blank", "blank")
	if _, err := s.DB().Exec(`UPDATE sessions SET project = '' WHERE id = ?`, "blank-session"); err != nil {
		t.Fatalf("seed blank session ownership: %v", err)
	}
	if _, err := s.DB().Exec(`DELETE FROM sync_mutations`); err != nil {
		t.Fatalf("clear seeded journal: %v", err)
	}

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{observationID}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.RescuedObservations != 1 || result.RescuedSessions != 1 {
		t.Fatalf("rescue result = %#v, want the blank-owned session rescued alongside the observation", result)
	}
	var sessionProject string
	if err := s.DB().QueryRow(`SELECT project FROM sessions WHERE id = ?`, "blank-session").Scan(&sessionProject); err != nil || sessionProject != "target" {
		t.Fatalf("blank session project = %q, err=%v, want target", sessionProject, err)
	}
	assertNoBlankOwnedMutations(t, s)
}

func TestRescueNullProjectOwnershipRefusesRecordsOwnedByAnotherSessionProject(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("other-session", "other", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	observationID := seedUnownedObservation(t, s, "other-session", "obs-other", "other")
	promptID, err := s.AddPrompt(AddPromptParams{SessionID: "other-session", Content: "prompt", Project: "other"})
	if err != nil {
		t.Fatalf("AddPrompt: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE user_prompts SET project = NULL WHERE id = ?`, promptID); err != nil {
		t.Fatalf("seed unowned prompt: %v", err)
	}

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{
		TargetProject:  "target",
		ObservationIDs: []int64{observationID},
		PromptIDs:      []int64{promptID},
	})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.Rescued() != 0 || result.ConflictingRecords != 2 {
		t.Fatalf("rescue result = %#v, want both records reported as conflicting", result)
	}
	for _, query := range []string{
		`SELECT project FROM observations WHERE id = ?`,
		`SELECT project FROM user_prompts WHERE id = ?`,
	} {
		id := any(observationID)
		if strings.Contains(query, "user_prompts") {
			id = promptID
		}
		var project sql.NullString
		if err := s.DB().QueryRow(query, id).Scan(&project); err != nil {
			t.Fatalf("read record ownership: %v", err)
		}
		if project.Valid {
			t.Fatalf("record moved without its session: %q", project.String)
		}
	}
	var sessionProject string
	if err := s.DB().QueryRow(`SELECT project FROM sessions WHERE id = ?`, "other-session").Scan(&sessionProject); err != nil || sessionProject != "other" {
		t.Fatalf("session project = %q, err=%v, want other", sessionProject, err)
	}
}

// TestRescueNullProjectOwnershipJournalsOrgOnRescuedObservation is a
// regression test for #776: enqueueRescuedProjectMutationsTx used a
// hand-rolled SELECT/Scan pair (not observationSelectColumns/
// scanObservationRow) that never learned about the org column, so a rescued
// observation's org silently dropped out of the journaled sync mutation.
func TestRescueNullProjectOwnershipJournalsOrgOnRescuedObservation(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "target")
	if err := s.CreateSession("legacy-session", "legacy", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	observationID, err := s.AddObservation(AddObservationParams{
		SessionID: "legacy-session",
		Type:      "note",
		Title:     "legacy org obs",
		Content:   "content",
		Project:   "legacy",
		Org:       "acme-corp",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`UPDATE sessions SET project = '' WHERE id = ?`, []any{"legacy-session"}},
		{`UPDATE observations SET project = NULL WHERE id = ?`, []any{observationID}},
		{`DELETE FROM sync_mutations WHERE entity_key = (SELECT sync_id FROM observations WHERE id = ?)`, []any{observationID}},
	} {
		if _, err := s.DB().Exec(statement.query, statement.args...); err != nil {
			t.Fatalf("seed legacy ownership: %v", err)
		}
	}

	result, err := s.RescueNullProjectOwnership(ProjectRescueParams{TargetProject: "target", ObservationIDs: []int64{observationID}})
	if err != nil {
		t.Fatalf("RescueNullProjectOwnership: %v", err)
	}
	if result.Rescued() != 2 || !result.Journaled { // observation + its unowned session
		t.Fatalf("unexpected rescue result: %#v", result)
	}

	var syncID, payloadJSON string
	if err := s.DB().QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, observationID).Scan(&syncID); err != nil {
		t.Fatalf("read rescued sync_id: %v", err)
	}
	if err := s.DB().QueryRow(
		`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ? ORDER BY seq DESC LIMIT 1`,
		SyncEntityObservation, syncID,
	).Scan(&payloadJSON); err != nil {
		t.Fatalf("read journaled mutation payload: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		t.Fatalf("decode journaled payload: %v", err)
	}
	if payload["org"] != "acme-corp" {
		t.Fatalf("expected journaled payload org=acme-corp, got %#v (payload=%s)", payload["org"], payloadJSON)
	}
}

func TestEnqueueMissingLocalMutationRefusesBlankOwnedSession(t *testing.T) {
	s := newTestStore(t)
	err := s.withTx(func(tx *sql.Tx) error {
		_, enqueueErr := s.enqueueMissingLocalMutationTx(tx, SyncEntitySession, "blank-session", syncSessionPayload{ID: "blank-session", Directory: "/tmp"})
		return enqueueErr
	})
	if !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("enqueue blank-owned session error = %v, want ErrProjectRequired", err)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ?`, SyncEntitySession).Scan(&mutations); err != nil || mutations != 0 {
		t.Fatalf("journaled blank-owned session mutations = %d, err=%v, want 0", mutations, err)
	}
}

func TestPersistenceRoutesTruncateContentAtUTF8Boundary(t *testing.T) {
	const (
		content = "a😀z"
		marker  = "... [truncated]"
		want    = "a" + marker
	)

	for _, tc := range []struct {
		name  string
		write func(*Store) (string, error)
	}{
		{
			name: "add observation",
			write: func(s *Store) (string, error) {
				id, err := s.AddObservation(AddObservationParams{SessionID: "s1", Type: "bugfix", Title: "title", Content: content, Project: "engram", Scope: "project"})
				if err != nil {
					return "", err
				}
				obs, err := s.GetObservation(id)
				if err != nil {
					return "", err
				}
				return obs.Content, nil
			},
		},
		{
			name: "add prompt",
			write: func(s *Store) (string, error) {
				if _, err := s.AddPrompt(AddPromptParams{SessionID: "s1", Content: content, Project: "engram"}); err != nil {
					return "", err
				}
				prompts, err := s.RecentPrompts("engram", 1)
				if err != nil {
					return "", err
				}
				return prompts[0].Content, nil
			},
		},
		{
			name: "add prompt if missing",
			write: func(s *Store) (string, error) {
				if _, _, err := s.AddPromptIfMissing(AddPromptParams{SessionID: "s1", Content: content, Project: "engram"}); err != nil {
					return "", err
				}
				prompts, err := s.RecentPrompts("engram", 1)
				if err != nil {
					return "", err
				}
				return prompts[0].Content, nil
			},
		},
		{
			name: "update observation",
			write: func(s *Store) (string, error) {
				id, err := s.AddObservation(AddObservationParams{SessionID: "s1", Type: "bugfix", Title: "title", Content: "original", Project: "engram", Scope: "project"})
				if err != nil {
					return "", err
				}
				updatedContent := content
				obs, err := s.UpdateObservation(id, UpdateObservationParams{Content: &updatedContent})
				if err != nil {
					return "", err
				}
				return obs.Content, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			s.cfg.MaxObservationLength = 3
			if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
				t.Fatalf("create session: %v", err)
			}

			got, err := tc.write(s)
			if err != nil {
				t.Fatalf("persist content: %v", err)
			}
			if got != want {
				t.Fatalf("persisted content = %q, want %q", got, want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("persisted invalid UTF-8: %q", got)
			}
		})
	}
}

type fakeRows struct {
	next     []bool
	scanErr  error
	err      error
	closeErr error
	closed   bool
}

func (f *fakeRows) Next() bool {
	if len(f.next) == 0 {
		return false
	}
	v := f.next[0]
	f.next = f.next[1:]
	return v
}

func (f *fakeRows) Scan(dest ...any) error {
	return f.scanErr
}

func (f *fakeRows) Err() error {
	return f.err
}

func (f *fakeRows) Close() error {
	f.closed = true
	return f.closeErr
}

func TestAddObservationDeduplicatesWithinWindow(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "Fixed tokenizer",
		Content:   "Normalized tokenizer panic on edge case",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add first observation: %v", err)
	}

	secondID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "Fixed tokenizer",
		Content:   "normalized   tokenizer panic on EDGE case",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add duplicate observation: %v", err)
	}

	if firstID != secondID {
		t.Fatalf("expected duplicate to reuse same id, got %d and %d", firstID, secondID)
	}

	obs, err := s.GetObservation(firstID)
	if err != nil {
		t.Fatalf("get deduped observation: %v", err)
	}
	if obs.DuplicateCount != 2 {
		t.Fatalf("expected duplicate_count=2, got %d", obs.DuplicateCount)
	}
}

// TestAddObservationDeduplicatesSeparatelyPerOrg is a regression test for
// #776: the dedupe window match (normalized_hash + project + scope + type +
// title) did not include org, so two otherwise-identical observations saved
// under different orgs collapsed into a single row and silently dropped the
// second org. Identical content in different orgs must dedupe independently,
// the same way it already dedupes independently per project and per scope.
func TestAddObservationDeduplicatesSeparatelyPerOrg(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	acmeID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "Fixed tokenizer",
		Content:   "Normalized tokenizer panic on edge case",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
	})
	if err != nil {
		t.Fatalf("add acme observation: %v", err)
	}

	globexID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "Fixed tokenizer",
		Content:   "Normalized tokenizer panic on edge case",
		Project:   "engram",
		Scope:     "project",
		Org:       "globex-inc",
	})
	if err != nil {
		t.Fatalf("add globex observation: %v", err)
	}

	if acmeID == globexID {
		t.Fatalf("expected identical content in different orgs to stay separate, both got id %d", acmeID)
	}

	acmeObs, err := s.GetObservation(acmeID)
	if err != nil {
		t.Fatalf("get acme observation: %v", err)
	}
	if acmeObs.DuplicateCount != 1 {
		t.Fatalf("expected acme observation duplicate_count=1 (not merged), got %d", acmeObs.DuplicateCount)
	}
	if acmeObs.Org == nil || *acmeObs.Org != "acme-corp" {
		t.Fatalf("expected acme observation org=acme-corp, got %#v", acmeObs.Org)
	}

	globexObs, err := s.GetObservation(globexID)
	if err != nil {
		t.Fatalf("get globex observation: %v", err)
	}
	if globexObs.DuplicateCount != 1 {
		t.Fatalf("expected globex observation duplicate_count=1 (not merged), got %d", globexObs.DuplicateCount)
	}
	if globexObs.Org == nil || *globexObs.Org != "globex-inc" {
		t.Fatalf("expected globex observation org=globex-inc, got %#v", globexObs.Org)
	}

	// A true duplicate within the SAME org must still dedupe as before.
	repeatID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "Fixed tokenizer",
		Content:   "normalized   tokenizer panic on EDGE case",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
	})
	if err != nil {
		t.Fatalf("add repeat acme observation: %v", err)
	}
	if repeatID != acmeID {
		t.Fatalf("expected same-org duplicate to reuse id %d, got %d", acmeID, repeatID)
	}
	acmeObs, err = s.GetObservation(acmeID)
	if err != nil {
		t.Fatalf("get acme observation after repeat: %v", err)
	}
	if acmeObs.DuplicateCount != 2 {
		t.Fatalf("expected acme observation duplicate_count=2 after same-org repeat, got %d", acmeObs.DuplicateCount)
	}
}

func TestObservationWritesStoreProjectAsText(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-project-storage", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-project-storage", Type: "bugfix", Title: "Store project as text", Content: "Project storage must be text", Project: "engram", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	var storageClass string
	if err := s.db.QueryRow(`SELECT typeof(project) FROM observations WHERE id = ?`, id).Scan(&storageClass); err != nil {
		t.Fatalf("read project storage class: %v", err)
	}
	if storageClass != "text" {
		t.Fatalf("project storage class = %q, want text", storageClass)
	}
}

func TestUpdateObservationPreservesProjectAsTextAndProjectVisibility(t *testing.T) {
	s := newTestStore(t)
	project := "engram"
	if err := s.CreateSession("s-update-project-storage", project, "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-update-project-storage", Type: "bugfix", Title: "Store project as text", Content: "Project storage must remain text", Project: project, Scope: "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	updatedTitle := "Updated project storage as text"
	updated, err := s.UpdateObservation(id, UpdateObservationParams{Title: &updatedTitle, Project: &project})
	if err != nil {
		t.Fatalf("update observation: %v", err)
	}
	if updated.Title != updatedTitle {
		t.Fatalf("updated title = %q, want %q", updated.Title, updatedTitle)
	}
	if updated.Project == nil || *updated.Project != project {
		t.Fatalf("updated project = %v, want %q", updated.Project, project)
	}

	var storedProject, storageClass string
	if err := s.db.QueryRow(`SELECT project, typeof(project) FROM observations WHERE id = ?`, id).Scan(&storedProject, &storageClass); err != nil {
		t.Fatalf("read updated project storage: %v", err)
	}
	if storedProject != project {
		t.Fatalf("stored project = %q, want %q", storedProject, project)
	}
	if storageClass != "text" {
		t.Fatalf("project storage class = %q, want text", storageClass)
	}

	observations, err := s.RecentObservations(project, "project", 10)
	if err != nil {
		t.Fatalf("list project observations: %v", err)
	}
	if len(observations) != 1 || observations[0].ID != id {
		t.Fatalf("project observations = %+v, want observation %d", observations, id)
	}
}

func TestAddObservationRejectsBlankTitleBeforePersistenceAndSync(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-admission", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	seedID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-admission",
		Type:      "decision",
		Title:     "Existing title",
		Content:   "Existing content",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/admission",
	})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}

	var observationsBefore, mutationsBefore int
	if err := s.db.QueryRow(`SELECT count(*) FROM observations`).Scan(&observationsBefore); err != nil {
		t.Fatalf("count observations before invalid write: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsBefore); err != nil {
		t.Fatalf("count sync mutations before invalid write: %v", err)
	}

	_, err = s.AddObservation(AddObservationParams{
		SessionID: "s-admission",
		Type:      "decision",
		Title:     " \t\n ",
		Content:   "Replacement content",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/admission",
	})
	if !errors.Is(err, ErrObservationTitleRequired) {
		t.Fatalf("expected ErrObservationTitleRequired, got %v", err)
	}

	var observationsAfter, mutationsAfter int
	if err := s.db.QueryRow(`SELECT count(*) FROM observations`).Scan(&observationsAfter); err != nil {
		t.Fatalf("count observations after invalid write: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsAfter); err != nil {
		t.Fatalf("count sync mutations after invalid write: %v", err)
	}
	if observationsAfter != observationsBefore || mutationsAfter != mutationsBefore {
		t.Fatalf("invalid observation changed persistence: observations %d->%d, mutations %d->%d", observationsBefore, observationsAfter, mutationsBefore, mutationsAfter)
	}

	seed, err := s.GetObservation(seedID)
	if err != nil {
		t.Fatalf("get seeded observation: %v", err)
	}
	if seed.Title != "Existing title" || seed.Content != "Existing content" {
		t.Fatalf("invalid topic-key upsert changed existing observation: %#v", seed)
	}
}

func TestUpdateObservationRejectsBlankTitleBeforePersistenceAndSync(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-update-admission", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-update-admission",
		Type:      "decision",
		Title:     "Original title",
		Content:   "Original content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}

	var mutationsBefore int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsBefore); err != nil {
		t.Fatalf("count sync mutations before invalid update: %v", err)
	}

	blankTitle := " \t\n "
	_, err = s.UpdateObservation(id, UpdateObservationParams{Title: &blankTitle})
	if !errors.Is(err, ErrObservationTitleRequired) {
		t.Fatalf("expected ErrObservationTitleRequired, got %v", err)
	}

	var mutationsAfter int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsAfter); err != nil {
		t.Fatalf("count sync mutations after invalid update: %v", err)
	}
	if mutationsAfter != mutationsBefore {
		t.Fatalf("invalid observation update enqueued a sync mutation: %d->%d", mutationsBefore, mutationsAfter)
	}

	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("get seeded observation: %v", err)
	}
	if obs.Title != "Original title" {
		t.Fatalf("invalid update changed title to %q", obs.Title)
	}
}

func TestAddObservationRejectsBlankContentBeforePersistenceAndSync(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-content-admission", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	seedID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-content-admission",
		Type:      "decision",
		Title:     "Existing title",
		Content:   "Existing content",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/content-admission",
	})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}

	var observationsBefore, mutationsBefore int
	if err := s.db.QueryRow(`SELECT count(*) FROM observations`).Scan(&observationsBefore); err != nil {
		t.Fatalf("count observations before invalid write: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsBefore); err != nil {
		t.Fatalf("count sync mutations before invalid write: %v", err)
	}

	_, err = s.AddObservation(AddObservationParams{
		SessionID: "s-content-admission",
		Type:      "decision",
		Title:     "Replacement title",
		Content:   " \t\n ",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/content-admission",
	})
	if !errors.Is(err, ErrObservationContentRequired) {
		t.Fatalf("expected ErrObservationContentRequired, got %v", err)
	}

	var observationsAfter, mutationsAfter int
	if err := s.db.QueryRow(`SELECT count(*) FROM observations`).Scan(&observationsAfter); err != nil {
		t.Fatalf("count observations after invalid write: %v", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsAfter); err != nil {
		t.Fatalf("count sync mutations after invalid write: %v", err)
	}
	if observationsAfter != observationsBefore || mutationsAfter != mutationsBefore {
		t.Fatalf("invalid observation changed persistence: observations %d->%d, mutations %d->%d", observationsBefore, observationsAfter, mutationsBefore, mutationsAfter)
	}

	seed, err := s.GetObservation(seedID)
	if err != nil {
		t.Fatalf("get seeded observation: %v", err)
	}
	if seed.Title != "Existing title" || seed.Content != "Existing content" {
		t.Fatalf("invalid topic-key upsert changed existing observation: %#v", seed)
	}
}

func TestUpdateObservationRejectsBlankContentBeforePersistenceAndSync(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-update-content-admission", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-update-content-admission",
		Type:      "decision",
		Title:     "Original title",
		Content:   "Original content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("seed observation: %v", err)
	}

	var mutationsBefore int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsBefore); err != nil {
		t.Fatalf("count sync mutations before invalid update: %v", err)
	}

	blankContent := " \t\n "
	_, err = s.UpdateObservation(id, UpdateObservationParams{Content: &blankContent})
	if !errors.Is(err, ErrObservationContentRequired) {
		t.Fatalf("expected ErrObservationContentRequired, got %v", err)
	}

	var mutationsAfter int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsAfter); err != nil {
		t.Fatalf("count sync mutations after invalid update: %v", err)
	}
	if mutationsAfter != mutationsBefore {
		t.Fatalf("invalid observation update enqueued a sync mutation: %d->%d", mutationsBefore, mutationsAfter)
	}

	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("get seeded observation: %v", err)
	}
	if obs.Content != "Original content" {
		t.Fatalf("invalid update changed content to %q", obs.Content)
	}
}

func TestUpdateObservationFindReplace(t *testing.T) {
	newObservation := func(t *testing.T, content string, max int) (*Store, int64) {
		t.Helper()
		s := newTestStore(t)
		if max > 0 {
			s.cfg.MaxObservationLength = max
		}
		if err := s.CreateSession("s-find-replace", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if err := s.EnrollProject("engram"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "s-find-replace", Type: "note", Title: "Original", Content: content, Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatalf("add observation: %v", err)
		}
		return s, id
	}
	params := func(t *testing.T, body string) UpdateObservationParams {
		t.Helper()
		var p UpdateObservationParams
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("decode update params: %v", err)
		}
		return p
	}
	mutationCount := func(t *testing.T, s *Store) int {
		t.Helper()
		var count int
		if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&count); err != nil {
			t.Fatalf("count sync mutations: %v", err)
		}
		return count
	}

	t.Run("rejects incomplete pairs and content conflicts without side effects", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want error
		}{
			{`{"find":"old"}`, ErrObservationFindReplacePairRequired},
			{`{"replace":"new"}`, ErrObservationFindReplacePairRequired},
			{`{"find":"old","replace":"new","content":"replacement"}`, ErrObservationFindReplaceContentConflict},
		} {
			s, id := newObservation(t, "old value", 0)
			before, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get observation before update: %v", err)
			}
			mutationsBefore := mutationCount(t, s)
			if _, err := s.UpdateObservation(id, params(t, tc.body)); !errors.Is(err, tc.want) {
				t.Fatalf("UpdateObservation(%s) error = %v, want %v", tc.body, err, tc.want)
			}
			after, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get observation after rejected update: %v", err)
			}
			if after.Content != before.Content || after.RevisionCount != before.RevisionCount || mutationCount(t, s) != mutationsBefore {
				t.Fatalf("rejected update changed observation or sync state: before=%#v after=%#v", before, after)
			}
		}
	})

	t.Run("replaces literal case-sensitive occurrences globally", func(t *testing.T) {
		s, id := newObservation(t, "go Go go café", 0)
		before, _ := s.GetObservation(id)
		mutationsBefore := mutationCount(t, s)
		updated, err := s.UpdateObservation(id, params(t, `{"find":"go","replace":"X"}`))
		if err != nil {
			t.Fatalf("replace content: %v", err)
		}
		if updated.Content != "X Go X café" {
			t.Fatalf("content = %q, want literal case-sensitive replacement", updated.Content)
		}
		if updated.RevisionCount != before.RevisionCount+1 || mutationCount(t, s) != mutationsBefore+1 {
			t.Fatalf("successful replacement did not update exactly once: before=%#v after=%#v", before, updated)
		}
		var hash string
		if err := s.DB().QueryRow(`SELECT normalized_hash FROM observations WHERE id = ?`, id).Scan(&hash); err != nil {
			t.Fatalf("read normalized hash: %v", err)
		}
		if hash != hashNormalized(updated.Content) {
			t.Fatalf("normalized hash = %q, want hash of replacement content", hash)
		}
		utf8Updated, err := s.UpdateObservation(id, params(t, `{"find":"café","replace":"té"}`))
		if err != nil || utf8Updated.Content != "X Go X té" {
			t.Fatalf("UTF-8 literal replacement = %#v, err=%v", utf8Updated, err)
		}
	})

	t.Run("content no-ops preserve observation and sync state", func(t *testing.T) {
		for _, body := range []string{`{"find":"","replace":"X"}`, `{"find":"absent","replace":"X"}`, `{"find":"value","replace":" value "}`} {
			s, id := newObservation(t, "value", 0)
			before, _ := s.GetObservation(id)
			mutationsBefore := mutationCount(t, s)
			updated, err := s.UpdateObservation(id, params(t, body))
			if err != nil {
				t.Fatalf("no-op replacement %s: %v", body, err)
			}
			if updated.Content != before.Content || updated.RevisionCount != before.RevisionCount || updated.UpdatedAt != before.UpdatedAt || mutationCount(t, s) != mutationsBefore {
				t.Fatalf("replacement no-op changed state: before=%#v after=%#v", before, updated)
			}
		}
	})

	t.Run("metadata still updates when replacement is a content no-op", func(t *testing.T) {
		s, id := newObservation(t, "value", 0)
		before, _ := s.GetObservation(id)
		mutationsBefore := mutationCount(t, s)
		updated, err := s.UpdateObservation(id, params(t, `{"find":"absent","replace":"X","title":"Updated"}`))
		if err != nil {
			t.Fatalf("update metadata with no-op replacement: %v", err)
		}
		if updated.Content != before.Content || updated.Title != "Updated" || updated.RevisionCount != before.RevisionCount+1 || mutationCount(t, s) != mutationsBefore+1 {
			t.Fatalf("metadata update semantics changed: before=%#v after=%#v", before, updated)
		}
	})

	t.Run("redacts private tags and rejects normalized-empty results", func(t *testing.T) {
		s, id := newObservation(t, "start target end", 0)
		updated, err := s.UpdateObservation(id, params(t, `{"find":"target","replace":"<private>secret</private>"}`))
		if err != nil {
			t.Fatalf("replace private tag: %v", err)
		}
		if updated.Content != "start [REDACTED] end" {
			t.Fatalf("private replacement content = %q", updated.Content)
		}
		if _, err := s.UpdateObservation(id, params(t, `{"find":"start [REDACTED] end","replace":"  "}`)); err == nil {
			t.Fatal("normalized-empty replacement succeeded")
		}
	})

	t.Run("bounds inputs and output growth", func(t *testing.T) {
		s, id := newObservation(t, "aa", 8)
		tooLong := strings.Repeat("x", 9)
		if _, err := s.UpdateObservation(id, params(t, fmt.Sprintf(`{"find":%q,"replace":"x"}`, tooLong))); !errors.Is(err, ErrObservationFindReplaceInputTooLarge) {
			t.Fatalf("oversized find error = %v", err)
		}
		if _, err := s.UpdateObservation(id, params(t, fmt.Sprintf(`{"find":"a","replace":%q}`, tooLong))); !errors.Is(err, ErrObservationFindReplaceInputTooLarge) {
			t.Fatalf("oversized replace error = %v", err)
		}
		if _, err := s.UpdateObservation(id, params(t, `{"find":"a","replace":"12345"}`)); !errors.Is(err, ErrObservationFindReplaceResultTooLarge) {
			t.Fatalf("oversized replacement result error = %v", err)
		}
	})

	t.Run("preserves recognized marker and rejects oversized legacy content", func(t *testing.T) {
		s, id := newObservation(t, "prefix target "+strings.Repeat("z", 20), 20)
		before, _ := s.GetObservation(id)
		updated, err := s.UpdateObservation(id, params(t, `{"find":"target","replace":"fixed"}`))
		if err != nil {
			t.Fatalf("replace marked content: %v", err)
		}
		marker := "... [truncated]"
		want := strings.ReplaceAll(strings.TrimSuffix(before.Content, marker), "target", "fixed") + marker
		if updated.Content != want {
			t.Fatalf("marked replacement = %q, want %q", updated.Content, want)
		}
		if _, err := s.DB().Exec(`UPDATE observations SET content = ? WHERE id = ?`, strings.Repeat("legacy ", 5), id); err != nil {
			t.Fatalf("seed legacy oversized content: %v", err)
		}
		if _, err := s.UpdateObservation(id, params(t, `{"find":"legacy","replace":"modern"}`)); !errors.Is(err, ErrObservationFindReplaceLegacyContentLarge) {
			t.Fatalf("oversized legacy replacement error = %v", err)
		}
	})

	t.Run("reserves markers across configuration changes", func(t *testing.T) {
		t.Run("raised limit cannot replace the marker", func(t *testing.T) {
			s, id := newObservation(t, "prefix target "+strings.Repeat("z", 20), 20)
			before, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get marked observation: %v", err)
			}
			if !strings.HasSuffix(before.Content, observationTruncationMarker) {
				t.Fatalf("seed content missing marker: %q", before.Content)
			}
			s.cfg.MaxObservationLength = len(before.Content) + 1
			mutationsBefore := mutationCount(t, s)
			unchanged, err := s.UpdateObservation(id, params(t, fmt.Sprintf(`{"find":%q,"replace":"changed"}`, observationTruncationMarker)))
			if err != nil {
				t.Fatalf("replace reserved marker: %v", err)
			}
			if unchanged.Content != before.Content || unchanged.RevisionCount != before.RevisionCount || mutationCount(t, s) != mutationsBefore {
				t.Fatalf("reserved marker replacement changed state: before=%#v after=%#v", before, unchanged)
			}
			updated, err := s.UpdateObservation(id, params(t, `{"find":"target","replace":"fixed"}`))
			if err != nil {
				t.Fatalf("replace marked prefix after raised limit: %v", err)
			}
			want := strings.ReplaceAll(strings.TrimSuffix(before.Content, observationTruncationMarker), "target", "fixed") + observationTruncationMarker
			if updated.Content != want {
				t.Fatalf("marked prefix replacement = %q, want %q", updated.Content, want)
			}
		})

		t.Run("lowered limit permits metadata with an absent find", func(t *testing.T) {
			s, id := newObservation(t, "prefix target "+strings.Repeat("z", 20), 20)
			before, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get marked observation: %v", err)
			}
			prefix := strings.TrimSuffix(before.Content, observationTruncationMarker)
			s.cfg.MaxObservationLength = len(prefix) - 1
			mutationsBefore := mutationCount(t, s)
			updated, err := s.UpdateObservation(id, params(t, `{"find":"absent","replace":"replacement","title":"Updated"}`))
			if err != nil {
				t.Fatalf("metadata update with absent find: %v", err)
			}
			if updated.Title != "Updated" || updated.Content != before.Content || updated.RevisionCount != before.RevisionCount+1 || mutationCount(t, s) != mutationsBefore+1 {
				t.Fatalf("absent-find metadata update changed semantics: before=%#v after=%#v", before, updated)
			}
		})

		t.Run("lowered limit rejects an oversized marked prefix", func(t *testing.T) {
			s, id := newObservation(t, "prefix target "+strings.Repeat("z", 20), 20)
			before, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get marked observation: %v", err)
			}
			prefix := strings.TrimSuffix(before.Content, observationTruncationMarker)
			s.cfg.MaxObservationLength = len(prefix) - 1
			mutationsBefore := mutationCount(t, s)
			if _, err := s.UpdateObservation(id, params(t, `{"find":"target","replace":"fixed"}`)); !errors.Is(err, ErrObservationFindReplaceLegacyContentLarge) {
				t.Fatalf("lowered-limit marked replacement error = %v, want legacy size error", err)
			}
			after, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get observation after rejected replacement: %v", err)
			}
			if after.Content != before.Content || after.RevisionCount != before.RevisionCount || mutationCount(t, s) != mutationsBefore {
				t.Fatalf("lowered-limit rejection changed state: before=%#v after=%#v", before, after)
			}
		})
	})
}

func TestAddPromptRejectsBlankContentBeforePersistenceAndSync(t *testing.T) {
	type addResult struct {
		err      error
		inserted *bool
	}

	for _, tc := range []struct {
		name string
		add  func(*Store) addResult
	}{
		{
			name: "add prompt",
			add: func(s *Store) addResult {
				_, err := s.AddPrompt(AddPromptParams{SessionID: "s-prompt-admission", Content: " \t\n ", Project: "engram"})
				return addResult{err: err}
			},
		},
		{
			name: "add prompt if missing",
			add: func(s *Store) addResult {
				_, inserted, err := s.AddPromptIfMissing(AddPromptParams{SessionID: "s-prompt-admission", Content: " \t\n ", Project: "engram"})
				return addResult{err: err, inserted: &inserted}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("s-prompt-admission", "engram", "/tmp/engram"); err != nil {
				t.Fatalf("create session: %v", err)
			}

			var promptsBefore, mutationsBefore int
			if err := s.db.QueryRow(`SELECT count(*) FROM user_prompts`).Scan(&promptsBefore); err != nil {
				t.Fatalf("count prompts before invalid write: %v", err)
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsBefore); err != nil {
				t.Fatalf("count sync mutations before invalid write: %v", err)
			}

			result := tc.add(s)
			if !errors.Is(result.err, ErrPromptContentRequired) {
				t.Fatalf("expected ErrPromptContentRequired, got %v", result.err)
			}
			if result.inserted != nil && *result.inserted {
				t.Fatal("expected invalid AddPromptIfMissing call not to insert")
			}

			var promptsAfter, mutationsAfter int
			if err := s.db.QueryRow(`SELECT count(*) FROM user_prompts`).Scan(&promptsAfter); err != nil {
				t.Fatalf("count prompts after invalid write: %v", err)
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationsAfter); err != nil {
				t.Fatalf("count sync mutations after invalid write: %v", err)
			}
			if promptsAfter != promptsBefore || mutationsAfter != mutationsBefore {
				t.Fatalf("invalid prompt changed persistence: prompts %d->%d, mutations %d->%d", promptsBefore, promptsAfter, mutationsBefore, mutationsAfter)
			}
		})
	}
}

func TestScopeFiltersSearchAndContext(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Project auth",
		Content:   "Keep auth middleware in project memory",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add project observation: %v", err)
	}

	_, err = s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Personal note",
		Content:   "Use this regex trick later",
		Project:   "engram",
		Scope:     "personal",
	})
	if err != nil {
		t.Fatalf("add personal observation: %v", err)
	}

	projectResults, err := s.Search("regex", SearchOptions{Project: "engram", Scope: "project", Limit: 10})
	if err != nil {
		t.Fatalf("search project scope: %v", err)
	}
	if len(projectResults) != 0 {
		t.Fatalf("expected no project-scope regex results, got %d", len(projectResults))
	}

	personalResults, err := s.Search("regex", SearchOptions{Project: "engram", Scope: "personal", Limit: 10})
	if err != nil {
		t.Fatalf("search personal scope: %v", err)
	}
	if len(personalResults) != 1 {
		t.Fatalf("expected 1 personal-scope result, got %d", len(personalResults))
	}

	ctx, err := s.FormatContext("engram", "personal")
	if err != nil {
		t.Fatalf("format context personal: %v", err)
	}
	if !strings.Contains(ctx, "Personal note") {
		t.Fatalf("expected personal context to include personal observation")
	}
	if strings.Contains(ctx, "Project auth") {
		t.Fatalf("expected personal context to exclude project observation")
	}
}

func TestUpdateAndSoftDeleteExcludedFromSearchAndTimeline(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "first",
		Content:   "first event",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add first: %v", err)
	}

	middleID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "middle",
		Content:   "to be deleted",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add middle: %v", err)
	}

	lastID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "last",
		Content:   "last event",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add last: %v", err)
	}

	newTitle := "last-updated"
	newContent := "updated content"
	newScope := "personal"
	updated, err := s.UpdateObservation(lastID, UpdateObservationParams{
		Title:   &newTitle,
		Content: &newContent,
		Scope:   &newScope,
	})
	if err != nil {
		t.Fatalf("update observation: %v", err)
	}
	if updated.Title != newTitle || updated.Scope != "personal" {
		t.Fatalf("update did not apply; got title=%q scope=%q", updated.Title, updated.Scope)
	}

	if err := s.DeleteObservation(middleID, false); err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	if _, err := s.GetObservation(middleID); err == nil {
		t.Fatalf("expected deleted observation to be hidden from GetObservation")
	}

	searchResults, err := s.Search("deleted", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("search after delete: %v", err)
	}
	if len(searchResults) != 0 {
		t.Fatalf("expected deleted observation excluded from search")
	}

	timeline, err := s.Timeline(firstID, 5, 5)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if len(timeline.After) != 1 || timeline.After[0].ID != lastID {
		t.Fatalf("expected timeline to skip deleted observation")
	}

	if err := s.DeleteObservation(lastID, true); err != nil {
		t.Fatalf("hard delete: %v", err)
	}
	if _, err := s.GetObservation(lastID); err == nil {
		t.Fatalf("expected hard-deleted observation to be missing")
	}
}

func TestPinnedObservationsAndFormatContextPriority(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour
	cfg.MaxContextResults = 2
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	titles := []string{"pinned architecture", "recent one", "recent two", "recent three"}
	ids := make([]int64, 0, len(titles))
	for i, title := range titles {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "s1",
			Type:      "decision",
			Title:     title,
			Content:   fmt.Sprintf("content %d", i),
			Project:   "engram",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add observation %q: %v", title, err)
		}
		ids = append(ids, id)
		createdAt := fmt.Sprintf("2026-01-0%d 00:00:00", i+1)
		if _, err := s.db.Exec(`UPDATE observations SET created_at = ?, updated_at = ? WHERE id = ?`, createdAt, createdAt, id); err != nil {
			t.Fatalf("set created_at for %q: %v", title, err)
		}
	}
	var updatedAtBeforePin string
	if err := s.db.QueryRow(`SELECT updated_at FROM observations WHERE id = ?`, ids[0]).Scan(&updatedAtBeforePin); err != nil {
		t.Fatalf("get updated_at before pin: %v", err)
	}

	if err := s.PinObservation(ids[0]); err != nil {
		t.Fatalf("pin observation: %v", err)
	}
	var updatedAtAfterPin string
	if err := s.db.QueryRow(`SELECT updated_at FROM observations WHERE id = ?`, ids[0]).Scan(&updatedAtAfterPin); err != nil {
		t.Fatalf("get updated_at after pin: %v", err)
	}
	if updatedAtAfterPin != updatedAtBeforePin {
		t.Fatalf("pin should not change updated_at: before=%q after=%q", updatedAtBeforePin, updatedAtAfterPin)
	}
	pinned, err := s.PinnedObservations("engram", "project")
	if err != nil {
		t.Fatalf("pinned observations: %v", err)
	}
	if len(pinned) != 1 || pinned[0].ID != ids[0] || !pinned[0].Pinned {
		t.Fatalf("expected pinned observation %d, got %#v", ids[0], pinned)
	}

	ctx, err := s.FormatContext("engram", "project")
	if err != nil {
		t.Fatalf("format context: %v", err)
	}
	pinnedIdx := strings.Index(ctx, "### Pinned")
	recentIdx := strings.Index(ctx, "### Recent Observations")
	if pinnedIdx < 0 || recentIdx < 0 || pinnedIdx > recentIdx {
		t.Fatalf("expected pinned section before recent observations, got:\n%s", ctx)
	}
	if !strings.Contains(ctx, "pinned architecture") {
		t.Fatalf("expected pinned observation in context, got:\n%s", ctx)
	}
	if !strings.Contains(ctx, "recent three") || !strings.Contains(ctx, "recent two") {
		t.Fatalf("expected max recent unpinned observations in context, got:\n%s", ctx)
	}
	if strings.Contains(ctx, "recent one") {
		t.Fatalf("expected recent window to stay at MaxContextResults, got:\n%s", ctx)
	}
	exported, err := s.ExportProject("engram")
	if err != nil {
		t.Fatalf("export project: %v", err)
	}
	exportedJSON, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal backup export: %v", err)
	}
	if !strings.Contains(string(exportedJSON), `"pinned":true`) {
		t.Fatalf("backup export must preserve pinned state, got %s", exportedJSON)
	}
	syncJSON, err := json.Marshal(pinned[0])
	if err != nil {
		t.Fatalf("marshal shared observation: %v", err)
	}
	if strings.Contains(string(syncJSON), `"pinned"`) {
		t.Fatalf("pinned state must stay out of shared sync JSON, got %s", syncJSON)
	}

	if err := s.UnpinObservation(ids[0]); err != nil {
		t.Fatalf("unpin observation: %v", err)
	}
	var updatedAtAfterUnpin string
	if err := s.db.QueryRow(`SELECT updated_at FROM observations WHERE id = ?`, ids[0]).Scan(&updatedAtAfterUnpin); err != nil {
		t.Fatalf("get updated_at after unpin: %v", err)
	}
	if updatedAtAfterUnpin != updatedAtBeforePin {
		t.Fatalf("unpin should not change updated_at: before=%q after=%q", updatedAtBeforePin, updatedAtAfterUnpin)
	}
	pinned, err = s.PinnedObservations("engram", "project")
	if err != nil {
		t.Fatalf("pinned observations after unpin: %v", err)
	}
	if len(pinned) != 0 {
		t.Fatalf("expected no pinned observations after unpin, got %#v", pinned)
	}
}

func TestFormatCompactionContextIsSessionScoped(t *testing.T) {
	s := newTestStore(t)

	for _, sessionID := range []string{"session-a", "session-b"} {
		if err := s.CreateSession(sessionID, "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create %s: %v", sessionID, err)
		}
	}
	if err := s.EndSession("session-a", "summary-a"); err != nil {
		t.Fatalf("end session A: %v", err)
	}
	if err := s.EndSession("session-b", "summary-b"); err != nil {
		t.Fatalf("end session B: %v", err)
	}

	addObservation := func(sessionID, title, content string, pinned bool) {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: sessionID,
			Type:      "decision",
			Title:     title,
			Content:   content,
			Project:   "engram",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add %s observation: %v", sessionID, err)
		}
		if pinned {
			if err := s.PinObservation(id); err != nil {
				t.Fatalf("pin %s observation: %v", sessionID, err)
			}
		}
	}
	addObservation("session-a", "pinned-a", "pinned-content-a", true)
	addObservation("session-a", "recent-a", "recent-content-a", false)
	addObservation("session-b", "pinned-b", "pinned-content-b", true)
	addObservation("session-b", "recent-b", "recent-content-b", false)
	seedForeignOwnedObservation(t, s, "session-a", "foreign", "foreign-project-observation")

	for _, prompt := range []struct{ sessionID, content string }{
		{"session-a", "prompt-a"},
		{"session-b", "prompt-b"},
	} {
		if _, err := s.AddPrompt(AddPromptParams{SessionID: prompt.sessionID, Content: prompt.content, Project: "engram"}); err != nil {
			t.Fatalf("add %s: %v", prompt.content, err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, newSyncID("prompt"), "session-a", "foreign-project-prompt", "foreign"); err != nil {
		t.Fatalf("seed foreign-project prompt: %v", err)
	}

	for _, tc := range []struct {
		sessionID string
		included  []string
		excluded  []string
	}{
		{"session-a", []string{"session-a", "summary-a", "pinned-a", "recent-a", "prompt-a"}, []string{"session-b", "summary-b", "pinned-b", "recent-b", "prompt-b", "foreign-project-observation", "foreign-project-prompt"}},
		{"session-b", []string{"session-b", "summary-b", "pinned-b", "recent-b", "prompt-b"}, []string{"session-a", "summary-a", "pinned-a", "recent-a", "prompt-a"}},
	} {
		t.Run(tc.sessionID, func(t *testing.T) {
			context, err := s.FormatCompactionContext(t.Context(), tc.sessionID)
			if err != nil {
				t.Fatalf("format compaction context: %v", err)
			}
			for _, value := range tc.included {
				if !strings.Contains(context, value) {
					t.Errorf("context missing %q:\n%s", value, context)
				}
			}
			for _, value := range tc.excluded {
				if strings.Contains(context, value) {
					t.Errorf("context leaked %q:\n%s", value, context)
				}
			}
		})
	}

	if _, err := s.FormatCompactionContext(t.Context(), "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing session error = %v, want sql.ErrNoRows", err)
	}
}

func TestTopicKeyUpsertUpdatesSameTopicWithoutCreatingNewRow(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth architecture",
		Content:   "Use middleware for JWT validation.",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture auth model",
	})
	if err != nil {
		t.Fatalf("add first architecture: %v", err)
	}

	secondID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth architecture",
		Content:   "Move auth to gateway + middleware chain.",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "ARCHITECTURE   AUTH  MODEL",
	})
	if err != nil {
		t.Fatalf("upsert architecture: %v", err)
	}

	if firstID != secondID {
		t.Fatalf("expected topic upsert to reuse id, got %d and %d", firstID, secondID)
	}

	obs, err := s.GetObservation(firstID)
	if err != nil {
		t.Fatalf("get upserted observation: %v", err)
	}
	if obs.RevisionCount != 2 {
		t.Fatalf("expected revision_count=2, got %d", obs.RevisionCount)
	}
	if obs.TopicKey == nil || *obs.TopicKey != "architecture-auth-model" {
		t.Fatalf("expected normalized topic key, got %v", obs.TopicKey)
	}
	if !strings.Contains(obs.Content, "gateway") {
		t.Fatalf("expected latest content after upsert, got %q", obs.Content)
	}
}

func TestTopicKeyUpsertMovesObservationToLatestSession(t *testing.T) {
	s := newTestStore(t)

	for _, sessionID := range []string{"session-a", "session-b"} {
		if err := s.CreateSession(sessionID, "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create %s: %v", sessionID, err)
		}
	}

	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "session-a",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "content-written-by-session-a",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add session A observation: %v", err)
	}

	secondID, err := s.AddObservation(AddObservationParams{
		SessionID: "session-b",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "content-written-by-session-b",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("upsert session B observation: %v", err)
	}
	if firstID != secondID {
		t.Fatalf("expected cross-session topic upsert to reuse id, got %d and %d", firstID, secondID)
	}

	observation, err := s.GetObservation(firstID)
	if err != nil {
		t.Fatalf("get upserted observation: %v", err)
	}
	if observation.SessionID != "session-b" {
		t.Fatalf("expected latest writer session, got %q", observation.SessionID)
	}
	if observation.RevisionCount != 2 {
		t.Fatalf("expected revision_count=2, got %d", observation.RevisionCount)
	}

	context, err := s.FormatCompactionContext(t.Context(), "session-a")
	if err != nil {
		t.Fatalf("format session A compaction context: %v", err)
	}
	if strings.Contains(context, "content-written-by-session-b") {
		t.Fatalf("session A compaction context leaked session B content: %s", context)
	}

	observations, err := s.AllObservations("engram", "project", 10)
	if err != nil {
		t.Fatalf("list observations: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("expected one topic observation, got %d", len(observations))
	}
}

func TestDifferentTopicsDoNotReplaceEachOther(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	archID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth architecture",
		Content:   "Architecture decision",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/auth",
	})
	if err != nil {
		t.Fatalf("add architecture observation: %v", err)
	}

	bugID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "Fix auth nil panic",
		Content:   "Bugfix details",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "bug/auth-nil-panic",
	})
	if err != nil {
		t.Fatalf("add bug observation: %v", err)
	}

	if archID == bugID {
		t.Fatalf("expected different topic keys to create different observations")
	}

	observations, err := s.AllObservations("engram", "project", 10)
	if err != nil {
		t.Fatalf("all observations: %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("expected 2 observations, got %d", len(observations))
	}
}

func TestNewMigratesLegacyObservationIDSchema(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "engram.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			directory TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at TEXT,
			summary TEXT
		);
		CREATE TABLE observations (
			id INT,
			session_id TEXT,
			type TEXT,
			title TEXT,
			content TEXT,
			tool_name TEXT,
			project TEXT,
			created_at TEXT
		);
		INSERT INTO sessions (id, project, directory) VALUES ('s1', 'engram', '/tmp/engram');
		INSERT INTO observations (id, session_id, type, title, content, project, created_at)
		VALUES
			(NULL, 's1', 'bugfix', 'legacy null', 'legacy null content', 'engram', datetime('now')),
			(7, 's1', 'bugfix', 'legacy fixed', 'legacy fixed content', 'engram', datetime('now')),
			(7, 's1', 'bugfix', 'legacy duplicate', 'legacy duplicate content', 'engram', datetime('now'));
	`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("seed legacy db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	cfg := mustDefaultConfig(t)
	cfg.DataDir = dataDir

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store after legacy schema: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	obs, err := s.AllObservations("engram", "", 20)
	if err != nil {
		t.Fatalf("all observations after migration: %v", err)
	}
	if len(obs) != 3 {
		t.Fatalf("expected 3 migrated observations, got %d", len(obs))
	}

	seen := make(map[int64]bool)
	for _, o := range obs {
		if o.ID <= 0 {
			t.Fatalf("expected migrated observation id > 0, got %d", o.ID)
		}
		if seen[o.ID] {
			t.Fatalf("expected unique migrated ids, duplicate %d", o.ID)
		}
		seen[o.ID] = true
	}

	results, err := s.Search("legacy", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("search after migration: %v", err)
	}
	if len(results) == 0 {
		t.Fatalf("expected search results after migration")
	}

	newID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "bugfix",
		Title:     "post migration",
		Content:   "new row should get id",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation after migration: %v", err)
	}
	if newID <= 0 {
		t.Fatalf("expected autoincrement id after migration, got %d", newID)
	}
}

// TestNewMigratesPreOrgDatabaseIdempotently is a regression test for #776:
// migrate() must add the org column and its index to a database created
// before org existed, without disturbing existing rows, and reopening that
// same database afterward must be a no-op rather than erroring on a column
// that is already there.
func TestNewMigratesPreOrgDatabaseIdempotently(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		_ = s.Close()
		t.Fatalf("create session: %v", err)
	}
	preExistingID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Predates org",
		Content:   "Written before the org column existed",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		_ = s.Close()
		t.Fatalf("add pre-org observation: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Simulate a database created before #776: every other migration has
	// already run (this store just applied them), but org and its index
	// have not.
	dbPath := filepath.Join(cfg.DataDir, "engram.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen raw db: %v", err)
	}
	if _, err := raw.Exec(`DROP INDEX IF EXISTS idx_obs_org`); err != nil {
		_ = raw.Close()
		t.Fatalf("drop org index: %v", err)
	}
	if _, err := raw.Exec(`ALTER TABLE observations DROP COLUMN org`); err != nil {
		_ = raw.Close()
		t.Fatalf("drop org column: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// First reopen: migrate() must add org back without disturbing the
	// pre-existing row.
	s, err = New(cfg)
	if err != nil {
		t.Fatalf("new store after simulated pre-org schema: %v", err)
	}
	preExisting, err := s.GetObservation(preExistingID)
	if err != nil {
		_ = s.Close()
		t.Fatalf("get pre-existing observation: %v", err)
	}
	if preExisting.Title != "Predates org" {
		_ = s.Close()
		t.Fatalf("expected pre-existing observation to survive migration, got %#v", preExisting)
	}
	if preExisting.Org != nil {
		_ = s.Close()
		t.Fatalf("expected pre-existing observation to have nil org, got %q", *preExisting.Org)
	}

	newID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Post migration",
		Content:   "Written after org was migrated back in",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
	})
	if err != nil {
		_ = s.Close()
		t.Fatalf("add observation after migration: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Second reopen: migrate() must be idempotent on a database that already
	// has org.
	s, err = New(cfg)
	if err != nil {
		t.Fatalf("second reopen must be idempotent, got: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	newObs, err := s.GetObservation(newID)
	if err != nil {
		t.Fatalf("get post-migration observation: %v", err)
	}
	if newObs.Org == nil || *newObs.Org != "acme-corp" {
		t.Fatalf("expected org %q to survive the idempotent reopen, got %#v", "acme-corp", newObs.Org)
	}
}

func TestNewMigratesLegacyUserPromptsSyncIDSchema(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "engram.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			directory TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at TEXT,
			summary TEXT
		);
		CREATE TABLE user_prompts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			content TEXT NOT NULL,
			project TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);
		INSERT INTO sessions (id, project, directory) VALUES ('s1', 'engram', '/tmp/engram');
		INSERT INTO user_prompts (session_id, content, project) VALUES ('s1', 'legacy prompt', 'engram');
	`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("seed legacy db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	cfg := mustDefaultConfig(t)
	cfg.DataDir = dataDir

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store after legacy prompt schema: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var legacyID int64
	var legacyContent, syncID string
	var legacyInboxID sql.NullString
	if err := s.db.QueryRow("SELECT id, content, sync_id, source_inbox_id FROM user_prompts WHERE session_id = ?", "s1").Scan(&legacyID, &legacyContent, &syncID, &legacyInboxID); err != nil {
		t.Fatalf("query migrated legacy prompt: %v", err)
	}
	if legacyID != 1 || legacyContent != "legacy prompt" || syncID == "" || legacyInboxID.Valid {
		t.Fatalf("legacy prompt not preserved: id=%d content=%q sync_id=%q inbox_id=%v", legacyID, legacyContent, syncID, legacyInboxID)
	}

	var hasSyncIDColumn, hasInboxIDColumn bool
	rows, err := s.db.Query("PRAGMA table_info(user_prompts)")
	if err != nil {
		t.Fatalf("query prompt columns: %v", err)
	}
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, pk int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			t.Fatalf("scan prompt column: %v", err)
		}
		switch name {
		case "sync_id":
			hasSyncIDColumn = true
		case "source_inbox_id":
			hasInboxIDColumn = true
		}
	}
	if err := rows.Err(); err != nil {
		if closeErr := rows.Close(); closeErr != nil {
			t.Fatalf("iterate prompt columns: %v; close prompt columns: %v", err, closeErr)
		}
		t.Fatalf("iterate prompt columns: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close prompt columns: %v", err)
	}
	if !hasSyncIDColumn || !hasInboxIDColumn {
		t.Fatalf("expected sync_id and source_inbox_id columns after migration: sync=%v inbox=%v", hasSyncIDColumn, hasInboxIDColumn)
	}

	var indexName string
	if err := s.db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_prompts_sync_id'").Scan(&indexName); err != nil {
		t.Fatalf("query prompt sync index: %v", err)
	}
	if indexName != "idx_prompts_sync_id" {
		t.Fatalf("expected idx_prompts_sync_id to exist, got %q", indexName)
	}

	var indexSQL string
	if err := s.db.QueryRow("SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_prompts_source_inbox' AND tbl_name = 'user_prompts'").Scan(&indexSQL); err != nil {
		t.Fatalf("query prompt inbox index: %v", err)
	}
	if !strings.Contains(indexSQL, "UNIQUE INDEX") || !strings.Contains(indexSQL, "(session_id, source_inbox_id)") || !strings.Contains(indexSQL, "WHERE source_inbox_id IS NOT NULL") {
		t.Fatalf("expected unique partial session/inbox index, got %q", indexSQL)
	}

	params := AddPromptParams{SessionID: "s1", Content: "new prompt", Project: "engram", SourceInboxID: "inbox-1"}
	promptID, inserted, err := s.AddPromptWithResult(params)
	if err != nil || !inserted || promptID <= 0 || promptID == legacyID {
		t.Fatalf("insert inbox prompt: id=%d inserted=%v err=%v", promptID, inserted, err)
	}
	params.Content = "replayed prompt must not replace original"
	replayID, inserted, err := s.AddPromptWithResult(params)
	if err != nil || inserted || replayID != promptID {
		t.Fatalf("replay inbox prompt: id=%d inserted=%v err=%v; original id=%d", replayID, inserted, err, promptID)
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM user_prompts WHERE session_id = ?", "s1").Scan(&count); err != nil {
		t.Fatalf("count prompts after replay: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected legacy and new prompt only, got %d", count)
	}
	var storedContent, storedSyncID string
	if err := s.db.QueryRow("SELECT content, sync_id FROM user_prompts WHERE id = ?", legacyID).Scan(&storedContent, &storedSyncID); err != nil {
		t.Fatalf("query legacy prompt after replay: %v", err)
	}
	if storedContent != legacyContent || storedSyncID != syncID {
		t.Fatalf("legacy prompt changed after replay: content=%q sync_id=%q", storedContent, storedSyncID)
	}
}

func TestSuggestTopicKeyNormalizesDeterministically(t *testing.T) {
	got := SuggestTopicKey("Architecture", "  Auth Model  ", "ignored")
	if got != "architecture/auth-model" {
		t.Fatalf("expected architecture/auth-model, got %q", got)
	}

	fallback := SuggestTopicKey("bugfix", "", "Fix nil panic in auth middleware on empty token")
	if fallback != "bug/fix-nil-panic-in-auth-middleware-on-empty" {
		t.Fatalf("unexpected fallback topic key: %q", fallback)
	}
}

func TestSuggestTopicKeyPreservesDiscardedUnicodeIdentity(t *testing.T) {
	tests := []struct {
		name, typ, title, content, legacy, prefix string
	}{
		{"Japanese", "decision", "日本語の設計", "日本語の内容", "decision/general", "decision/general-u-"},
		{"Korean", "decision", "한국어 설계", "한국어 내용", "decision/general", "decision/general-u-"},
		{"mixed script", "architecture", "Auth 日本語", "content", "architecture/auth", "architecture/auth-u-"},
		{"emoji", "config", "Deploy 🚀", "content", "config/deploy", "config/deploy-u-"},
		{"combining mark", "manual", "Cafe\u0301", "content", "topic/cafe", "topic/cafe-u-"},
	}

	seen := make(map[string]struct{}, len(tests))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SuggestTopicKey(tt.typ, tt.title, tt.content)
			if got != SuggestTopicKey(tt.typ, tt.title, tt.content) {
				t.Fatalf("suggestion is not deterministic: %q", got)
			}
			if got == tt.legacy || !strings.HasPrefix(got, tt.prefix) {
				t.Fatalf("suggestion = %q, want a distinct %q key", got, tt.prefix)
			}
			if len(got) > 120 {
				t.Fatalf("suggestion length = %d, want at most 120", len(got))
			}
			for _, r := range got {
				if r > unicode.MaxASCII {
					t.Fatalf("suggestion must be ASCII-safe, got %q", got)
				}
			}
			if _, duplicate := seen[got]; duplicate {
				t.Fatalf("distinct input reused suggestion %q", got)
			}
			seen[got] = struct{}{}
		})
	}

	t.Run("truncates ASCII residue before Unicode identity", func(t *testing.T) {
		source := strings.Repeat("a", 100) + "🚀"
		got := SuggestTopicKey("manual", source, "ignored")
		if got != SuggestTopicKey("manual", source, "ignored") {
			t.Fatalf("suggestion is not deterministic: %q", got)
		}
		if len(got) > 120 || !strings.HasPrefix(got, "topic/") {
			t.Fatalf("suggestion = %q, want an in-limit topic key", got)
		}
		segment := strings.TrimPrefix(got, "topic/")
		if len(segment) != 100 {
			t.Fatalf("segment length = %d, want 100 after truncation", len(segment))
		}
		if !strings.HasPrefix(segment, strings.Repeat("a", 85)+"-u-") || strings.HasPrefix(segment, strings.Repeat("a", 86)) {
			t.Fatalf("segment = %q, want truncated ASCII residue with Unicode identity suffix", segment)
		}
		for _, r := range got {
			if r > unicode.MaxASCII {
				t.Fatalf("suggestion must be ASCII-safe, got %q", got)
			}
		}
	})

	for _, tt := range []struct{ typ, title, content, want string }{
		{"Architecture", "  Auth Model  ", "ignored", "architecture/auth-model"},
		{"bugfix", "", "Fix nil panic in auth middleware on empty token", "bug/fix-nil-panic-in-auth-middleware-on-empty"},
		{"manual", "!!!", "...", "topic/general"},
	} {
		if got := SuggestTopicKey(tt.typ, tt.title, tt.content); got != tt.want {
			t.Fatalf("ASCII suggestion = %q, want %q", got, tt.want)
		}
	}
}

func TestSuggestedTopicKeysKeepDistinctObservationsAndSameKeyRevision(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("unicode-topic-keys", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	firstTitle, firstContent := "日本語の設計", "日本語の内容"
	secondTitle, secondContent := "한국어 설계", "한국어 내용"
	firstKey := SuggestTopicKey("decision", firstTitle, firstContent)
	secondKey := SuggestTopicKey("decision", secondTitle, secondContent)
	if firstKey == secondKey {
		t.Fatalf("generated keys must differ, both were %q", firstKey)
	}

	add := func(title, content, key string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "unicode-topic-keys",
			Type:      "decision",
			Title:     title,
			Content:   content,
			Project:   "engram",
			Scope:     "project",
			TopicKey:  key,
		})
		if err != nil {
			t.Fatalf("add observation: %v", err)
		}
		return id
	}

	firstID := add(firstTitle, firstContent, firstKey)
	secondID := add(secondTitle, secondContent, secondKey)
	if firstID == secondID {
		t.Fatalf("distinct generated keys reused observation ID %d", firstID)
	}
	for _, want := range []struct {
		id             int64
		title, content string
	}{{firstID, firstTitle, firstContent}, {secondID, secondTitle, secondContent}} {
		got, err := s.GetObservation(want.id)
		if err != nil {
			t.Fatalf("get observation %d: %v", want.id, err)
		}
		if got.Title != want.title || got.Content != want.content {
			t.Fatalf("observation = %#v, want title/content %q/%q", got, want.title, want.content)
		}
	}

	revisedID := add("日本語の更新", "updated Japanese content", firstKey)
	if revisedID != firstID {
		t.Fatalf("identical generated key created ID %d, want %d", revisedID, firstID)
	}
	first, err := s.GetObservation(firstID)
	if err != nil {
		t.Fatalf("get revised observation: %v", err)
	}
	if first.RevisionCount != 2 || first.Content != "updated Japanese content" {
		t.Fatalf("same-key revision = %#v", first)
	}

	observations, err := s.AllObservations("engram", "project", 10)
	if err != nil {
		t.Fatalf("list observations: %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("observation count = %d, want 2", len(observations))
	}
}

func TestSuggestTopicKeyInfersFamilyFromTextWhenTypeIsGeneric(t *testing.T) {
	bug := SuggestTopicKey("manual", "", "Fix regression in auth login flow")
	if bug != "bug/fix-regression-in-auth-login-flow" {
		t.Fatalf("expected bug family inference, got %q", bug)
	}

	arch := SuggestTopicKey("", "ADR: Split API gateway boundary", "")
	if arch != "architecture/adr-split-api-gateway-boundary" {
		t.Fatalf("expected architecture family inference, got %q", arch)
	}
}

func TestTopicKeyUpsertIsScopedByProjectAndScope(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s2", "another-project", "/tmp/another-project"); err != nil {
		t.Fatalf("create other-project session: %v", err)
	}

	baseID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Initial architecture",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add base observation: %v", err)
	}

	personalID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Personal take",
		Project:   "engram",
		Scope:     "personal",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add personal scoped observation: %v", err)
	}

	otherProjectID, err := s.AddObservation(AddObservationParams{
		SessionID: "s2",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Other project",
		Project:   "another-project",
		Scope:     "project",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add other project observation: %v", err)
	}

	if baseID == personalID || baseID == otherProjectID || personalID == otherProjectID {
		t.Fatalf("expected topic upsert boundaries by project+scope, got ids base=%d personal=%d other=%d", baseID, personalID, otherProjectID)
	}
}

// TestTopicKeyUpsertIsScopedByOrg is a regression test for #776: the
// topic-key revision lookup (project+scope) did not include org, so saving
// to the same topic key under a different org silently hijacked the first
// org's row instead of starting an independent revision — the same identity
// boundary org must now respect, alongside project and scope.
func TestTopicKeyUpsertIsScopedByOrg(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	acmeID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Acme uses JWT",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add acme observation: %v", err)
	}

	globexID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Globex uses OAuth",
		Project:   "engram",
		Scope:     "project",
		Org:       "globex-inc",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add globex observation: %v", err)
	}

	if acmeID == globexID {
		t.Fatalf("expected the same topic key under different orgs to stay separate, both got id %d", acmeID)
	}

	acmeObs, err := s.GetObservation(acmeID)
	if err != nil {
		t.Fatalf("get acme observation: %v", err)
	}
	if acmeObs.Content != "Acme uses JWT" || acmeObs.Org == nil || *acmeObs.Org != "acme-corp" {
		t.Fatalf("expected acme observation to keep its own content and org, got %#v", acmeObs)
	}

	globexObs, err := s.GetObservation(globexID)
	if err != nil {
		t.Fatalf("get globex observation: %v", err)
	}
	if globexObs.Content != "Globex uses OAuth" || globexObs.Org == nil || *globexObs.Org != "globex-inc" {
		t.Fatalf("expected globex observation to keep its own content and org, got %#v", globexObs)
	}

	// A third save to the same topic key, back to acme-corp, must revise the
	// acme row in place and leave the globex row untouched.
	reviseID, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Acme uses JWT with refresh rotation",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("revise acme observation: %v", err)
	}
	if reviseID != acmeID {
		t.Fatalf("expected acme revision to reuse id %d, got %d", acmeID, reviseID)
	}

	acmeObs, err = s.GetObservation(acmeID)
	if err != nil {
		t.Fatalf("get revised acme observation: %v", err)
	}
	if acmeObs.Content != "Acme uses JWT with refresh rotation" {
		t.Fatalf("expected acme observation content revised, got %q", acmeObs.Content)
	}

	globexObs, err = s.GetObservation(globexID)
	if err != nil {
		t.Fatalf("get globex observation after acme revision: %v", err)
	}
	if globexObs.Content != "Globex uses OAuth" {
		t.Fatalf("expected globex observation untouched by acme revision, got %q", globexObs.Content)
	}
}

func TestPromptProjectNullScan(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Manually insert a prompt with NULL project to simulate legacy data or external changes
	_, err := s.db.Exec(
		"INSERT INTO user_prompts (session_id, content, project) VALUES (?, ?, NULL)",
		"s1", "prompt with null project",
	)
	if err != nil {
		t.Fatalf("manual insert: %v", err)
	}

	// 1. Test RecentPrompts
	prompts, err := s.RecentPrompts("", 10)
	if err != nil {
		t.Fatalf("RecentPrompts failed with null project: %v", err)
	}
	if len(prompts) != 1 || prompts[0].Project != "" {
		t.Errorf("expected empty string for null project, got %q", prompts[0].Project)
	}

	// 2. Test SearchPrompts
	searchResult, err := s.SearchPrompts("null", "", 10)
	if err != nil {
		t.Fatalf("SearchPrompts failed with null project: %v", err)
	}
	if len(searchResult) != 1 || searchResult[0].Project != "" {
		t.Errorf("expected empty string for null project in search, got %q", searchResult[0].Project)
	}

	// 3. Test Export
	data, err := s.Export()
	if err != nil {
		t.Fatalf("Export failed with null project: %v", err)
	}
	found := false
	for _, p := range data.Prompts {
		if p.Content == "prompt with null project" {
			found = true
			if p.Project != "" {
				t.Errorf("expected empty string for null project in export, got %q", p.Project)
			}
		}
	}
	if !found {
		t.Error("exported prompts missing the test prompt")
	}
}

func TestExportProjectScopesRowsWithoutGlobalDumpFiltering(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-a", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatalf("create session proj-a: %v", err)
	}
	if err := s.CreateSession("sess-b", "proj-b", "/tmp/proj-b"); err != nil {
		t.Fatalf("create session proj-b: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "sess-a", Type: "note", Title: "a", Content: "a", Project: "proj-a", Scope: "project"}); err != nil {
		t.Fatalf("add obs proj-a: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "sess-b", Type: "note", Title: "b", Content: "b", Project: "proj-b", Scope: "project"}); err != nil {
		t.Fatalf("add obs proj-b: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{SessionID: "sess-a", Content: "prompt-a", Project: "proj-a"}); err != nil {
		t.Fatalf("add prompt proj-a: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{SessionID: "sess-b", Content: "prompt-b", Project: "proj-b"}); err != nil {
		t.Fatalf("add prompt proj-b: %v", err)
	}

	data, err := s.ExportProject("proj-a")
	if err != nil {
		t.Fatalf("ExportProject: %v", err)
	}
	if len(data.Sessions) != 1 || data.Sessions[0].Project != "proj-a" {
		t.Fatalf("expected only proj-a sessions, got %+v", data.Sessions)
	}
	if len(data.Observations) != 1 || data.Observations[0].SessionID != "sess-a" {
		t.Fatalf("expected only proj-a observations, got %+v", data.Observations)
	}
	if len(data.Prompts) != 1 || data.Prompts[0].SessionID != "sess-a" {
		t.Fatalf("expected only proj-a prompts, got %+v", data.Prompts)
	}
}

func TestExportProjectPreservesSessionReferentialClosure(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-owned-by-proj-b", "proj-b", "/tmp/proj-b"); err != nil {
		t.Fatalf("create session proj-b: %v", err)
	}

	seedForeignOwnedObservation(t, s, "sess-owned-by-proj-b", "proj-a", "cross-project obs")
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, newSyncID("prompt"), "sess-owned-by-proj-b", "cross-project prompt", "proj-a"); err != nil {
		t.Fatalf("seed cross-project prompt: %v", err)
	}

	exported, err := s.ExportProject("proj-a")
	if err != nil {
		t.Fatalf("ExportProject: %v", err)
	}

	if len(exported.Observations) != 1 || len(exported.Prompts) != 1 {
		t.Fatalf("expected one cross-project observation and prompt, got obs=%d prompts=%d", len(exported.Observations), len(exported.Prompts))
	}

	foundReferencedSession := false
	for _, sess := range exported.Sessions {
		if sess.ID == "sess-owned-by-proj-b" {
			foundReferencedSession = true
			break
		}
	}
	if !foundReferencedSession {
		t.Fatalf("expected export to include referenced session sess-owned-by-proj-b for referential closure")
	}

	dstCfg := mustDefaultConfig(t)
	dstCfg.DataDir = t.TempDir()
	dst, err := New(dstCfg)
	if err != nil {
		t.Fatalf("new destination store: %v", err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	if _, err := dst.Import(exported); err != nil {
		t.Fatalf("import exported project data should succeed with referential closure: %v", err)
	}
}

func TestExportProjectDoesNotLeakRowsOwnedByOtherProjectsViaSessionMembership(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-proj-a", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatalf("create session proj-a: %v", err)
	}

	seedForeignOwnedObservation(t, s, "sess-proj-a", "proj-b", "owned-by-proj-b")
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, newSyncID("prompt"), "sess-proj-a", "prompt owned by proj-b", "proj-b"); err != nil {
		t.Fatalf("seed cross-owned prompt: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj-a",
		Type:      "note",
		Title:     "projectless observation",
		Content:   "derive ownership from proj-a session",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add projectless observation: %v", err)
	}

	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "sess-proj-a",
		Content:   "projectless prompt",
	}); err != nil {
		t.Fatalf("add projectless prompt: %v", err)
	}

	exported, err := s.ExportProject("proj-a")
	if err != nil {
		t.Fatalf("ExportProject: %v", err)
	}

	if len(exported.Observations) != 1 {
		t.Fatalf("expected only project-owned/projectless-derived observations, got %+v", exported.Observations)
	}
	if exported.Observations[0].Title != "projectless observation" {
		t.Fatalf("expected only projectless-derived observation, got %+v", exported.Observations[0])
	}

	if len(exported.Prompts) != 1 {
		t.Fatalf("expected only project-owned/projectless-derived prompts, got %+v", exported.Prompts)
	}
	if exported.Prompts[0].Content != "projectless prompt" {
		t.Fatalf("expected only projectless-derived prompt, got %+v", exported.Prompts[0])
	}
}

// ─── Passive Capture Tests ───────────────────────────────────────────────────

func TestExtractLearningsNumberedList(t *testing.T) {
	text := `Some preamble text here.

## Key Learnings:

1. bcrypt cost=12 is the right balance for our server performance
2. JWT refresh tokens need atomic rotation to prevent race conditions
3. Always validate the audience claim in JWT tokens before trusting them

## Next Steps
- something else
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 3 {
		t.Fatalf("expected 3 learnings, got %d: %v", len(learnings), learnings)
	}
	if !strings.Contains(learnings[0], "bcrypt") {
		t.Fatalf("expected first learning about bcrypt, got %q", learnings[0])
	}
}

func TestExtractLearningsSpanishHeader(t *testing.T) {
	text := `## Aprendizajes Clave:

1. El costo de bcrypt=12 es el balance correcto para nuestro servidor
2. Los refresh tokens de JWT necesitan rotacion atomica
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 2 {
		t.Fatalf("expected 2 learnings, got %d: %v", len(learnings), learnings)
	}
}

func TestExtractLearningsBulletList(t *testing.T) {
	text := `### Learnings:

- bcrypt cost=12 is the right balance for our server performance
- JWT refresh tokens need atomic rotation to prevent race conditions
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 2 {
		t.Fatalf("expected 2 learnings, got %d: %v", len(learnings), learnings)
	}
}

func TestExtractLearningsIgnoresShortItems(t *testing.T) {
	text := `## Key Learnings:

1. too short
2. bcrypt cost=12 is the right balance for our server performance
3. also short
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 1 {
		t.Fatalf("expected 1 learning (short ones filtered), got %d: %v", len(learnings), learnings)
	}
}

func TestExtractLearningsNoSection(t *testing.T) {
	text := `This is just regular text without any learning section headers.
It has multiple lines but no ## Key Learnings or similar.
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 0 {
		t.Fatalf("expected 0 learnings, got %d: %v", len(learnings), learnings)
	}
}

func TestExtractLearningsSectionPresentButNoValidItems(t *testing.T) {
	text := `## Key Learnings:

1. short
2. tiny
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 0 {
		t.Fatalf("expected 0 learnings when section has no valid items, got %d: %v", len(learnings), learnings)
	}
}

func TestExtractLearningsUsesLastSection(t *testing.T) {
	text := `## Key Learnings:

1. This is from the first section and should be ignored

Some other text here.

## Key Learnings:

1. This is from the last section and should be captured as the real one
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 1 {
		t.Fatalf("expected 1 learning from last section, got %d: %v", len(learnings), learnings)
	}
	if !strings.Contains(learnings[0], "last section") {
		t.Fatalf("expected learning from last section, got %q", learnings[0])
	}
}

func TestExtractLearningsFallsBackWhenLastSectionHasNoValidItems(t *testing.T) {
	text := `## Key Learnings:

1. This is long enough and should be captured from the previous section

## Key Learnings:

1. short
2. tiny
`
	learnings := ExtractLearnings(text)
	if len(learnings) != 1 {
		t.Fatalf("expected fallback to previous valid section, got %d: %v", len(learnings), learnings)
	}
	if !strings.Contains(learnings[0], "previous section") {
		t.Fatalf("expected learning from previous section, got %q", learnings[0])
	}
}

func TestExtractLearningsCleansMarkdown(t *testing.T) {
	text := "## Key Learnings:\n\n1. **Use** `context.Context` in *all* handlers to support cancellation correctly\n"
	learnings := ExtractLearnings(text)
	if len(learnings) != 1 {
		t.Fatalf("expected 1 learning, got %d: %v", len(learnings), learnings)
	}
	if strings.Contains(learnings[0], "**") || strings.Contains(learnings[0], "`") || strings.Contains(learnings[0], "*") {
		t.Fatalf("expected markdown to be stripped, got %q", learnings[0])
	}
}

func TestPassiveCaptureStoresLearnings(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	text := `## Key Learnings:

1. bcrypt cost=12 is the right balance for our server performance
2. JWT refresh tokens need atomic rotation to prevent race conditions
`
	result, err := s.PassiveCapture(PassiveCaptureParams{
		SessionID: "s1",
		Content:   text,
		Project:   "engram",
		Source:    "test",
	})
	if err != nil {
		t.Fatalf("passive capture: %v", err)
	}
	if result.Extracted != 2 {
		t.Fatalf("expected 2 extracted, got %d", result.Extracted)
	}
	if result.Saved != 2 {
		t.Fatalf("expected 2 saved, got %d", result.Saved)
	}

	obs, err := s.AllObservations("engram", "", 10)
	if err != nil {
		t.Fatalf("all observations: %v", err)
	}
	if len(obs) != 2 {
		t.Fatalf("expected 2 observations, got %d", len(obs))
	}
	for _, o := range obs {
		if o.Type != "passive" {
			t.Fatalf("expected type=passive, got %q", o.Type)
		}
	}
	if obs[0].ToolName == nil || *obs[0].ToolName != "test" {
		t.Fatalf("expected tool_name source to be stored as 'test', got %+v", obs[0].ToolName)
	}
}

// TestPassiveCaptureStoresProjectOrg is a regression test for #2511: a passive
// capture has no explicit org argument, so it must carry the org its project
// carries in .engram/config.json — resolved through the session's registered
// directory — and an org-filtered search must find it, exactly like a normal
// save made from that same project.
func TestPassiveCaptureStoresProjectOrg(t *testing.T) {
	s := newTestStore(t)

	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".engram"), 0o755); err != nil {
		t.Fatalf("create .engram dir: %v", err)
	}
	config := []byte(`{"project_name":"acme-app","org":"acme-corp"}`)
	if err := os.WriteFile(filepath.Join(projectDir, ".engram", "config.json"), config, 0o644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	if err := s.CreateSession("s1", "acme-app", projectDir); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// A normal save from this project carries the org its config declares.
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Active rollout save",
		Content:   "Rollout stays gated behind a feature flag",
		Project:   "acme-app",
		Scope:     "project",
		Org:       "acme-corp",
	}); err != nil {
		t.Fatalf("add active observation: %v", err)
	}

	passiveText := `## Key Learnings:

1. Rollout must also record who owns the feature flag
`
	result, err := s.PassiveCapture(PassiveCaptureParams{
		SessionID: "s1",
		Content:   passiveText,
		Project:   "acme-app",
		Source:    "test",
	})
	if err != nil {
		t.Fatalf("passive capture: %v", err)
	}
	if result.Saved != 1 {
		t.Fatalf("expected 1 saved, got %d", result.Saved)
	}

	results, err := s.Search("rollout", SearchOptions{Project: "acme-app", Org: "acme-corp", Limit: 10})
	if err != nil {
		t.Fatalf("search org=acme-corp: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected the active save and the passive capture under org=acme-corp, got %d: %#v", len(results), results)
	}
	for _, sr := range results {
		if sr.Org == nil || *sr.Org != "acme-corp" {
			t.Fatalf("expected org=acme-corp on %q, got %v", sr.Title, sr.Org)
		}
	}

	otherOrg, err := s.Search("rollout", SearchOptions{Project: "acme-app", Org: "globex-inc", Limit: 10})
	if err != nil {
		t.Fatalf("search org=globex-inc: %v", err)
	}
	if len(otherOrg) != 0 {
		t.Fatalf("expected no observations under an unrelated org, got %#v", otherOrg)
	}
}

func TestPassiveCaptureEmptyContent(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	result, err := s.PassiveCapture(PassiveCaptureParams{
		SessionID: "s1",
		Content:   "",
		Project:   "engram",
		Source:    "test",
	})
	if err != nil {
		t.Fatalf("passive capture: %v", err)
	}
	if result.Extracted != 0 || result.Saved != 0 {
		t.Fatalf("expected 0 extracted and 0 saved, got %d/%d", result.Extracted, result.Saved)
	}
}

func TestPassiveCaptureDedupesAgainstExistingObservations(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// First: agent saves actively via mem_save
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "bcrypt cost",
		Content:   "bcrypt cost=12 is the right balance for our server performance",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add active observation: %v", err)
	}

	// Then: passive capture fires with overlapping content
	text := `## Key Learnings:

1. bcrypt cost=12 is the right balance for our server performance
2. JWT refresh tokens need atomic rotation to prevent race conditions
`
	result, err := s.PassiveCapture(PassiveCaptureParams{
		SessionID: "s1",
		Content:   text,
		Project:   "engram",
		Source:    "test",
	})
	if err != nil {
		t.Fatalf("passive capture: %v", err)
	}
	if result.Extracted != 2 {
		t.Fatalf("expected 2 extracted, got %d", result.Extracted)
	}
	if result.Saved != 1 {
		t.Fatalf("expected 1 saved (1 deduped), got %d", result.Saved)
	}
	if result.Duplicates != 1 {
		t.Fatalf("expected 1 duplicate, got %d", result.Duplicates)
	}
}

func TestPassiveCaptureReturnsErrorWhenSessionDoesNotExist(t *testing.T) {
	s := newTestStore(t)

	text := `## Key Learnings:

1. This learning is long enough to attempt insert and fail without session
`
	_, err := s.PassiveCapture(PassiveCaptureParams{
		SessionID: "missing-session",
		Content:   text,
		Project:   "engram",
		Source:    "test",
	})
	if err == nil {
		t.Fatalf("expected error when session does not exist")
	}
}

func TestStatsPropagatesCountErrors(t *testing.T) {
	for _, table := range []string{"sessions", "observations", "user_prompts"} {
		for _, scope := range []struct {
			name    string
			project string
		}{
			{name: "global"},
			{name: "project", project: "alpha"},
		} {
			t.Run(table+"/"+scope.name, func(t *testing.T) {
				s := newTestStore(t)
				if _, err := s.db.Exec("DROP TABLE " + table); err != nil {
					t.Fatal(err)
				}
				var err error
				if scope.project == "" {
					_, err = s.Stats()
				} else {
					_, err = s.StatsProject(scope.project)
				}
				if err == nil {
					t.Fatalf("missing %s table must fail %s stats", table, scope.name)
				}
			})
		}
	}
}

func TestStatsProjectsOrderedByMostRecentObservation(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session s1: %v", err)
	}
	if err := s.CreateSession("s2", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session s2: %v", err)
	}

	_, err := s.db.Exec(
		`INSERT INTO observations (session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?),
		        (?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?)`,
		"s1", "note", "older", "older alpha", "alpha", "project", hashNormalized("older alpha"), "2026-02-01 10:00:00", "2026-02-01 10:00:00",
		"s2", "note", "newer", "newer beta", "beta", "project", hashNormalized("newer beta"), "2026-02-02 10:00:00", "2026-02-02 10:00:00",
	)
	if err != nil {
		t.Fatalf("insert observations: %v", err)
	}

	stats, err := s.Stats()
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if len(stats.Projects) < 2 {
		t.Fatalf("expected at least 2 projects, got %d", len(stats.Projects))
	}

	if stats.Projects[0] != "beta" || stats.Projects[1] != "alpha" {
		t.Fatalf("expected recency order [beta alpha], got %v", stats.Projects[:2])
	}
}

func TestStatsProjectScopesAllCounts(t *testing.T) {
	s := newTestStore(t)
	for _, project := range []string{"alpha", "beta"} {
		if err := s.CreateSession("session-"+project, project, "/tmp/"+project); err != nil {
			t.Fatalf("create %s session: %v", project, err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "session-" + project,
			Type:      "note",
			Title:     "title " + project,
			Content:   "content " + project,
			Project:   project,
		}); err != nil {
			t.Fatalf("add %s observation: %v", project, err)
		}
		if _, err := s.AddPrompt(AddPromptParams{SessionID: "session-" + project, Content: "prompt " + project, Project: project}); err != nil {
			t.Fatalf("add %s prompt: %v", project, err)
		}
	}

	stats, err := s.StatsProject("ALPHA")
	if err != nil {
		t.Fatalf("stats project: %v", err)
	}
	if stats.TotalSessions != 1 || stats.TotalObservations != 1 || stats.TotalPrompts != 1 || !reflect.DeepEqual(stats.Projects, []string{"alpha"}) {
		t.Fatalf("scoped stats = %#v, want only alpha records", stats)
	}
	if _, err := s.StatsProject(" "); err == nil {
		t.Fatal("blank project stats must fail")
	}
}

func TestSessionsOrderedByMostRecentActivity(t *testing.T) {
	s := newTestStore(t)

	_, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory, started_at) VALUES
		 (?, ?, ?, ?),
		 (?, ?, ?, ?)`,
		"s-older", "engram", "/tmp/engram", "2026-02-01 09:00:00",
		"s-newer", "engram", "/tmp/engram", "2026-02-02 09:00:00",
	)
	if err != nil {
		t.Fatalf("insert sessions: %v", err)
	}

	_, err = s.db.Exec(
		`INSERT INTO observations (session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?)`,
		"s-older", "note", "latest", "session old got new activity", "engram", "project", hashNormalized("session old got new activity"), "2026-02-03 09:00:00", "2026-02-03 09:00:00",
	)
	if err != nil {
		t.Fatalf("insert latest observation: %v", err)
	}

	all, err := s.AllSessions("", 10)
	if err != nil {
		t.Fatalf("all sessions: %v", err)
	}
	if len(all) < 2 {
		t.Fatalf("expected at least 2 sessions, got %d", len(all))
	}
	if all[0].ID != "s-older" {
		t.Fatalf("expected s-older first in all sessions, got %s", all[0].ID)
	}

	recent, err := s.RecentSessions("", 10)
	if err != nil {
		t.Fatalf("recent sessions: %v", err)
	}
	if len(recent) < 2 {
		t.Fatalf("expected at least 2 recent sessions, got %d", len(recent))
	}
	if recent[0].ID != "s-older" {
		t.Fatalf("expected s-older first in recent sessions, got %s", recent[0].ID)
	}
}

func TestSessionObservationsAddPromptImportAndSyncChunks(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Auth",
		Content:   "Use middleware chain",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	longPrompt := strings.Repeat("x", s.cfg.MaxObservationLength+25)
	promptID, err := s.AddPrompt(AddPromptParams{SessionID: "s1", Content: longPrompt, Project: "engram"})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}
	if promptID <= 0 {
		t.Fatalf("expected valid prompt id, got %d", promptID)
	}

	sessionObs, err := s.SessionObservations("s1", 0)
	if err != nil {
		t.Fatalf("session observations: %v", err)
	}
	if len(sessionObs) != 1 {
		t.Fatalf("expected 1 session observation, got %d", len(sessionObs))
	}

	exported, err := s.Export()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	dst, err := New(cfg)
	if err != nil {
		t.Fatalf("new destination store: %v", err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	imported, err := dst.Import(exported)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if imported.SessionsImported < 1 || imported.ObservationsImported < 1 || imported.PromptsImported < 1 {
		t.Fatalf("expected non-zero import counts, got %+v", imported)
	}

	if err := dst.RecordSyncedChunk("chunk-1"); err != nil {
		t.Fatalf("record synced chunk: %v", err)
	}
	chunks, err := dst.GetSyncedChunks()
	if err != nil {
		t.Fatalf("get synced chunks: %v", err)
	}
	if !chunks["chunk-1"] {
		t.Fatalf("expected chunk-1 to be marked as synced")
	}

	if err := dst.RecordSyncedChunkForTarget(DefaultSyncTargetKey, "chunk-1"); err != nil {
		t.Fatalf("record cloud-target synced chunk: %v", err)
	}
	localChunks, err := dst.GetSyncedChunksForTarget(LocalChunkTargetKey)
	if err != nil {
		t.Fatalf("get local synced chunks: %v", err)
	}
	cloudChunks, err := dst.GetSyncedChunksForTarget(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get cloud synced chunks: %v", err)
	}
	if !localChunks["chunk-1"] {
		t.Fatal("expected chunk-1 to exist in local chunk target")
	}
	if !cloudChunks["chunk-1"] {
		t.Fatal("expected chunk-1 to exist in cloud chunk target")
	}
}

func TestStoreLocalSyncFoundationEnqueuesCoreMutations(t *testing.T) {
	s := newTestStore(t)

	// Enroll "engram" so mutations are visible via ListPendingSyncMutations.
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	if err := s.CreateSession("sync-session", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "sync-session",
		Type:      "decision",
		Title:     "Initial title",
		Content:   "Initial content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	updatedTitle := "Updated title"
	updatedContent := "Updated content"
	if _, err := s.UpdateObservation(obsID, UpdateObservationParams{
		Title:   &updatedTitle,
		Content: &updatedContent,
	}); err != nil {
		t.Fatalf("update observation: %v", err)
	}

	if err := s.DeleteObservation(obsID, false); err != nil {
		t.Fatalf("soft delete observation: %v", err)
	}

	promptID, err := s.AddPrompt(AddPromptParams{
		SessionID: "sync-session",
		Content:   "How do we keep this local-first?",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	if err := s.EndSession("sync-session", "done"); err != nil {
		t.Fatalf("end session: %v", err)
	}

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.TargetKey != DefaultSyncTargetKey {
		t.Fatalf("expected target %q, got %q", DefaultSyncTargetKey, state.TargetKey)
	}
	if state.Lifecycle != SyncLifecyclePending {
		t.Fatalf("expected pending lifecycle after local writes, got %q", state.Lifecycle)
	}
	if state.LastEnqueuedSeq != 6 {
		t.Fatalf("expected 6 enqueued mutations, got %d", state.LastEnqueuedSeq)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending sync mutations: %v", err)
	}
	if len(mutations) != 5 {
		t.Fatalf("expected 5 pending mutations after session-upsert coalescing, got %d", len(mutations))
	}

	var observationSyncID string
	if err := s.db.QueryRow("SELECT sync_id FROM observations WHERE id = ?", obsID).Scan(&observationSyncID); err != nil {
		t.Fatalf("lookup observation sync id: %v", err)
	}
	if observationSyncID == "" {
		t.Fatalf("expected observation sync id to be persisted")
	}

	var promptSyncID string
	if err := s.db.QueryRow("SELECT sync_id FROM user_prompts WHERE id = ?", promptID).Scan(&promptSyncID); err != nil {
		t.Fatalf("lookup prompt sync id: %v", err)
	}
	if promptSyncID == "" {
		t.Fatalf("expected prompt sync id to be persisted")
	}

	if mutations[0].Entity != SyncEntityObservation || mutations[0].EntityKey != observationSyncID || mutations[0].Op != SyncOpUpsert {
		t.Fatalf("unexpected observation insert mutation: %+v", mutations[0])
	}
	if mutations[1].Entity != SyncEntityObservation || mutations[1].EntityKey != observationSyncID || mutations[1].Op != SyncOpUpsert {
		t.Fatalf("unexpected observation update mutation: %+v", mutations[1])
	}
	if mutations[2].Entity != SyncEntityObservation || mutations[2].EntityKey != observationSyncID || mutations[2].Op != SyncOpDelete {
		t.Fatalf("unexpected observation delete mutation: %+v", mutations[2])
	}
	if mutations[3].Entity != SyncEntityPrompt || mutations[3].EntityKey != promptSyncID || mutations[3].Op != SyncOpUpsert {
		t.Fatalf("unexpected prompt mutation: %+v", mutations[3])
	}
	if mutations[4].Entity != SyncEntitySession || mutations[4].EntityKey != "sync-session" || mutations[4].Op != SyncOpUpsert {
		t.Fatalf("unexpected end session mutation: %+v", mutations[4])
	}

	var deletedPayload map[string]any
	if err := json.Unmarshal([]byte(mutations[2].Payload), &deletedPayload); err != nil {
		t.Fatalf("decode delete payload: %v", err)
	}
	if deletedPayload["sync_id"] != observationSyncID {
		t.Fatalf("expected delete payload sync id %q, got %#v", observationSyncID, deletedPayload["sync_id"])
	}
	if deletedPayload["deleted"] != true {
		t.Fatalf("expected delete payload to mark deleted=true, got %#v", deletedPayload["deleted"])
	}

	if err := s.AckSyncMutations(DefaultSyncTargetKey, mutations[2].Seq); err != nil {
		t.Fatalf("ack sync mutations: %v", err)
	}
	remaining, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list remaining sync mutations: %v", err)
	}
	if len(remaining) != 2 || remaining[0].Entity != SyncEntityPrompt || remaining[1].Entity != SyncEntitySession {
		t.Fatalf("expected prompt and end-session mutations to remain pending, got %+v", remaining)
	}
}

func TestStoreLocalSyncFoundationStateHelpers(t *testing.T) {
	s := newTestStore(t)

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get initial sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecycleIdle {
		t.Fatalf("expected idle lifecycle, got %q", state.Lifecycle)
	}

	acquired, err := s.AcquireSyncLease(DefaultSyncTargetKey, "worker-a", 2*time.Minute, time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("acquire first lease: %v", err)
	}
	if !acquired {
		t.Fatalf("expected first lease acquisition to succeed")
	}

	acquired, err = s.AcquireSyncLease(DefaultSyncTargetKey, "worker-b", 2*time.Minute, time.Date(2026, 3, 7, 12, 1, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("acquire conflicting lease: %v", err)
	}
	if acquired {
		t.Fatalf("expected conflicting lease acquisition to fail")
	}

	if err := s.ReleaseSyncLease(DefaultSyncTargetKey, "worker-a"); err != nil {
		t.Fatalf("release lease: %v", err)
	}

	acquired, err = s.AcquireSyncLease(DefaultSyncTargetKey, "worker-b", 2*time.Minute, time.Date(2026, 3, 7, 12, 2, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("acquire released lease: %v", err)
	}
	if !acquired {
		t.Fatalf("expected lease acquisition after release to succeed")
	}

	if err := s.MarkSyncFailure(DefaultSyncTargetKey, "timeout talking to cloud", time.Date(2026, 3, 7, 12, 10, 0, 0, time.UTC)); err != nil {
		t.Fatalf("mark sync failure: %v", err)
	}

	state, err = s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get degraded sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecycleDegraded {
		t.Fatalf("expected degraded lifecycle, got %q", state.Lifecycle)
	}
	if state.ConsecutiveFailures != 1 {
		t.Fatalf("expected failure count 1, got %d", state.ConsecutiveFailures)
	}
	if state.LastError == nil || *state.LastError != "timeout talking to cloud" {
		t.Fatalf("expected last error to be stored, got %+v", state.LastError)
	}
	if state.BackoffUntil == nil || *state.BackoffUntil != "2026-03-07T12:10:00Z" {
		t.Fatalf("expected backoff timestamp to be stored, got %+v", state.BackoffUntil)
	}

	if err := s.MarkSyncHealthy(DefaultSyncTargetKey); err != nil {
		t.Fatalf("mark sync healthy: %v", err)
	}

	state, err = s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get healthy sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecycleHealthy {
		t.Fatalf("expected healthy lifecycle, got %q", state.Lifecycle)
	}
	if state.ConsecutiveFailures != 0 || state.LastError != nil || state.BackoffUntil != nil {
		t.Fatalf("expected healthy state to clear failure metadata, got %+v", state)
	}
}

func TestAckSyncMutationSeqsRefreshesProjectScopedState(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.CreateSession("sess-proj", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj",
		Type:      "note",
		Title:     "proj scoped",
		Content:   "pending",
		Project:   "proj-a",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 20)
	if err != nil {
		t.Fatalf("list pending mutations: %v", err)
	}
	if len(mutations) < 2 {
		t.Fatalf("expected at least session + observation mutations, got %+v", mutations)
	}

	projectTarget := syncTargetKeyForProject("proj-a")
	before, err := s.GetSyncState(projectTarget)
	if err != nil {
		t.Fatalf("get project sync state before ack: %v", err)
	}
	if before.Lifecycle != SyncLifecyclePending {
		t.Fatalf("expected project lifecycle pending before ack, got %q", before.Lifecycle)
	}

	seqs := make([]int64, 0, len(mutations))
	for _, mutation := range mutations {
		if mutation.Project == "proj-a" {
			seqs = append(seqs, mutation.Seq)
		}
	}
	if len(seqs) == 0 {
		t.Fatalf("expected project-scoped pending mutations, got %+v", mutations)
	}

	if err := s.AckSyncMutationSeqs(DefaultSyncTargetKey, seqs); err != nil {
		t.Fatalf("ack project mutation seqs: %v", err)
	}

	after, err := s.GetSyncState(projectTarget)
	if err != nil {
		t.Fatalf("get project sync state after ack: %v", err)
	}
	if after.Lifecycle != SyncLifecycleHealthy {
		t.Fatalf("expected project lifecycle healthy after ack, got %q", after.Lifecycle)
	}
	if after.LastAckedSeq < after.LastEnqueuedSeq {
		t.Fatalf("expected project ack counters reconciled, got enqueued=%d acked=%d", after.LastEnqueuedSeq, after.LastAckedSeq)
	}
	if after.ReasonCode != nil || after.ReasonMessage != nil || after.LastError != nil || after.BackoffUntil != nil {
		t.Fatalf("expected ack reconciliation to clear degraded metadata for healthy state, got %+v", after)
	}

	hasPending, err := s.HasPendingSyncMutationsForProject("proj-a")
	if err != nil {
		t.Fatalf("pending project mutations query: %v", err)
	}
	if hasPending {
		t.Fatalf("expected no pending project mutations after ack")
	}
}

func TestAckSyncMutationsRefreshesProjectStateAndClearsDegradedMetadata(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}
	if err := s.CreateSession("sess-proj", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj",
		Type:      "note",
		Title:     "proj scoped",
		Content:   "pending",
		Project:   "proj-a",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	projectTarget := syncTargetKeyForProject("proj-a")
	if err := s.MarkSyncFailure(projectTarget, "seed degraded before ack", time.Now().UTC().Add(-45*time.Second)); err != nil {
		t.Fatalf("seed degraded project state: %v", err)
	}

	allMutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 20)
	if err != nil {
		t.Fatalf("list pending mutations: %v", err)
	}
	var maxProjectSeq int64
	for _, mutation := range allMutations {
		if mutation.Project == "proj-a" && mutation.Seq > maxProjectSeq {
			maxProjectSeq = mutation.Seq
		}
	}
	if maxProjectSeq == 0 {
		t.Fatalf("expected pending project mutations, got %+v", allMutations)
	}

	if err := s.AckSyncMutations(DefaultSyncTargetKey, maxProjectSeq); err != nil {
		t.Fatalf("ack sync mutations: %v", err)
	}

	state, err := s.GetSyncState(projectTarget)
	if err != nil {
		t.Fatalf("get project sync state after ack: %v", err)
	}
	if state.Lifecycle != SyncLifecycleHealthy {
		t.Fatalf("expected project lifecycle healthy after full ack, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.ReasonMessage != nil || state.LastError != nil || state.BackoffUntil != nil {
		t.Fatalf("expected healthy project state to clear degraded metadata, got %+v", state)
	}
}

func TestAckSyncMutationsPreservesActivelyDegradedProjectState(t *testing.T) {
	s := newTestStore(t)
	targetKey := syncTargetKeyForProject("proj-a")
	if err := s.MarkSyncBlocked(targetKey, "blocked_unenrolled", "project is blocked by policy"); err != nil {
		t.Fatalf("seed actively degraded state: %v", err)
	}

	if err := s.AckSyncMutations(DefaultSyncTargetKey, 1); err != nil {
		t.Fatalf("ack sync mutations: %v", err)
	}

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecycleDegraded {
		t.Fatalf("expected actively degraded state to remain degraded, got %q", state.Lifecycle)
	}
	if state.ReasonCode == nil || *state.ReasonCode != "blocked_unenrolled" {
		t.Fatalf("expected blocked_unenrolled reason to be preserved, got %v", state.ReasonCode)
	}
}

func TestSyncStateDeterministicReasonCodes(t *testing.T) {
	s := newTestStore(t)

	tests := []struct {
		name      string
		mark      func() error
		reason    string
		msgSubstr string
	}{
		{
			name: "blocked unenrolled",
			mark: func() error {
				return s.MarkSyncBlocked(DefaultSyncTargetKey, "blocked_unenrolled", "project not enrolled for cloud replication")
			},
			reason:    "blocked_unenrolled",
			msgSubstr: "not enrolled",
		},
		{
			name: "paused",
			mark: func() error {
				return s.MarkSyncPaused(DefaultSyncTargetKey, "cloud sync paused by organization policy")
			},
			reason:    "paused",
			msgSubstr: "paused",
		},
		{
			name: "auth required",
			mark: func() error {
				return s.MarkSyncAuthRequired(DefaultSyncTargetKey, "cloud token is missing")
			},
			reason:    "auth_required",
			msgSubstr: "missing",
		},
		{
			name: "transport failed",
			mark: func() error {
				return s.MarkSyncFailure(DefaultSyncTargetKey, "dial tcp timeout", time.Date(2026, 4, 22, 12, 0, 0, 0, time.UTC))
			},
			reason:    "transport_failed",
			msgSubstr: "timeout",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.mark(); err != nil {
				t.Fatalf("mark sync state: %v", err)
			}

			state, err := s.GetSyncState(DefaultSyncTargetKey)
			if err != nil {
				t.Fatalf("get sync state: %v", err)
			}
			if state.ReasonCode == nil || *state.ReasonCode != tc.reason {
				t.Fatalf("expected reason_code=%q, got %+v", tc.reason, state.ReasonCode)
			}
			if state.ReasonMessage == nil || !strings.Contains(*state.ReasonMessage, tc.msgSubstr) {
				t.Fatalf("expected reason_message containing %q, got %+v", tc.msgSubstr, state.ReasonMessage)
			}
		})
	}

	if err := s.MarkSyncHealthy(DefaultSyncTargetKey); err != nil {
		t.Fatalf("mark healthy: %v", err)
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.ReasonCode != nil || state.ReasonMessage != nil {
		t.Fatalf("expected healthy state to clear reasons, got code=%v message=%v", state.ReasonCode, state.ReasonMessage)
	}
}

func TestUpgradeStateSnapshotLifecycle(t *testing.T) {
	s := newTestStore(t)
	project := "upgrade-proj"

	initial, err := s.GetCloudUpgradeState(project)
	if err != nil {
		t.Fatalf("get initial cloud upgrade state: %v", err)
	}
	if initial != nil {
		t.Fatalf("expected nil initial upgrade state, got %+v", initial)
	}

	snapshot := CloudUpgradeSnapshot{
		Captured:        true,
		ProjectEnrolled: false,
	}
	state := CloudUpgradeState{
		Project:          project,
		Stage:            UpgradeStageBootstrapEnrolled,
		RepairClass:      UpgradeRepairClassRepairable,
		Snapshot:         snapshot,
		LastErrorCode:    "upgrade_blocked_manual",
		LastErrorMessage: "manual fix required",
	}
	if err := s.SaveCloudUpgradeState(state); err != nil {
		t.Fatalf("save upgrade state: %v", err)
	}

	stored, err := s.GetCloudUpgradeState(project)
	if err != nil {
		t.Fatalf("get stored cloud upgrade state: %v", err)
	}
	if stored == nil {
		t.Fatal("expected stored upgrade state")
	}
	if stored.Stage != UpgradeStageBootstrapEnrolled {
		t.Fatalf("expected stage %q, got %q", UpgradeStageBootstrapEnrolled, stored.Stage)
	}
	if !stored.Snapshot.Captured || stored.Snapshot.ProjectEnrolled {
		t.Fatalf("expected snapshot to roundtrip, got %+v", stored.Snapshot)
	}

	allowed, err := s.CanRollbackCloudUpgrade(project)
	if err != nil {
		t.Fatalf("can rollback before verification: %v", err)
	}
	if !allowed {
		t.Fatal("expected rollback allowed before bootstrap verification")
	}

	state.Stage = UpgradeStageBootstrapVerified
	if err := s.SaveCloudUpgradeState(state); err != nil {
		t.Fatalf("save verified stage: %v", err)
	}

	allowed, err = s.CanRollbackCloudUpgrade(project)
	if err != nil {
		t.Fatalf("can rollback after verification: %v", err)
	}
	if allowed {
		t.Fatal("expected rollback blocked after bootstrap verification")
	}

	if err := s.ClearCloudUpgradeState(project); err != nil {
		t.Fatalf("clear upgrade state: %v", err)
	}

	afterClear, err := s.GetCloudUpgradeState(project)
	if err != nil {
		t.Fatalf("get cleared upgrade state: %v", err)
	}
	if afterClear != nil {
		t.Fatalf("expected nil upgrade state after clear, got %+v", afterClear)
	}
}

func TestCloudUpgradeSnapshotMigrationRedactsAndPreservesOnlyTrustedCaptures(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store before legacy seed: %v", err)
	}

	const token = "test-legacy-token-must-not-remain-in-sqlite"
	testCases := []struct {
		project  string
		stage    string
		snapshot string
		want     CloudUpgradeSnapshot
	}{
		{"legacy-captured", UpgradeStageDoctorReady, fmt.Sprintf(`{"cloud_config_present":true,"cloud_config_json":"%s","project_enrolled":true}`, token), CloudUpgradeSnapshot{Captured: true, ProjectEnrolled: true}},
		{"legacy-doctor", UpgradeStageDoctorBlocked, `{"cloud_config_present":false,"project_enrolled":false}`, CloudUpgradeSnapshot{}},
		{"legacy-repair", UpgradeStageRepairApplied, `{"cloud_config_present":false,"project_enrolled":false}`, CloudUpgradeSnapshot{}},
		{"legacy-bootstrap-enrolled", UpgradeStageBootstrapEnrolled, `{"cloud_config_present":true,"project_enrolled":false}`, CloudUpgradeSnapshot{Captured: true}},
		{"legacy-bootstrap-pushed", UpgradeStageBootstrapPushed, `{"cloud_config_present":true,"project_enrolled":false}`, CloudUpgradeSnapshot{Captured: true}},
		{"current-doctor", UpgradeStageDoctorReady, `{"captured":false,"project_enrolled":false}`, CloudUpgradeSnapshot{}},
		{"current-repair", UpgradeStageRepairApplied, `{"captured":false,"project_enrolled":false}`, CloudUpgradeSnapshot{}},
		{"malformed-enrolled", UpgradeStageBootstrapEnrolled, `{"captured":`, CloudUpgradeSnapshot{}},
		{"malformed-pushed", UpgradeStageBootstrapPushed, `{"captured":`, CloudUpgradeSnapshot{}},
	}
	raw, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open raw store: %v", err)
	}
	for _, tc := range testCases {
		if _, err := raw.Exec(`INSERT INTO cloud_upgrade_state (project, stage, snapshot_json) VALUES (?, ?, ?)`, tc.project, tc.stage, tc.snapshot); err != nil {
			_ = raw.Close()
			t.Fatalf("seed %s snapshot: %v", tc.project, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw store: %v", err)
	}

	s, err = New(cfg)
	if err != nil {
		t.Fatalf("reopen migrated store: %v", err)
	}

	for _, tc := range testCases {
		state, err := s.GetCloudUpgradeState(tc.project)
		if err != nil || state == nil || state.Snapshot != tc.want {
			t.Fatalf("migrate %s snapshot: state=%+v err=%v", tc.project, state, err)
		}
		if tc.want.Captured {
			continue
		}
		allowed, err := s.CanRollbackCloudUpgrade(tc.project)
		if err != nil || allowed {
			t.Fatalf("uncaptured %s snapshot must not allow rollback: allowed=%t err=%v", tc.project, allowed, err)
		}
	}
	var snapshotJSON string
	if err := s.DB().QueryRow(`SELECT snapshot_json FROM cloud_upgrade_state WHERE project = ?`, "legacy-captured").Scan(&snapshotJSON); err != nil || strings.Contains(snapshotJSON, token) || strings.Contains(snapshotJSON, `"token"`) || strings.Contains(snapshotJSON, "cloud_config") {
		t.Fatalf("legacy credential material remained in snapshot: %s (%v)", snapshotJSON, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close migrated store: %v", err)
	}
	s, err = New(cfg)
	if err != nil {
		t.Fatalf("reopen idempotently redacted store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	state, err := s.GetCloudUpgradeState("legacy-captured")
	if err != nil || state == nil || !state.Snapshot.Captured || !state.Snapshot.ProjectEnrolled {
		t.Fatalf("idempotent migration lost captured snapshot: state=%+v err=%v", state, err)
	}
}

func TestUpgradeRepairDryRunAndApply(t *testing.T) {
	t.Run("dry-run is deterministic and non-mutating", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("repair-s1", "repair-proj", "/tmp/repair"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "repair-s1", Type: "decision", Title: "t", Content: "c", Project: "repair-proj", Scope: "project"}); err != nil {
			t.Fatalf("add observation: %v", err)
		}
		if _, err := s.AddPrompt(AddPromptParams{SessionID: "repair-s1", Content: "p", Project: "repair-proj"}); err != nil {
			t.Fatalf("add prompt: %v", err)
		}
		if err := s.EnrollProject("repair-proj"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}

		if _, err := s.execHook(s.db, `
			DELETE FROM sync_mutations
			WHERE seq IN (
				SELECT seq FROM sync_mutations WHERE project = ? AND entity = ? ORDER BY seq ASC LIMIT 1
			)
		`, "repair-proj", SyncEntityObservation); err != nil {
			t.Fatalf("delete mutation for repair setup: %v", err)
		}

		beforeCount := 0
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ?`, "repair-proj").Scan(&beforeCount); err != nil {
			t.Fatalf("count before dry-run: %v", err)
		}

		report1, err := s.RepairCloudUpgrade("repair-proj", false)
		if err != nil {
			t.Fatalf("dry-run repair: %v", err)
		}
		report2, err := s.RepairCloudUpgrade("repair-proj", false)
		if err != nil {
			t.Fatalf("second dry-run repair: %v", err)
		}
		if report1 != report2 {
			t.Fatalf("expected deterministic dry-run report, got %+v and %+v", report1, report2)
		}
		if report1.Class != UpgradeRepairClassRepairable {
			t.Fatalf("expected repairable class, got %+v", report1)
		}

		afterCount := 0
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ?`, "repair-proj").Scan(&afterCount); err != nil {
			t.Fatalf("count after dry-run: %v", err)
		}
		if beforeCount != afterCount {
			t.Fatalf("dry-run must not mutate local state, before=%d after=%d", beforeCount, afterCount)
		}
	})

	t.Run("apply backfills safe local fixes", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("repair-s2", "repair-apply", "/tmp/repair-apply"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "repair-s2", Type: "decision", Title: "t", Content: "c", Project: "repair-apply", Scope: "project"}); err != nil {
			t.Fatalf("add observation: %v", err)
		}
		if err := s.EnrollProject("repair-apply"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}
		if _, err := s.execHook(s.db, `
			DELETE FROM sync_mutations
			WHERE seq IN (
				SELECT seq FROM sync_mutations WHERE project = ? AND entity = ? ORDER BY seq ASC LIMIT 1
			)
		`, "repair-apply", SyncEntityObservation); err != nil {
			t.Fatalf("delete mutation for apply setup: %v", err)
		}

		report, err := s.RepairCloudUpgrade("repair-apply", true)
		if err != nil {
			t.Fatalf("apply repair: %v", err)
		}
		if report.Class != UpgradeRepairClassRepairable || !report.Applied {
			t.Fatalf("expected applied repairable result, got %+v", report)
		}

		pending, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 20)
		if err != nil {
			t.Fatalf("list pending mutations: %v", err)
		}
		foundObservation := false
		for _, mutation := range pending {
			if mutation.Project == "repair-apply" && mutation.Entity == SyncEntityObservation {
				foundObservation = true
				break
			}
		}
		if !foundObservation {
			t.Fatal("expected observation mutation to be backfilled by apply")
		}
	})

	t.Run("blocked ambiguity is not auto-mutated", func(t *testing.T) {
		s := newTestStore(t)
		report, err := s.RepairCloudUpgrade("unregistered-proj", true)
		if err != nil {
			t.Fatalf("blocked repair report: %v", err)
		}
		if report.Class != UpgradeRepairClassBlocked || report.Applied {
			t.Fatalf("expected blocked non-applied report, got %+v", report)
		}
	})

	t.Run("auth and policy blockers are manual-action-required", func(t *testing.T) {
		tests := []struct {
			name       string
			reasonCode string
			message    string
			wantClass  string
		}{
			{name: "auth required", reasonCode: "auth_required", message: "token expired", wantClass: UpgradeRepairClassPolicy},
			{name: "policy forbidden", reasonCode: "policy_forbidden", message: "project denied by org policy", wantClass: UpgradeRepairClassPolicy},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				s := newTestStore(t)
				if err := s.MarkSyncBlocked("cloud:repair-policy", tc.reasonCode, tc.message); err != nil {
					t.Fatalf("seed sync blocked state: %v", err)
				}

				report, err := s.RepairCloudUpgrade("repair-policy", true)
				if err != nil {
					t.Fatalf("repair report: %v", err)
				}
				if report.Class != tc.wantClass || report.Applied {
					t.Fatalf("expected class=%s applied=false, got %+v", tc.wantClass, report)
				}
				if !strings.Contains(report.Message, "manual-action-required") {
					t.Fatalf("expected manual-action-required guidance, got %q", report.Message)
				}
			})
		}
	})

	t.Run("legacy mutation required fields are detected and repaired from authoritative local state", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("legacy-s1", "legacy-proj", "/tmp/legacy"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "legacy-s1", Type: "decision", Title: "Authoritative title", Content: "Authoritative content", Project: "legacy-proj", Scope: "project"}); err != nil {
			t.Fatalf("add observation: %v", err)
		}
		if err := s.EnrollProject("legacy-proj"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}

		var syncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE session_id = ? ORDER BY id DESC LIMIT 1`, "legacy-s1").Scan(&syncID); err != nil {
			t.Fatalf("lookup observation sync id: %v", err)
		}

		payload := `{"sync_id":"` + syncID + `","session_id":"legacy-s1","type":"decision","content":"legacy payload missing title","scope":"project"}`
		if _, err := s.execHook(s.db,
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey,
			SyncEntityObservation,
			syncID,
			SyncOpUpsert,
			payload,
			SyncSourceLocal,
			"legacy-proj",
		); err != nil {
			t.Fatalf("insert malformed legacy mutation: %v", err)
		}

		diagnosis, err := s.DiagnoseCloudUpgradeLegacyMutations("legacy-proj")
		if err != nil {
			t.Fatalf("diagnose legacy mutations: %v", err)
		}
		if diagnosis.RepairableCount == 0 || diagnosis.BlockedCount != 0 {
			t.Fatalf("expected repairable-only diagnosis, got %+v", diagnosis)
		}
		if len(diagnosis.Findings) == 0 || !diagnosis.Findings[0].Repairable {
			t.Fatalf("expected at least one repairable finding, got %+v", diagnosis.Findings)
		}

		report, err := s.RepairCloudUpgrade("legacy-proj", true)
		if err != nil {
			t.Fatalf("repair legacy payload gaps: %v", err)
		}
		if report.Class != UpgradeRepairClassRepairable || !report.Applied {
			t.Fatalf("expected applied repairable result, got %+v", report)
		}

		var repairedPayload string
		if err := s.db.QueryRow(`
			SELECT payload FROM sync_mutations
			WHERE target_key = ? AND project = ? AND entity = ? AND entity_key = ? AND op = ?
			ORDER BY seq DESC LIMIT 1
		`, DefaultSyncTargetKey, "legacy-proj", SyncEntityObservation, syncID, SyncOpUpsert).Scan(&repairedPayload); err != nil {
			t.Fatalf("load repaired payload: %v", err)
		}
		var repaired syncObservationPayload
		if err := decodeSyncPayload([]byte(repairedPayload), &repaired); err != nil {
			t.Fatalf("decode repaired payload: %v", err)
		}
		if strings.TrimSpace(repaired.Title) == "" {
			t.Fatalf("expected repaired payload title from authoritative local observation, got %+v", repaired)
		}

		after, err := s.DiagnoseCloudUpgradeLegacyMutations("legacy-proj")
		if err != nil {
			t.Fatalf("diagnose after repair: %v", err)
		}
		if after.RepairableCount != 0 || after.BlockedCount != 0 || len(after.Findings) != 0 {
			t.Fatalf("expected no remaining legacy findings after repair, got %+v", after)
		}
	})

	t.Run("legacy prompt repair retains authoritative inbox identity", func(t *testing.T) {
		for _, tc := range []struct {
			name, localID, suppliedID, wantID string
		}{
			{"missing identity", "local-inbox", "", "local-inbox"},
			{"supplied identity", "local-inbox", "supplied-inbox", "supplied-inbox"},
			{"no local identity", "", "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newTestStore(t)
				if err := s.CreateSession("prompt-repair-session", "prompt-repair-project", "/tmp/prompt-repair"); err != nil {
					t.Fatalf("create session: %v", err)
				}
				if _, err := s.AddPrompt(AddPromptParams{SessionID: "prompt-repair-session", Project: "prompt-repair-project", Content: "authoritative content", SourceInboxID: tc.localID}); err != nil {
					t.Fatalf("add prompt: %v", err)
				}
				if err := s.EnrollProject("prompt-repair-project"); err != nil {
					t.Fatalf("enroll project: %v", err)
				}
				var syncID string
				if err := s.db.QueryRow(`SELECT sync_id FROM user_prompts WHERE session_id = ?`, "prompt-repair-session").Scan(&syncID); err != nil {
					t.Fatalf("lookup prompt sync ID: %v", err)
				}
				legacy, err := json.Marshal(syncPromptPayload{SyncID: syncID, SessionID: "prompt-repair-session", SourceInboxID: tc.suppliedID})
				if err != nil {
					t.Fatalf("encode legacy payload: %v", err)
				}
				if _, err := s.execHook(s.db, `UPDATE sync_mutations SET payload = ? WHERE entity = ? AND entity_key = ? AND op = ?`, string(legacy), SyncEntityPrompt, syncID, SyncOpUpsert); err != nil {
					t.Fatalf("seed legacy mutation: %v", err)
				}
				report, err := s.RepairCloudUpgrade("prompt-repair-project", true)
				if err != nil {
					t.Fatalf("repair legacy prompt: %v", err)
				}
				if !report.Applied {
					t.Fatalf("expected applied repair, got %+v", report)
				}
				var payload string
				if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ? ORDER BY seq DESC LIMIT 1`, SyncEntityPrompt, syncID, SyncOpUpsert).Scan(&payload); err != nil {
					t.Fatalf("load repaired payload: %v", err)
				}
				var repaired syncPromptPayload
				if err := decodeSyncPayload([]byte(payload), &repaired); err != nil {
					t.Fatalf("decode repaired payload: %v", err)
				}
				if repaired.SourceInboxID != tc.wantID || repaired.Content != "authoritative content" {
					t.Fatalf("repaired prompt = %+v, want inbox ID %q and authoritative content", repaired, tc.wantID)
				}
			})
		}
	})

	t.Run("legacy relation mutation payload is repaired from authoritative local relation", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("legacy-rel-s1", "legacy-rel-proj", "/tmp/legacy-rel"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		sourceID, err := s.AddObservation(AddObservationParams{SessionID: "legacy-rel-s1", Type: "decision", Title: "Source", Content: "Source content", Project: "legacy-rel-proj", Scope: "project"})
		if err != nil {
			t.Fatalf("add source observation: %v", err)
		}
		targetID, err := s.AddObservation(AddObservationParams{SessionID: "legacy-rel-s1", Type: "decision", Title: "Target", Content: "Target content", Project: "legacy-rel-proj", Scope: "project"})
		if err != nil {
			t.Fatalf("add target observation: %v", err)
		}
		if err := s.EnrollProject("legacy-rel-proj"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}

		var sourceSyncID, targetSyncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, sourceID).Scan(&sourceSyncID); err != nil {
			t.Fatalf("lookup source sync id: %v", err)
		}
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, targetID).Scan(&targetSyncID); err != nil {
			t.Fatalf("lookup target sync id: %v", err)
		}
		rel, err := s.SaveRelation(SaveRelationParams{SyncID: "rel-legacy-repair", SourceID: sourceSyncID, TargetID: targetSyncID})
		if err != nil {
			t.Fatalf("save relation: %v", err)
		}
		reason := "same decision"
		if _, err := s.JudgeRelation(JudgeRelationParams{
			JudgmentID:    rel.SyncID,
			Relation:      RelationCompatible,
			Reason:        &reason,
			MarkedByActor: "engram-test",
			MarkedByKind:  "system",
			SessionID:     "legacy-rel-s1",
		}); err != nil {
			t.Fatalf("judge relation: %v", err)
		}

		legacyPayload := `{"sync_id":"rel-legacy-repair","source_id":"` + sourceSyncID + `","target_id":"` + targetSyncID + `","relation":"compatible"}`
		if _, err := s.execHook(s.db, `
			UPDATE sync_mutations
			SET payload = ?
			WHERE target_key = ? AND project = ? AND entity = ? AND entity_key = ? AND op = ? AND acked_at IS NULL
		`, legacyPayload, DefaultSyncTargetKey, "legacy-rel-proj", SyncEntityRelation, rel.SyncID, SyncOpUpsert); err != nil {
			t.Fatalf("seed legacy relation payload: %v", err)
		}

		diagnosis, err := s.DiagnoseCloudUpgradeLegacyMutations("legacy-rel-proj")
		if err != nil {
			t.Fatalf("diagnose relation legacy mutation: %v", err)
		}
		if diagnosis.RepairableCount == 0 || diagnosis.BlockedCount != 0 {
			t.Fatalf("expected relation payload to be repairable-only, got %+v", diagnosis)
		}

		report, err := s.RepairCloudUpgrade("legacy-rel-proj", true)
		if err != nil {
			t.Fatalf("repair relation legacy payload: %v", err)
		}
		if report.Class != UpgradeRepairClassRepairable || !report.Applied {
			t.Fatalf("expected applied repairable relation result, got %+v", report)
		}

		var repairedPayload string
		if err := s.db.QueryRow(`
			SELECT payload FROM sync_mutations
			WHERE target_key = ? AND project = ? AND entity = ? AND entity_key = ? AND op = ?
			ORDER BY seq DESC LIMIT 1
		`, DefaultSyncTargetKey, "legacy-rel-proj", SyncEntityRelation, rel.SyncID, SyncOpUpsert).Scan(&repairedPayload); err != nil {
			t.Fatalf("load repaired relation payload: %v", err)
		}
		var repaired syncRelationPayload
		if err := decodeSyncPayload([]byte(repairedPayload), &repaired); err != nil {
			t.Fatalf("decode repaired relation payload: %v", err)
		}
		if strings.TrimSpace(repaired.JudgmentStatus) == "" || repaired.MarkedByActor == nil || strings.TrimSpace(*repaired.MarkedByActor) == "" || repaired.MarkedByKind == nil || strings.TrimSpace(*repaired.MarkedByKind) == "" || strings.TrimSpace(repaired.Project) == "" {
			t.Fatalf("expected repaired payload to include required relation fields, got %+v", repaired)
		}
	})

	t.Run("legacy relation mutation stays blocked when provenance cannot be inferred", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("legacy-rel-blocked-s1", "legacy-rel-blocked", "/tmp/legacy-rel-blocked"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		sourceID, err := s.AddObservation(AddObservationParams{SessionID: "legacy-rel-blocked-s1", Type: "decision", Title: "Source", Content: "Source content", Project: "legacy-rel-blocked", Scope: "project"})
		if err != nil {
			t.Fatalf("add source observation: %v", err)
		}
		targetID, err := s.AddObservation(AddObservationParams{SessionID: "legacy-rel-blocked-s1", Type: "decision", Title: "Target", Content: "Target content", Project: "legacy-rel-blocked", Scope: "project"})
		if err != nil {
			t.Fatalf("add target observation: %v", err)
		}
		if err := s.EnrollProject("legacy-rel-blocked"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}

		var sourceSyncID, targetSyncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, sourceID).Scan(&sourceSyncID); err != nil {
			t.Fatalf("lookup source sync id: %v", err)
		}
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, targetID).Scan(&targetSyncID); err != nil {
			t.Fatalf("lookup target sync id: %v", err)
		}
		if _, err := s.SaveRelation(SaveRelationParams{SyncID: "rel-legacy-blocked", SourceID: sourceSyncID, TargetID: targetSyncID}); err != nil {
			t.Fatalf("save relation: %v", err)
		}
		payload := `{"sync_id":"rel-legacy-blocked","source_id":"` + sourceSyncID + `","target_id":"` + targetSyncID + `","relation":"compatible","project":"legacy-rel-blocked"}`
		if _, err := s.execHook(s.db,
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey,
			SyncEntityRelation,
			"rel-legacy-blocked",
			SyncOpUpsert,
			payload,
			SyncSourceLocal,
			"legacy-rel-blocked",
		); err != nil {
			t.Fatalf("insert relation mutation: %v", err)
		}

		diagnosis, err := s.DiagnoseCloudUpgradeLegacyMutations("legacy-rel-blocked")
		if err != nil {
			t.Fatalf("diagnose blocked relation legacy mutation: %v", err)
		}
		if diagnosis.BlockedCount != 1 || diagnosis.RepairableCount != 0 || !strings.Contains(diagnosis.Findings[0].Message, "marked_by_actor") || !strings.Contains(diagnosis.Findings[0].Message, "marked_by_kind") {
			t.Fatalf("expected missing provenance to remain blocked, got %+v", diagnosis)
		}
	})

	// Regression test for GitHub issue #446: when both repairable and blocked
	// mutations coexist, RepairCloudUpgrade(apply=true) must apply the
	// repairable subset and return Applied:true with Class=Blocked (and the
	// message must reference the actual blocker, not the low-seq repairable
	// entry that happens to be first in Findings order).
	t.Run("partial apply: repairable mutations applied even when a blocker is queued", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("partial-repair-s1", "partial-repair-proj", "/tmp/partial-repair"); err != nil {
			t.Fatalf("create session: %v", err)
		}

		// Create an observation so we have authoritative local state for the
		// repairable mutation.
		obsID, err := s.AddObservation(AddObservationParams{
			SessionID: "partial-repair-s1",
			Type:      "decision",
			Title:     "Authoritative title",
			Content:   "Authoritative content",
			Project:   "partial-repair-proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add observation: %v", err)
		}
		if err := s.EnrollProject("partial-repair-proj"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}

		// Look up the observation's sync_id for payload construction.
		var obsSyncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, obsID).Scan(&obsSyncID); err != nil {
			t.Fatalf("lookup observation sync_id: %v", err)
		}

		// Insert a REPAIRABLE observation mutation (missing title — low seq,
		// will naturally come before the blocker we insert next).
		repairablePayload := `{"sync_id":"` + obsSyncID + `","session_id":"partial-repair-s1","type":"decision","content":"legacy payload missing title","scope":"project"}`
		if _, err := s.execHook(s.db,
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey,
			SyncEntityObservation,
			obsSyncID,
			SyncOpUpsert,
			repairablePayload,
			SyncSourceLocal,
			"partial-repair-proj",
		); err != nil {
			t.Fatalf("insert repairable observation mutation: %v", err)
		}

		// Create two observations for source/target of the relation we use as
		// the blocker mutation.
		srcID, err := s.AddObservation(AddObservationParams{SessionID: "partial-repair-s1", Type: "decision", Title: "Src", Content: "src", Project: "partial-repair-proj", Scope: "project"})
		if err != nil {
			t.Fatalf("add source observation: %v", err)
		}
		dstID, err := s.AddObservation(AddObservationParams{SessionID: "partial-repair-s1", Type: "decision", Title: "Dst", Content: "dst", Project: "partial-repair-proj", Scope: "project"})
		if err != nil {
			t.Fatalf("add dest observation: %v", err)
		}
		var srcSyncID, dstSyncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, srcID).Scan(&srcSyncID); err != nil {
			t.Fatalf("lookup src sync_id: %v", err)
		}
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, dstID).Scan(&dstSyncID); err != nil {
			t.Fatalf("lookup dst sync_id: %v", err)
		}

		// Insert a BLOCKED relation mutation (missing provenance — high seq,
		// comes after the repairable entry so Findings[0] would point to the
		// repairable entry without the fix).
		const blockerEntityKey = "rel-partial-blocked-446"
		blockerPayload := `{"sync_id":"` + blockerEntityKey + `","source_id":"` + srcSyncID + `","target_id":"` + dstSyncID + `","relation":"compatible","project":"partial-repair-proj"}`
		if _, err := s.execHook(s.db,
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey,
			SyncEntityRelation,
			blockerEntityKey,
			SyncOpUpsert,
			blockerPayload,
			SyncSourceLocal,
			"partial-repair-proj",
		); err != nil {
			t.Fatalf("insert blocked relation mutation: %v", err)
		}

		// Confirm pre-conditions: diagnosis must see exactly one repairable
		// and one blocked entry.
		diag, err := s.DiagnoseCloudUpgradeLegacyMutations("partial-repair-proj")
		if err != nil {
			t.Fatalf("pre-condition diagnose: %v", err)
		}
		if diag.RepairableCount != 1 || diag.BlockedCount != 1 {
			t.Fatalf("expected 1 repairable + 1 blocked pre-condition, got %+v", diag)
		}

		// Find the seq of the blocked finding so we can assert the message
		// references the right entry.
		var blockerSeq int64
		for _, f := range diag.Findings {
			if !f.Repairable {
				blockerSeq = f.Seq
				break
			}
		}
		if blockerSeq == 0 {
			t.Fatal("pre-condition: could not locate blocked finding seq")
		}
		// Also verify that Findings[0] is NOT the blocker (i.e. lowest-seq is
		// the repairable one); this is the exact condition that triggered the
		// wrong-message bug.
		if diag.Findings[0].Seq == blockerSeq {
			t.Fatalf("pre-condition: expected Findings[0] to be repairable (lowest seq), but got blocker seq=%d", blockerSeq)
		}

		// === THE ACTUAL ASSERTION ===
		// With apply=true, repairable mutations must be applied and the
		// report must still surface the blocker clearly.
		report, err := s.RepairCloudUpgrade("partial-repair-proj", true)
		if err != nil {
			t.Fatalf("repair with mixed repairable+blocker: %v", err)
		}

		// Applied MUST be true: at least the repairable mutation was applied.
		if !report.Applied {
			t.Fatalf("expected Applied=true (repairable subset was processed), got %+v", report)
		}
		// Class MUST be Blocked because the non-repairable mutation is still present.
		if report.Class != UpgradeRepairClassBlocked {
			t.Fatalf("expected Class=%q, got %q (full report: %+v)", UpgradeRepairClassBlocked, report.Class, report)
		}
		// The message must name the BLOCKER seq, not the repairable entry.
		blockerSeqStr := fmt.Sprintf("seq=%d", blockerSeq)
		if !strings.Contains(report.Message, blockerSeqStr) {
			t.Fatalf("expected message to reference blocker seq (%s), got %q", blockerSeqStr, report.Message)
		}
		// The message must also include entity_key for debuggability.
		if !strings.Contains(report.Message, blockerEntityKey) {
			t.Fatalf("expected message to include entity_key=%q, got %q", blockerEntityKey, report.Message)
		}
	})
}

func TestRollbackCloudUpgradeSafetyBoundary(t *testing.T) {
	t.Run("rollback before bootstrap verification restores snapshot enrollment", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("rb-s1", "rb-proj", "/tmp/rb"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if err := s.EnrollProject("rb-proj"); err != nil {
			t.Fatalf("seed enrolled project: %v", err)
		}
		if err := s.SaveCloudUpgradeState(CloudUpgradeState{
			Project:     "rb-proj",
			Stage:       UpgradeStageBootstrapPushed,
			RepairClass: UpgradeRepairClassRepairable,
			Snapshot: CloudUpgradeSnapshot{
				Captured:        true,
				ProjectEnrolled: false,
			},
		}); err != nil {
			t.Fatalf("seed upgrade state: %v", err)
		}

		rolledBack, err := s.RollbackCloudUpgrade("rb-proj")
		if err != nil {
			t.Fatalf("rollback before verification: %v", err)
		}
		if rolledBack.Stage != UpgradeStageRolledBack {
			t.Fatalf("expected rolled_back stage, got %q", rolledBack.Stage)
		}
		enrolled, err := s.IsProjectEnrolled("rb-proj")
		if err != nil {
			t.Fatalf("verify enrollment: %v", err)
		}
		if enrolled {
			t.Fatal("expected rollback to restore unenrolled snapshot state")
		}
	})

	t.Run("rollback after bootstrap verification fails loudly", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.SaveCloudUpgradeState(CloudUpgradeState{
			Project:     "rb-verified",
			Stage:       UpgradeStageBootstrapVerified,
			RepairClass: UpgradeRepairClassReady,
			Snapshot: CloudUpgradeSnapshot{
				Captured:        true,
				ProjectEnrolled: true,
			},
		}); err != nil {
			t.Fatalf("seed verified state: %v", err)
		}

		_, err := s.RollbackCloudUpgrade("rb-verified")
		if err == nil || !strings.Contains(err.Error(), "rollback is unavailable post-bootstrap") {
			t.Fatalf("expected loud post-boundary failure, got %v", err)
		}
	})

	t.Run("rollback rejects uncaptured checkpoints without changing enrollment", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.EnrollProject("rb-uncaptured"); err != nil {
			t.Fatalf("seed enrolled project: %v", err)
		}
		if err := s.SaveCloudUpgradeState(CloudUpgradeState{
			Project:     "rb-uncaptured",
			Stage:       UpgradeStageBootstrapPushed,
			RepairClass: UpgradeRepairClassRepairable,
		}); err != nil {
			t.Fatalf("seed uncaptured checkpoint: %v", err)
		}

		if _, err := s.RollbackCloudUpgrade("rb-uncaptured"); err == nil || !strings.Contains(err.Error(), "rollback requires a captured pre-bootstrap snapshot") {
			t.Fatalf("expected snapshot-specific rollback failure, got %v", err)
		}
		enrolled, err := s.IsProjectEnrolled("rb-uncaptured")
		if err != nil {
			t.Fatalf("verify enrollment after rejected rollback: %v", err)
		}
		if !enrolled {
			t.Fatal("rejected rollback must not unenroll the project")
		}
	})
}

func TestMarkSyncBlockedResetsConsecutiveFailures(t *testing.T) {
	s := newTestStore(t)
	if err := s.MarkSyncFailure(DefaultSyncTargetKey, "transport timeout", time.Now().UTC().Add(30*time.Second)); err != nil {
		t.Fatalf("mark sync failure: %v", err)
	}
	if err := s.MarkSyncBlocked(DefaultSyncTargetKey, "blocked_unenrolled", "project not enrolled"); err != nil {
		t.Fatalf("mark sync blocked: %v", err)
	}

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.ConsecutiveFailures != 0 {
		t.Fatalf("expected blocked state to reset consecutive failures, got %d", state.ConsecutiveFailures)
	}
}

func TestMarkSyncHealthyCreatesSyncStateWhenMissing(t *testing.T) {
	s := newTestStore(t)
	targetKey := "cloud:proj-a"

	if err := s.MarkSyncHealthy(targetKey); err != nil {
		t.Fatalf("mark healthy on missing row: %v", err)
	}

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecycleHealthy {
		t.Fatalf("expected healthy lifecycle, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.ReasonMessage != nil || state.LastError != nil {
		t.Fatalf("expected healthy state without degraded reasons/errors, got %+v", state)
	}
}

func TestLastSuccessAtChangesOnlyWhenSyncBecomesHealthy(t *testing.T) {
	s := newTestStore(t)
	targetKey := "cloud:proj-a"

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get initial sync state: %v", err)
	}
	if state.LastSuccessAt != nil {
		t.Fatalf("initial last success = %q, want NULL", *state.LastSuccessAt)
	}
	if err := s.MarkSyncHealthy(targetKey); err != nil {
		t.Fatalf("mark healthy: %v", err)
	}
	state, err = s.GetSyncState(targetKey)
	if err != nil || state.LastSuccessAt == nil {
		t.Fatalf("healthy state last success = %v, err=%v", state.LastSuccessAt, err)
	}
	want := *state.LastSuccessAt

	if err := s.MarkSyncFailure(targetKey, "timeout", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("mark failure: %v", err)
	}
	if err := s.MarkSyncPending(targetKey); err != nil {
		t.Fatalf("mark pending: %v", err)
	}
	if _, err := s.AcquireSyncLease(targetKey, "test", time.Minute, time.Now()); err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	if err := s.ReleaseSyncLease(targetKey, "test"); err != nil {
		t.Fatalf("release lease: %v", err)
	}
	if err := s.AckSyncMutations(targetKey, 0); err != nil {
		t.Fatalf("ack mutations: %v", err)
	}
	state, err = s.GetSyncState(targetKey)
	if err != nil || state.LastSuccessAt == nil || *state.LastSuccessAt != want {
		t.Fatalf("non-success lifecycle changed last success: state=%+v err=%v", state, err)
	}
}

func TestMarkSyncPendingClearsDegradedMetadata(t *testing.T) {
	s := newTestStore(t)
	targetKey := "cloud:proj-a"

	if err := s.MarkSyncFailure(targetKey, "dial tcp timeout", time.Now().UTC().Add(30*time.Second)); err != nil {
		t.Fatalf("seed degraded state: %v", err)
	}

	if err := s.MarkSyncPending(targetKey); err != nil {
		t.Fatalf("mark pending: %v", err)
	}

	state, err := s.GetSyncState(targetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecyclePending {
		t.Fatalf("expected pending lifecycle, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.ReasonMessage != nil || state.LastError != nil || state.BackoffUntil != nil {
		t.Fatalf("expected pending state to clear degraded metadata, got %+v", state)
	}
}

func TestApplyRemoteMutationIdempotent(t *testing.T) {
	s := newTestStore(t)

	create := SyncMutation{
		Seq:       41,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-session",
		Op:        SyncOpUpsert,
		Payload:   `{"id":"remote-session","project":"engram","directory":"/remote"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, create); err != nil {
		t.Fatalf("apply session mutation: %v", err)
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, create); err != nil {
		t.Fatalf("reapply session mutation: %v", err)
	}

	obsMutation := SyncMutation{
		Seq:       42,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-remote-1",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-remote-1","session_id":"remote-session","type":"decision","title":"Remote","content":"Pulled from cloud","project":"engram","scope":"project"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, obsMutation); err != nil {
		t.Fatalf("apply observation mutation: %v", err)
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, obsMutation); err != nil {
		t.Fatalf("reapply observation mutation: %v", err)
	}

	var rowCount int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM observations WHERE sync_id = ?", "obs-remote-1").Scan(&rowCount); err != nil {
		t.Fatalf("count remote observation rows: %v", err)
	}
	if rowCount != 1 {
		t.Fatalf("expected one remote observation row after idempotent upsert, got %d", rowCount)
	}

	deleteMutation := SyncMutation{
		Seq:       43,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-remote-1",
		Op:        SyncOpDelete,
		Payload:   `{"sync_id":"obs-remote-1","deleted":true}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deleteMutation); err != nil {
		t.Fatalf("apply delete mutation: %v", err)
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deleteMutation); err != nil {
		t.Fatalf("reapply delete mutation: %v", err)
	}

	if _, err := s.GetObservationBySyncID("obs-remote-1"); err == nil {
		t.Fatalf("expected pulled delete to hide observation")
	}

	pending, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending after pulled apply: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected pulled apply helpers to avoid local re-enqueue, got %+v", pending)
	}

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get sync state after pulled apply: %v", err)
	}
	if state.LastPulledSeq != 43 {
		t.Fatalf("expected last pulled seq 43, got %d", state.LastPulledSeq)
	}
}

// TestStoreHasObservationBySyncIDAnyState pins the tombstone-inclusive
// existence contract that relation imports rely on: HasObservationBySyncIDAnyState
// must see live and soft-deleted (tombstoned) rows alike, while
// GetObservationBySyncID keeps excluding deleted ones.
func TestStoreHasObservationBySyncIDAnyState(t *testing.T) {
	s := newTestStore(t)

	create := SyncMutation{
		Seq:       41,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-session",
		Op:        SyncOpUpsert,
		Payload:   `{"id":"remote-session","project":"engram","directory":"/remote"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, create); err != nil {
		t.Fatalf("apply session mutation: %v", err)
	}

	obsMutation := SyncMutation{
		Seq:       42,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-remote-1",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-remote-1","session_id":"remote-session","type":"decision","title":"Remote","content":"Pulled from cloud","project":"engram","scope":"project"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, obsMutation); err != nil {
		t.Fatalf("apply observation mutation: %v", err)
	}

	known, err := s.HasObservationBySyncIDAnyState("obs-remote-1")
	if err != nil {
		t.Fatalf("check live observation: %v", err)
	}
	if !known {
		t.Fatalf("expected live observation to be visible in any state")
	}

	absent, err := s.HasObservationBySyncIDAnyState("obs-never-pulled")
	if err != nil {
		t.Fatalf("check absent observation: %v", err)
	}
	if absent {
		t.Fatalf("expected absent observation to be invisible in any state")
	}

	deleteMutation := SyncMutation{
		Seq:       43,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-remote-1",
		Op:        SyncOpDelete,
		Payload:   `{"sync_id":"obs-remote-1","deleted":true}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, deleteMutation); err != nil {
		t.Fatalf("apply delete mutation: %v", err)
	}
	if _, err := s.GetObservationBySyncID("obs-remote-1"); err == nil {
		t.Fatalf("expected pulled delete to hide observation from GetObservationBySyncID")
	}

	tombstoned, err := s.HasObservationBySyncIDAnyState("obs-remote-1")
	if err != nil {
		t.Fatalf("check tombstoned observation: %v", err)
	}
	if !tombstoned {
		t.Fatalf("expected tombstoned observation to stay visible in any state")
	}
}

// TestStoreHasObservationBySyncIDAnyStateClosedStore pins the error path: on a
// closed store the lookup must fail with the wrapped, identifiable message so
// callers can tell an infrastructure fault apart from a genuinely absent
// sync_id instead of reading an error as "not found".
func TestStoreHasObservationBySyncIDAnyStateClosedStore(t *testing.T) {
	s := newTestStore(t)
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	known, err := s.HasObservationBySyncIDAnyState("obs-after-close")
	if err == nil {
		t.Fatal("expected HasObservationBySyncIDAnyState on a closed store to fail")
	}
	if known {
		t.Fatal("expected no observation to be reported when the lookup fails")
	}
	if !strings.Contains(err.Error(), "check observation sync_id") {
		t.Fatalf("error = %v, want it to contain %q", err, "check observation sync_id")
	}
}

func TestApplyPulledMutationClearsDegradedReasonFields(t *testing.T) {
	s := newTestStore(t)
	if err := s.MarkSyncBlocked(DefaultSyncTargetKey, "blocked_unenrolled", "project not enrolled"); err != nil {
		t.Fatalf("seed degraded sync state: %v", err)
	}

	mutation := SyncMutation{
		Seq:       1,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-session",
		Op:        SyncOpUpsert,
		Payload:   `{"id":"remote-session","project":"engram","directory":"/remote"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled mutation: %v", err)
	}

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecycleHealthy {
		t.Fatalf("expected lifecycle healthy after pulled apply, got %q", state.Lifecycle)
	}
	if state.ReasonCode != nil || state.ReasonMessage != nil {
		t.Fatalf("expected pulled apply to clear degraded reasons, got reason_code=%v reason_message=%v", state.ReasonCode, state.ReasonMessage)
	}
}

func TestApplyPulledMutationAcceptsStringifiedSessionPayload(t *testing.T) {
	s := newTestStore(t)

	mutation := SyncMutation{
		Seq:       1,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-session",
		Op:        SyncOpUpsert,
		Payload:   `"{\"id\":\"remote-session\",\"project\":\"engram\",\"directory\":\"/remote\"}"`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply stringified session mutation: %v", err)
	}

	session, err := s.GetSession("remote-session")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if session.Project != "engram" || session.Directory != "/remote" {
		t.Fatalf("unexpected session after pulled apply: %+v", session)
	}
}

func TestApplyPulledSessionDeleteRemovesSessionAndPrompts(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "remote-delete", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, "prompt-remote-delete", "remote-delete", "prompt", "engram"); err != nil {
		t.Fatalf("seed prompt: %v", err)
	}

	mutation := SyncMutation{
		Seq:       2,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-delete",
		Op:        SyncOpDelete,
		Payload:   `{"id":"remote-delete","project":"engram","deleted_at":"2026-04-26T10:00:00Z"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled session delete: %v", err)
	}

	if _, err := s.GetSession("remote-delete"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected session to be deleted by pulled mutation, got err=%v", err)
	}
	var promptCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE session_id = ?`, "remote-delete").Scan(&promptCount); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if promptCount != 0 {
		t.Fatalf("expected pulled session delete to remove prompts, got %d", promptCount)
	}

	pending, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending after pulled session delete: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected pulled session delete not to enqueue local mutations, got %+v", pending)
	}
}

func TestApplyPulledSessionUpsertTombstoneRemovesSessionAndPrompts(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "remote-tombstone", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, "prompt-remote-tombstone", "remote-tombstone", "prompt", "engram"); err != nil {
		t.Fatalf("seed prompt: %v", err)
	}

	mutation := SyncMutation{
		Seq:       3,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-tombstone",
		Op:        SyncOpUpsert,
		Payload:   `{"id":"remote-tombstone","project":"engram","deleted_at":"2026-04-26T11:00:00Z"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled upsert tombstone: %v", err)
	}

	if _, err := s.GetSession("remote-tombstone"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected session removed by upsert tombstone, got err=%v", err)
	}
	var promptCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE session_id = ?`, "remote-tombstone").Scan(&promptCount); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if promptCount != 0 {
		t.Fatalf("expected upsert tombstone to remove prompts, got %d", promptCount)
	}
}

func TestSessionSyncPayloadPreservesStartedAtOnApply(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")

	if err := s.CreateSession("local-session", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	var payloadRaw string
	if err := s.db.QueryRow(
		`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ? ORDER BY seq DESC LIMIT 1`,
		SyncEntitySession,
		"local-session",
	).Scan(&payloadRaw); err != nil {
		t.Fatalf("query session mutation payload: %v", err)
	}
	var enqueued syncSessionPayload
	if err := decodeSyncPayload([]byte(payloadRaw), &enqueued); err != nil {
		t.Fatalf("decode enqueued session payload: %v", err)
	}
	if strings.TrimSpace(enqueued.StartedAt) == "" {
		t.Fatal("expected session mutation payload to include started_at")
	}

	mutation := SyncMutation{
		Seq:       2,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntitySession,
		EntityKey: "remote-started-at",
		Op:        SyncOpUpsert,
		Payload:   `{"id":"remote-started-at","project":"engram","directory":"/remote","started_at":"2024-01-02 03:04:05"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled session with started_at: %v", err)
	}

	imported, err := s.GetSession("remote-started-at")
	if err != nil {
		t.Fatalf("get imported session: %v", err)
	}
	if imported.StartedAt != "2024-01-02 03:04:05" {
		t.Fatalf("expected started_at to be preserved from pulled payload, got %q", imported.StartedAt)
	}
}

func TestApplyPulledObservationPreservesChronologyAndRevisionMetadata(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("remote-obs-session", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	mutation := SyncMutation{
		Seq:       10,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-meta-1",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-meta-1","session_id":"remote-obs-session","type":"decision","title":"meta","content":"preserve metadata","project":"engram","scope":"project","created_at":"2024-01-01 00:00:00","updated_at":"2024-01-05 12:30:00","last_seen_at":"2024-01-06 09:15:00","revision_count":7,"duplicate_count":3}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled observation metadata: %v", err)
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("reapply pulled observation metadata: %v", err)
	}

	obs, err := s.GetObservationBySyncID("obs-meta-1")
	if err != nil {
		t.Fatalf("get pulled observation: %v", err)
	}
	if obs.CreatedAt != "2024-01-01 00:00:00" {
		t.Fatalf("expected created_at preserved, got %q", obs.CreatedAt)
	}
	if obs.UpdatedAt != "2024-01-05 12:30:00" {
		t.Fatalf("expected updated_at preserved, got %q", obs.UpdatedAt)
	}
	if obs.LastSeenAt == nil || *obs.LastSeenAt != "2024-01-06 09:15:00" {
		t.Fatalf("expected last_seen_at preserved, got %+v", obs.LastSeenAt)
	}
	if obs.RevisionCount != 7 {
		t.Fatalf("expected revision_count=7, got %d", obs.RevisionCount)
	}
	if obs.DuplicateCount != 3 {
		t.Fatalf("expected duplicate_count=3, got %d", obs.DuplicateCount)
	}
}

// TestApplyPulledObservationPreservesOrgOnInsertAndUpdate is a regression
// test for #776: applyObservationUpsertTx must carry org through both the
// insert branch (first pull of a synced observation) and the update branch
// (a later pull for the same sync_id), the same way it already preserves
// chronology and revision metadata.
func TestApplyPulledObservationPreservesOrgOnInsertAndUpdate(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("remote-org-session", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	insert := SyncMutation{
		Seq:       10,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-org-1",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-org-1","session_id":"remote-org-session","type":"decision","title":"org meta","content":"preserve org on insert","project":"engram","scope":"project","org":"acme-corp","created_at":"2024-01-01 00:00:00","updated_at":"2024-01-05 12:30:00"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, insert); err != nil {
		t.Fatalf("apply pulled observation insert: %v", err)
	}

	obs, err := s.GetObservationBySyncID("obs-org-1")
	if err != nil {
		t.Fatalf("get pulled observation after insert: %v", err)
	}
	if obs.Org == nil || *obs.Org != "acme-corp" {
		t.Fatalf("expected org acme-corp after insert, got %#v", obs.Org)
	}

	update := SyncMutation{
		Seq:       11,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-org-1",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-org-1","session_id":"remote-org-session","type":"decision","title":"org meta","content":"preserve org on update","project":"engram","scope":"project","org":"globex-inc","created_at":"2024-01-01 00:00:00","updated_at":"2024-01-06 08:00:00"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, update); err != nil {
		t.Fatalf("apply pulled observation update: %v", err)
	}

	obs, err = s.GetObservationBySyncID("obs-org-1")
	if err != nil {
		t.Fatalf("get pulled observation after update: %v", err)
	}
	if obs.Org == nil || *obs.Org != "globex-inc" {
		t.Fatalf("expected org globex-inc after update, got %#v", obs.Org)
	}
}

// TestApplyPulledObservationLegacyPayloadPreservesOrg is a regression test:
// a pulled payload from before org existed (#776) omits the "org" key
// entirely, decoding syncObservationPayload.Org as nil. applyObservationUpsertTx
// must preserve the existing org in that case rather than overwriting it with
// NULL — the same nil-check-preserve pattern it already applies to
// last_seen_at, created_at, and updated_at. A payload that explicitly carries
// an empty org must still be honored as a real clear, not preserved.
func TestApplyPulledObservationLegacyPayloadPreservesOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-org-session", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	seed := SyncMutation{
		Seq:       20,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-legacy-org",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-legacy-org","session_id":"legacy-org-session","type":"decision","title":"legacy org meta","content":"seed with org","project":"engram","scope":"project","org":"acme-corp","created_at":"2024-01-01 00:00:00","updated_at":"2024-01-05 12:30:00"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, seed); err != nil {
		t.Fatalf("seed pulled observation: %v", err)
	}

	// A legacy payload with no "org" key at all must not clobber the seeded org.
	legacyUpdate := SyncMutation{
		Seq:       21,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-legacy-org",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-legacy-org","session_id":"legacy-org-session","type":"decision","title":"legacy org meta","content":"updated by a pre-org payload","project":"engram","scope":"project","created_at":"2024-01-01 00:00:00","updated_at":"2024-01-06 08:00:00"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, legacyUpdate); err != nil {
		t.Fatalf("apply legacy-shaped update: %v", err)
	}
	obs, err := s.GetObservationBySyncID("obs-legacy-org")
	if err != nil {
		t.Fatalf("get observation after legacy update: %v", err)
	}
	if obs.Org == nil || *obs.Org != "acme-corp" {
		t.Fatalf("expected org acme-corp preserved through legacy payload, got %#v", obs.Org)
	}
	if obs.Content != "updated by a pre-org payload" {
		t.Fatalf("expected content updated by legacy payload, got %q", obs.Content)
	}

	// A payload that explicitly carries an empty org must clear it, not
	// preserve the old value — presence, not truthiness, is what matters.
	explicitClear := SyncMutation{
		Seq:       22,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityObservation,
		EntityKey: "obs-legacy-org",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"obs-legacy-org","session_id":"legacy-org-session","type":"decision","title":"legacy org meta","content":"explicitly cleared org","project":"engram","scope":"project","org":"","created_at":"2024-01-01 00:00:00","updated_at":"2024-01-07 08:00:00"}`,
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, explicitClear); err != nil {
		t.Fatalf("apply explicit-clear update: %v", err)
	}
	obs, err = s.GetObservationBySyncID("obs-legacy-org")
	if err != nil {
		t.Fatalf("get observation after explicit clear: %v", err)
	}
	if derefString(obs.Org) != "" {
		t.Fatalf("expected org cleared by an explicit empty value, got %#v", obs.Org)
	}
}

func TestApplyPulledChunkIsAtomicAndRetrySafe(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("missing-session", "engram", "/tmp/missing-session"); err != nil {
		t.Fatalf("create observation parent: %v", err)
	}
	injectedObservationWriteErr := errors.New("injected observation foreign-key failure")
	originalExec := s.hooks.exec
	s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
		if strings.Contains(query, "INSERT INTO observations") {
			return nil, injectedObservationWriteErr
		}
		return originalExec(db, query, args...)
	}
	t.Cleanup(func() { s.hooks.exec = originalExec })

	badChunk := []SyncMutation{
		{
			Entity:    SyncEntitySession,
			EntityKey: "chunk-session",
			Op:        SyncOpUpsert,
			Payload:   `{"id":"chunk-session","project":"engram","directory":"/remote"}`,
		},
		{
			Entity:    SyncEntityObservation,
			EntityKey: "chunk-obs-bad",
			Op:        SyncOpUpsert,
			Payload:   `{"sync_id":"chunk-obs-bad","session_id":"missing-session","type":"note","title":"bad","content":"fails fk","project":"engram","scope":"project"}`,
		},
	}

	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "chunk-retry-safe", badChunk); !errors.Is(err, injectedObservationWriteErr) {
		t.Fatalf("chunk apply error = %v, want injected observation write error", err)
	}
	if _, err := s.GetSession("chunk-session"); err == nil {
		t.Fatal("expected chunk session upsert to roll back after failed chunk apply")
	}
	chunks, err := s.GetSyncedChunksForTarget(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get synced chunks: %v", err)
	}
	if chunks["chunk-retry-safe"] {
		t.Fatal("failed chunk must not be marked as synced")
	}

	goodChunk := []SyncMutation{
		{
			Entity:    SyncEntitySession,
			EntityKey: "chunk-session",
			Op:        SyncOpUpsert,
			Payload:   `{"id":"chunk-session","project":"engram","directory":"/remote"}`,
		},
	}
	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "chunk-retry-safe", goodChunk); err != nil {
		t.Fatalf("apply valid chunk: %v", err)
	}
	if _, err := s.GetSession("chunk-session"); err != nil {
		t.Fatalf("expected session imported after valid chunk apply: %v", err)
	}
	chunks, err = s.GetSyncedChunksForTarget(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get synced chunks after success: %v", err)
	}
	if !chunks["chunk-retry-safe"] {
		t.Fatal("expected successful chunk to be marked synced")
	}

	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "chunk-retry-safe", goodChunk); err != nil {
		t.Fatalf("reapplying already synced chunk should be idempotent: %v", err)
	}
	var sessionCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, "chunk-session").Scan(&sessionCount); err != nil {
		t.Fatalf("count imported session: %v", err)
	}
	if sessionCount != 1 {
		t.Fatalf("expected exactly one imported session row, got %d", sessionCount)
	}
}

func TestApplyPulledPromptDeleteInvalidInboxIdentityQuarantinesAndContinues(t *testing.T) {
	for _, session := range []string{"", " \t "} {
		t.Run(fmt.Sprintf("session=%q", session), func(t *testing.T) {
			s := newTestStore(t)
			payload := fmt.Sprintf(`{"sync_id":"bad-prompt","session_id":%q,"source_inbox_id":"inbox","deleted":true}`, session)
			invalid := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "bad-prompt", Op: SyncOpDelete, Payload: payload}
			if err := s.ApplyPulledMutation(DefaultSyncTargetKey, invalid); err != nil {
				t.Fatalf("invalid pull: %v", err)
			}
			if got := scalarInt(t, s, `SELECT COUNT(*) FROM prompt_tombstones WHERE sync_id = 'bad-prompt'`); got != 0 {
				t.Fatalf("invalid tombstones=%d", got)
			}
			rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead"})
			if err != nil || len(rows) != 1 || rows[0].PayloadRaw != payload || rows[0].ReasonCode != SyncPromptIdentityInvalidReasonCode || rows[0].RemoteSeq != 1 || rows[0].EntityKey != invalid.EntityKey || rows[0].Op != invalid.Op {
				t.Fatalf("dead evidence=%+v, err=%v", rows, err)
			}
			state, err := s.GetSyncState(DefaultSyncTargetKey)
			if err != nil || state.LastPulledSeq != 1 {
				t.Fatalf("invalid cursor=%+v, err=%v", state, err)
			}
			valid := SyncMutation{Seq: 2, Entity: SyncEntityPrompt, EntityKey: "good-prompt", Op: SyncOpDelete, Payload: `{"sync_id":"good-prompt","session_id":"owner","source_inbox_id":"inbox","deleted":true}`}
			if err := s.ApplyPulledMutation(DefaultSyncTargetKey, valid); err != nil {
				t.Fatalf("valid pull: %v", err)
			}
			if got := scalarInt(t, s, `SELECT COUNT(*) FROM prompt_tombstones WHERE sync_id = 'good-prompt' AND session_id = 'owner' AND source_inbox_id = 'inbox'`); got != 1 {
				t.Fatalf("valid keyed tombstones=%d", got)
			}
			state, err = s.GetSyncState(DefaultSyncTargetKey)
			if err != nil || state.LastPulledSeq != 2 {
				t.Fatalf("valid cursor=%+v, err=%v", state, err)
			}
		})
	}
}

func TestPulledPromptDeleteConflictingTombstoneQuarantines(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("owner", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("other", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	first := SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "fixed", Op: SyncOpDelete, Payload: `{"sync_id":"fixed","session_id":"owner","source_inbox_id":"key","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, first); err != nil {
		t.Fatal(err)
	}
	for i, identity := range []string{`"session_id":"other","source_inbox_id":"key"`, `"session_id":"owner","source_inbox_id":"different"`} {
		payload := fmt.Sprintf(`{"sync_id":"fixed",%s,"deleted":true}`, identity)
		mutation := SyncMutation{Seq: int64(i + 2), Entity: SyncEntityPrompt, EntityKey: "fixed", Op: SyncOpDelete, Payload: payload}
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
			t.Fatalf("conflicting pull: %v", err)
		}
		if got := scalarString(t, s, `SELECT session_id || ':' || source_inbox_id FROM prompt_tombstones WHERE sync_id = 'fixed'`); got != "owner:key" {
			t.Fatalf("identity changed: %s", got)
		}
		rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead"})
		if err != nil || len(rows) != i+1 || rows[i].PayloadRaw != payload || rows[i].ReasonCode != SyncPromptIdentityInvalidReasonCode || rows[i].RemoteSeq != mutation.Seq {
			t.Fatalf("dead evidence=%+v, err=%v", rows, err)
		}
		state, err := s.GetSyncState(DefaultSyncTargetKey)
		if err != nil || state.LastPulledSeq != mutation.Seq {
			t.Fatalf("cursor=%+v, err=%v", state, err)
		}
	}
	if _, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "owner", Project: "engram", Content: "replay", SourceInboxID: "key"}); !errors.Is(err, ErrPromptInboxDeleted) {
		t.Fatalf("deleted key reused: %v", err)
	}
	legacy := SyncMutation{Seq: 4, Entity: SyncEntityPrompt, EntityKey: "legacy-idless", Op: SyncOpDelete, Payload: `{"sync_id":"legacy-idless","session_id":"owner","deleted":true}`}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, legacy); err != nil {
		t.Fatalf("legacy delete: %v", err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = 'legacy-idless'`); got != 1 {
		t.Fatalf("legacy tombstones=%d", got)
	}
}

func TestApplyPulledPromptDeleteCreatesTombstoneAndRemovesPrompt(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-prompt", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	promptID, err := s.AddPrompt(AddPromptParams{SessionID: "s-prompt", Content: "to-delete", Project: "engram"})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}
	var syncID string
	if err := s.db.QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, promptID).Scan(&syncID); err != nil {
		t.Fatalf("lookup prompt sync id: %v", err)
	}

	mutation := SyncMutation{
		Seq:       44,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityPrompt,
		EntityKey: syncID,
		Op:        SyncOpDelete,
		Payload:   fmt.Sprintf(`{"sync_id":"%s","session_id":"s-prompt","project":"engram","deleted":true,"hard_delete":true}`, syncID),
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled prompt delete: %v", err)
	}

	var remaining int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE sync_id = ?`, syncID).Scan(&remaining); err != nil {
		t.Fatalf("count prompts by sync id: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected prompt row removed by pulled delete, got %d", remaining)
	}

	var tombstones int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM prompt_tombstones WHERE sync_id = ?`, syncID).Scan(&tombstones); err != nil {
		t.Fatalf("count prompt tombstones: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("expected prompt tombstone row, got %d", tombstones)
	}
}

func TestApplyPulledPromptUpsertUpdatesCreatedAtOnExistingPrompt(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-prompt-upsert", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	promptID, err := s.AddPrompt(AddPromptParams{SessionID: "s-prompt-upsert", Content: "local", Project: "engram"})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	var syncID string
	if err := s.db.QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, promptID).Scan(&syncID); err != nil {
		t.Fatalf("lookup prompt sync id: %v", err)
	}

	mutation := SyncMutation{
		Seq:       45,
		TargetKey: DefaultSyncTargetKey,
		Entity:    SyncEntityPrompt,
		EntityKey: syncID,
		Op:        SyncOpUpsert,
		Payload:   fmt.Sprintf(`{"sync_id":"%s","session_id":"s-prompt-upsert","content":"remote overwrite","project":"engram","created_at":"2024-01-02 03:04:05"}`, syncID),
	}
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
		t.Fatalf("apply pulled prompt upsert: %v", err)
	}

	var createdAt string
	var content string
	if err := s.db.QueryRow(`SELECT created_at, content FROM user_prompts WHERE sync_id = ?`, syncID).Scan(&createdAt, &content); err != nil {
		t.Fatalf("query updated prompt: %v", err)
	}
	if createdAt != "2024-01-02 03:04:05" {
		t.Fatalf("expected prompt created_at to be overwritten by incoming payload, got %q", createdAt)
	}
	if content != "remote overwrite" {
		t.Fatalf("expected prompt content updated, got %q", content)
	}
}

func TestImportPromptTombstoneJournalsMatchedLocalDelete(t *testing.T) {
	for _, sameSyncID := range []bool{false, true} {
		for _, repairFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("sameSyncID=%t/repairFirst=%t", sameSyncID, repairFirst), func(t *testing.T) {
				s := newTestStore(t)
				enrollTestProject(t, s, "engram")
				if err := s.CreateSession("import-delete-session", "engram", "/tmp/engram"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project, source_inbox_id) VALUES (?, ?, ?, ?, ?)`, "local-prompt", "import-delete-session", "hello", "engram", "inbox-1"); err != nil {
					t.Fatal(err)
				}
				if repairFirst {
					if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				incomingID := "incoming-prompt"
				if sameSyncID {
					incomingID = "local-prompt"
				}
				deletedAt := Now()
				data := &ExportData{PromptTombstones: []PromptTombstone{{SyncID: incomingID, SessionID: "import-delete-session", Project: nullableString("engram"), SourceInboxID: "inbox-1", DeletedAt: deletedAt}}}
				for i := 0; i < 2; i++ {
					if _, err := s.Import(data); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE sync_id = ?`, "local-prompt"); got != 0 {
					t.Fatalf("prompt remains: %d", got)
				}
				wantTombstones := 2
				if sameSyncID {
					wantTombstones = 1
				}
				if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id IN (?, ?)`, "local-prompt", incomingID); got != wantTombstones {
					t.Fatalf("tombstones = %d, want %d", got, wantTombstones)
				}
				var payloadJSON string
				if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity = 'prompt' AND entity_key = ? AND op = 'delete' AND project = 'engram' AND disposition = 'pending'`, "local-prompt").Scan(&payloadJSON); err != nil {
					t.Fatalf("local pending delete: %v", err)
				}
				var payload syncPromptPayload
				if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
					t.Fatal(err)
				}
				if payload.SyncID != "local-prompt" || payload.SessionID != "import-delete-session" || payload.SourceInboxID != "inbox-1" || payload.Project == nil || *payload.Project != "engram" || !payload.Deleted || !payload.HardDelete || payload.DeletedAt == nil || *payload.DeletedAt != deletedAt {
					t.Fatalf("pending delete payload = %+v", payload)
				}
				if got := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = 'prompt' AND entity_key = ? AND op = 'delete' AND project = 'engram' AND disposition = 'pending'`, "local-prompt"); got != 1 {
					t.Fatalf("local pending deletes = %d, want 1", got)
				}
			})
		}
	}
}

func TestDeletePromptEnqueuesDeleteMutationAndTombstone(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if err := s.CreateSession("s-del-prompt", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	promptID, err := s.AddPrompt(AddPromptParams{SessionID: "s-del-prompt", Content: "bye", Project: "engram"})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}
	var syncID string
	if err := s.db.QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, promptID).Scan(&syncID); err != nil {
		t.Fatalf("query prompt sync id: %v", err)
	}

	if err := s.DeletePrompt(promptID); err != nil {
		t.Fatalf("delete prompt: %v", err)
	}

	var tombstones int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM prompt_tombstones WHERE sync_id = ?`, syncID).Scan(&tombstones); err != nil {
		t.Fatalf("count prompt tombstones: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("expected one prompt tombstone after delete, got %d", tombstones)
	}

	var op string
	if err := s.db.QueryRow(`SELECT op FROM sync_mutations WHERE entity = ? AND entity_key = ? ORDER BY seq DESC LIMIT 1`, SyncEntityPrompt, syncID).Scan(&op); err != nil {
		t.Fatalf("query latest prompt mutation: %v", err)
	}
	if op != SyncOpDelete {
		t.Fatalf("expected latest prompt mutation op=%q, got %q", SyncOpDelete, op)
	}
}

func TestDeleteObservationHardDeleteEnqueuesProjectScopedMutationMetadata(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if err := s.CreateSession("s-del-obs", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-obs",
		Type:      "decision",
		Title:     "to-delete",
		Content:   "content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	if err := s.DeleteObservation(obsID, true); err != nil {
		t.Fatalf("hard delete observation: %v", err)
	}

	var project string
	var payloadRaw string
	if err := s.db.QueryRow(
		`SELECT project, payload FROM sync_mutations WHERE entity = ? AND op = ? ORDER BY seq DESC LIMIT 1`,
		SyncEntityObservation,
		SyncOpDelete,
	).Scan(&project, &payloadRaw); err != nil {
		t.Fatalf("query observation delete mutation: %v", err)
	}
	if project != "engram" {
		t.Fatalf("expected project-scoped delete mutation, got project=%q", project)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadRaw), &payload); err != nil {
		t.Fatalf("decode delete mutation payload: %v", err)
	}
	if payload["session_id"] != "s-del-obs" {
		t.Fatalf("expected delete payload session_id metadata, got %#v", payload["session_id"])
	}
	if payload["project"] != "engram" {
		t.Fatalf("expected delete payload project metadata, got %#v", payload["project"])
	}
}

func TestDeleteObservationHardDeleteAfterSoftDeleteCleansSessionReference(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	const sessionID = "s-soft-then-hard-delete"
	if err := s.CreateSession(sessionID, "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: sessionID,
		Type:      "decision",
		Title:     "to-delete",
		Content:   "content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	var syncID string
	if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, obsID).Scan(&syncID); err != nil {
		t.Fatalf("load observation sync ID: %v", err)
	}
	if err := s.DeleteObservation(obsID, false); err != nil {
		t.Fatalf("soft delete observation: %v", err)
	}
	if _, err := s.GetObservation(obsID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetObservation after soft delete error = %v, want sql.ErrNoRows", err)
	}
	if err := s.DeleteSession(sessionID); !errors.Is(err, ErrSessionHasObservations) {
		t.Fatalf("DeleteSession after soft delete error = %v, want ErrSessionHasObservations", err)
	}

	if err := s.DeleteObservation(obsID, true); err != nil {
		t.Fatalf("hard delete soft-deleted observation: %v", err)
	}

	var observations int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ?`, obsID).Scan(&observations); err != nil {
		t.Fatalf("count observation rows: %v", err)
	}
	if observations != 0 {
		t.Fatalf("observation rows after hard delete = %d, want 0", observations)
	}

	var tombstoneEntity, tombstoneSessionID, tombstoneProject string
	var tombstoneHardDelete, tombstoneActive int
	if err := s.db.QueryRow(`
		SELECT entity, session_id, project, hard_delete, active
		FROM sync_delete_tombstones
		WHERE entity = ? AND entity_key = ?`,
		SyncEntityObservation, syncID,
	).Scan(&tombstoneEntity, &tombstoneSessionID, &tombstoneProject, &tombstoneHardDelete, &tombstoneActive); err != nil {
		t.Fatalf("load hard-delete tombstone: %v", err)
	}
	if tombstoneEntity != SyncEntityObservation || tombstoneSessionID != sessionID || tombstoneProject != "engram" || tombstoneHardDelete != 1 || tombstoneActive != 1 {
		t.Fatalf("hard-delete tombstone = entity=%q session_id=%q project=%q hard_delete=%d active=%d", tombstoneEntity, tombstoneSessionID, tombstoneProject, tombstoneHardDelete, tombstoneActive)
	}

	var payloadRaw string
	if err := s.db.QueryRow(`
		SELECT payload FROM sync_mutations
		WHERE entity = ? AND entity_key = ? AND op = ?
		ORDER BY seq DESC LIMIT 1`,
		SyncEntityObservation, syncID, SyncOpDelete,
	).Scan(&payloadRaw); err != nil {
		t.Fatalf("load hard-delete mutation: %v", err)
	}
	var payload syncObservationPayload
	if err := json.Unmarshal([]byte(payloadRaw), &payload); err != nil {
		t.Fatalf("decode hard-delete mutation payload: %v", err)
	}
	if !payload.Deleted || !payload.HardDelete || payload.SessionID != sessionID || derefString(payload.Project) != "engram" {
		t.Fatalf("hard-delete mutation payload = %+v", payload)
	}

	var mutationCountBefore int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, syncID).Scan(&mutationCountBefore); err != nil {
		t.Fatalf("count observation mutations before repeated hard delete: %v", err)
	}
	if err := s.DeleteObservation(obsID, true); !errors.Is(err, ErrObservationNotFound) {
		t.Fatalf("repeated hard delete error = %v, want ErrObservationNotFound", err)
	}
	var mutationCountAfter int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, syncID).Scan(&mutationCountAfter); err != nil {
		t.Fatalf("count observation mutations after repeated hard delete: %v", err)
	}
	if mutationCountAfter != mutationCountBefore {
		t.Fatalf("observation mutations after repeated hard delete = %d, want %d", mutationCountAfter, mutationCountBefore)
	}

	if err := s.DeleteSession(sessionID); err != nil {
		t.Fatalf("delete unreferenced session: %v", err)
	}
}

func TestDeleteObservationHardDeleteDerivesProjectFromSessionWhenEntityProjectEmpty(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if err := s.CreateSession("s-del-obs-empty", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-obs-empty",
		Type:      "decision",
		Title:     "to-delete",
		Content:   "content",
		Project:   "",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	if err := s.DeleteObservation(obsID, true); err != nil {
		t.Fatalf("hard delete observation: %v", err)
	}

	var project string
	if err := s.db.QueryRow(
		`SELECT project FROM sync_mutations WHERE entity = ? AND op = ? ORDER BY seq DESC LIMIT 1`,
		SyncEntityObservation,
		SyncOpDelete,
	).Scan(&project); err != nil {
		t.Fatalf("query observation delete mutation: %v", err)
	}
	if project != "engram" {
		t.Fatalf("expected session-derived project on hard delete mutation, got %q", project)
	}
}

func TestDeleteObservationNotFound(t *testing.T) {
	s := newTestStore(t)
	err := s.DeleteObservation(999999, false)
	if !errors.Is(err, ErrObservationNotFound) {
		t.Fatalf("expected ErrObservationNotFound, got %v", err)
	}
}

func TestUtilityHelpersCoverage(t *testing.T) {
	if got := derefString(nil); got != "" {
		t.Fatalf("expected empty string for nil pointer, got %q", got)
	}
	v := "value"
	if got := derefString(&v); got != "value" {
		t.Fatalf("expected dereferenced value, got %q", got)
	}

	if got := maxInt(10, 5); got != 10 {
		t.Fatalf("expected maxInt(10,5)=10, got %d", got)
	}
	if got := maxInt(3, 7); got != 7 {
		t.Fatalf("expected maxInt(3,7)=7, got %d", got)
	}

	if got := dedupeWindowExpression(0); got != "-15 minutes" {
		t.Fatalf("expected default dedupe window, got %q", got)
	}
	if got := dedupeWindowExpression(20 * time.Second); got != "-1 minutes" {
		t.Fatalf("expected minimum 1 minute window, got %q", got)
	}

	cases := map[string]string{
		"write":   "file_change",
		"patch":   "file_change",
		"bash":    "command",
		"read":    "file_read",
		"glob":    "search",
		"unknown": "tool_use",
	}
	for in, want := range cases {
		if got := ClassifyTool(in); got != want {
			t.Fatalf("ClassifyTool(%q): expected %q, got %q", in, want, got)
		}
	}
}

func TestEndSessionAndTimelineDefaults(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-end", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-end",
		Type:      "note",
		Title:     "first",
		Content:   "first note",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("add first observation: %v", err)
	}
	_, err = s.AddObservation(AddObservationParams{
		SessionID: "s-end",
		Type:      "note",
		Title:     "second",
		Content:   "second note",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("add second observation: %v", err)
	}

	if err := s.EndSession("s-end", "finished session"); err != nil {
		t.Fatalf("end session: %v", err)
	}

	sess, err := s.GetSession("s-end")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.EndedAt == nil {
		t.Fatalf("expected ended_at to be set")
	}
	if sess.Summary == nil || *sess.Summary != "finished session" {
		t.Fatalf("expected summary to be stored, got %+v", sess.Summary)
	}

	timeline, err := s.Timeline(firstID, 0, -1)
	if err != nil {
		t.Fatalf("timeline with default before/after: %v", err)
	}
	if timeline.SessionInfo == nil {
		t.Fatalf("expected session info in timeline")
	}
	if timeline.TotalInRange != 2 {
		t.Fatalf("expected total_in_range=2, got %d", timeline.TotalInRange)
	}
}

func TestInferTopicFamilyCoverage(t *testing.T) {
	cases := []struct {
		name    string
		typ     string
		title   string
		content string
		want    string
	}{
		{name: "type architecture", typ: "architecture", want: "architecture"},
		{name: "type bugfix", typ: "bugfix", want: "bug"},
		{name: "type decision", typ: "decision", want: "decision"},
		{name: "type pattern", typ: "pattern", want: "pattern"},
		{name: "type config", typ: "config", want: "config"},
		{name: "type discovery", typ: "discovery", want: "discovery"},
		{name: "type learning", typ: "learning", want: "learning"},
		{name: "type session summary", typ: "session_summary", want: "session"},
		{name: "text bug", title: "", content: "this caused a crash regression", want: "bug"},
		{name: "text architecture", title: "", content: "new boundary design", want: "architecture"},
		{name: "text decision", title: "", content: "we chose this tradeoff", want: "decision"},
		{name: "text pattern", title: "", content: "naming convention for handlers", want: "pattern"},
		{name: "text config", title: "", content: "docker env setup", want: "config"},
		{name: "text discovery", title: "", content: "root cause found", want: "discovery"},
		{name: "text learning", title: "", content: "key learning from this issue", want: "learning"},
		{name: "fallback type", typ: "Custom Type", want: "custom-type"},
		{name: "default topic", typ: "manual", title: "", content: "", want: "topic"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := inferTopicFamily(tc.typ, tc.title, tc.content)
			if got != tc.want {
				t.Fatalf("inferTopicFamily(%q,%q,%q): expected %q, got %q", tc.typ, tc.title, tc.content, tc.want, got)
			}
		})
	}
}

func TestStoreAdditionalQueryAndMutationBranches(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-q", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s-q-alpha", "alpha", "/tmp/alpha"); err != nil {
		t.Fatalf("create alpha session: %v", err)
	}
	if err := s.CreateSession("s-q-beta", "beta", "/tmp/beta"); err != nil {
		t.Fatalf("create beta session: %v", err)
	}

	longContent := strings.Repeat("x", s.cfg.MaxObservationLength+100)
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-q",
		Type:      "note",
		Title:     "Private <private>secret</private> title",
		Content:   longContent + " <private>token</private>",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	obs, err := s.GetObservation(obsID)
	if err != nil {
		t.Fatalf("get observation: %v", err)
	}
	if !strings.Contains(obs.Title, "[REDACTED]") {
		t.Fatalf("expected private tags redacted in title, got %q", obs.Title)
	}
	if !strings.Contains(obs.Content, "... [truncated]") {
		t.Fatalf("expected truncated content marker, got %q", obs.Content)
	}

	newTopic := ""
	newProject := ""
	if _, err := s.UpdateObservation(obsID, UpdateObservationParams{Project: &newProject}); !errors.Is(err, ErrObservationProjectImmutable) {
		t.Fatalf("empty-project update error = %v, want ErrObservationProjectImmutable", err)
	}
	updated, err := s.UpdateObservation(obsID, UpdateObservationParams{TopicKey: &newTopic})
	if err != nil {
		t.Fatalf("update observation: %v", err)
	}
	if updated.Project == nil || *updated.Project != "engram" {
		t.Fatalf("expected immutable project engram after rejected update, got %v", updated.Project)
	}
	if updated.TopicKey != nil {
		t.Fatalf("expected nil topic key after empty update")
	}

	if _, err := s.AddPrompt(AddPromptParams{SessionID: "s-q-alpha", Content: "alpha prompt", Project: "alpha"}); err != nil {
		t.Fatalf("add alpha prompt: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{SessionID: "s-q-beta", Content: "beta prompt", Project: "beta"}); err != nil {
		t.Fatalf("add beta prompt: %v", err)
	}

	recentPrompts, err := s.RecentPrompts("beta", 1)
	if err != nil {
		t.Fatalf("recent prompts with project filter: %v", err)
	}
	if len(recentPrompts) != 1 || recentPrompts[0].Project != "beta" {
		t.Fatalf("expected one beta prompt, got %+v", recentPrompts)
	}

	searchPrompts, err := s.SearchPrompts("prompt", "alpha", 0)
	if err != nil {
		t.Fatalf("search prompts with project filter/default limit: %v", err)
	}
	if len(searchPrompts) != 1 || searchPrompts[0].Project != "alpha" {
		t.Fatalf("expected one alpha prompt search result, got %+v", searchPrompts)
	}

	searchResults, err := s.Search("title", SearchOptions{Scope: "project", Limit: 9999})
	if err != nil {
		t.Fatalf("search with clamped limit: %v", err)
	}
	if len(searchResults) == 0 {
		t.Fatalf("expected search results")
	}

	ctx, err := s.FormatContext("", "project")
	if err != nil {
		t.Fatalf("format context: %v", err)
	}
	if !strings.Contains(ctx, "Recent User Prompts") {
		t.Fatalf("expected prompts section in context output")
	}
}

func TestStoreErrorBranchesWithClosedDatabase(t *testing.T) {
	s := newTestStore(t)

	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	if _, err := s.GetSession("missing"); err == nil {
		t.Fatalf("expected GetSession error when db is closed")
	}
	if _, err := s.AllSessions("", 1); err == nil {
		t.Fatalf("expected AllSessions error when db is closed")
	}
	if _, err := s.RecentSessions("", 1); err == nil {
		t.Fatalf("expected RecentSessions error when db is closed")
	}
	if _, err := s.SearchPrompts("x", "", 1); err == nil {
		t.Fatalf("expected SearchPrompts error when db is closed")
	}
	if _, err := s.Search("x", SearchOptions{}); err == nil {
		t.Fatalf("expected Search error when db is closed")
	}
	if _, err := s.Export(); err == nil {
		t.Fatalf("expected Export error when db is closed")
	}
	if _, err := s.Timeline(1, 1, 1); err == nil {
		t.Fatalf("expected Timeline error when db is closed")
	}
}

func TestEndSessionEdgeCases(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-edge", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if err := s.EndSession("missing", "ignored"); err != nil {
		t.Fatalf("end missing session should be no-op: %v", err)
	}

	if err := s.EndSession("s-edge", ""); err != nil {
		t.Fatalf("end session with empty summary: %v", err)
	}

	sess, err := s.GetSession("s-edge")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.EndedAt == nil {
		t.Fatalf("expected ended_at to be set")
	}
	if sess.Summary != nil {
		t.Fatalf("expected empty summary to persist as NULL, got %q", *sess.Summary)
	}
}

func TestTimelineHandlesMissingSessionRecord(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		t.Fatalf("disable fk: %v", err)
	}
	defer func() {
		_, _ = s.db.Exec("PRAGMA foreign_keys = ON")
	}()

	res, err := s.db.Exec(
		`INSERT INTO observations (session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, last_seen_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 1, 1, datetime('now'), datetime('now'))`,
		"manual-save", "manual", "orphan", "orphan content", "engram", "project", hashNormalized("orphan content"),
	)
	if err != nil {
		t.Fatalf("insert orphan observation: %v", err)
	}
	obsID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}

	timeline, err := s.Timeline(obsID, 1, 1)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if timeline.SessionInfo != nil {
		t.Fatalf("expected nil session info for missing session, got %+v", timeline.SessionInfo)
	}
	if timeline.TotalInRange != 1 {
		t.Fatalf("expected total in range=1, got %d", timeline.TotalInRange)
	}
}

func TestQueryObservationsScanError(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.queryObservations("SELECT 1"); err == nil {
		t.Fatalf("expected scan error for mismatched projection")
	}
}

func TestMigrationAndHelperEdgeBranches(t *testing.T) {
	t.Run("migrate is idempotent with existing triggers", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.migrate(); err != nil {
			t.Fatalf("second migrate should succeed: %v", err)
		}
	})

	t.Run("legacy migrate skips table without id column", func(t *testing.T) {
		s := newTestStore(t)

		if _, err := s.db.Exec(`
			DROP TRIGGER IF EXISTS obs_fts_insert;
			DROP TRIGGER IF EXISTS obs_fts_update;
			DROP TRIGGER IF EXISTS obs_fts_delete;
			DROP TABLE IF EXISTS observations_fts;
			DROP TABLE observations;
			CREATE TABLE observations (
				session_id TEXT,
				type TEXT,
				title TEXT,
				content TEXT
			);
		`); err != nil {
			t.Fatalf("recreate observations without id: %v", err)
		}

		if err := s.migrateLegacyObservationsTable(); err != nil {
			t.Fatalf("legacy migrate should skip tables without id: %v", err)
		}
	})

	t.Run("topic helpers normalize edge cases", func(t *testing.T) {
		if got := SuggestTopicKey("decision", "decision", ""); got != "decision/general" {
			t.Fatalf("expected decision/general, got %q", got)
		}
		if got := SuggestTopicKey("bugfix", "bug-auth-panic", ""); got != "bug/auth-panic" {
			t.Fatalf("expected bug/auth-panic, got %q", got)
		}
		if got := SuggestTopicKey("manual", "!!!", "..."); got != "topic/general" {
			t.Fatalf("expected topic/general fallback, got %q", got)
		}

		longSegment := normalizeTopicSegment(strings.Repeat("abc", 50))
		if len(longSegment) != 100 {
			t.Fatalf("expected topic segment truncation to 100, got %d", len(longSegment))
		}

		longKey := normalizeTopicKey(strings.Repeat("k", 200))
		if len(longKey) != 120 {
			t.Fatalf("expected topic key truncation to 120, got %d", len(longKey))
		}
	})

	t.Run("format context empty returns empty string", func(t *testing.T) {
		s := newTestStore(t)
		ctx, err := s.FormatContext("", "")
		if err != nil {
			t.Fatalf("format context: %v", err)
		}
		if ctx != "" {
			t.Fatalf("expected empty context when no data, got %q", ctx)
		}
	})
}

func TestExportImportRoundTripPreservesPinnedAndRelations(t *testing.T) {
	source := newTestStore(t)
	if err := source.CreateSession("backup-session", "backup-project", "/tmp/backup"); err != nil {
		t.Fatalf("create source session: %v", err)
	}
	sourceID, err := source.AddObservation(AddObservationParams{SessionID: "backup-session", Type: "decision", Title: "source", Content: "source content", Project: "backup-project", Scope: "project"})
	if err != nil {
		t.Fatalf("add source observation: %v", err)
	}
	targetID, err := source.AddObservation(AddObservationParams{SessionID: "backup-session", Type: "decision", Title: "target", Content: "target content", Project: "backup-project", Scope: "project"})
	if err != nil {
		t.Fatalf("add target observation: %v", err)
	}
	if err := source.PinObservation(sourceID); err != nil {
		t.Fatalf("pin source observation: %v", err)
	}
	sourceObservation, err := source.GetObservation(sourceID)
	if err != nil {
		t.Fatalf("get source observation: %v", err)
	}
	targetObservation, err := source.GetObservation(targetID)
	if err != nil {
		t.Fatalf("get target observation: %v", err)
	}
	if _, err := source.SaveRelation(SaveRelationParams{SyncID: "rel-backup-first", SourceID: sourceObservation.SyncID, TargetID: targetObservation.SyncID}); err != nil {
		t.Fatalf("save first relation: %v", err)
	}
	reason := "superseded reason"
	evidence := `{"evidence":"backup"}`
	confidence := 0.85
	if _, err := source.JudgeRelation(JudgeRelationParams{
		JudgmentID: "rel-backup-first", Relation: RelationSupersedes, Reason: &reason, Evidence: &evidence, Confidence: &confidence,
		MarkedByActor: "agent:test", MarkedByKind: "agent", MarkedByModel: "test-model", SessionID: "backup-session",
	}); err != nil {
		t.Fatalf("judge first relation: %v", err)
	}
	if _, err := source.SaveRelation(SaveRelationParams{SyncID: "rel-backup-replacement", SourceID: sourceObservation.SyncID, TargetID: targetObservation.SyncID}); err != nil {
		t.Fatalf("save replacement relation: %v", err)
	}
	if _, err := source.DB().Exec(`UPDATE memory_relations
		SET superseded_at = ?, superseded_by_relation_id = (SELECT id FROM memory_relations WHERE sync_id = ?)
		WHERE sync_id = ?`, "2026-01-03T00:00:00Z", "rel-backup-replacement", "rel-backup-first"); err != nil {
		t.Fatalf("seed supersession metadata: %v", err)
	}

	exported, err := source.Export()
	if err != nil {
		t.Fatalf("export source: %v", err)
	}
	bytes, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal backup: %v", err)
	}
	var payload struct {
		Observations []struct {
			SyncID string `json:"sync_id"`
			Pinned bool   `json:"pinned"`
		} `json:"observations"`
		Relations []struct {
			SyncID                     string   `json:"sync_id"`
			Reason                     *string  `json:"reason"`
			Evidence                   *string  `json:"evidence"`
			Confidence                 *float64 `json:"confidence"`
			JudgmentStatus             string   `json:"judgment_status"`
			MarkedByActor              *string  `json:"marked_by_actor"`
			MarkedByKind               *string  `json:"marked_by_kind"`
			MarkedByModel              *string  `json:"marked_by_model"`
			SessionID                  *string  `json:"session_id"`
			SupersededAt               *string  `json:"superseded_at"`
			SupersededByRelationSyncID *string  `json:"superseded_by_relation_sync_id"`
		} `json:"relations"`
	}
	if err := json.Unmarshal(bytes, &payload); err != nil {
		t.Fatalf("decode backup payload: %v", err)
	}
	if len(payload.Observations) != 2 {
		t.Fatalf("backup observations = %+v, want two observations", payload.Observations)
	}
	pinnedBySyncID := make(map[string]bool, len(payload.Observations))
	for _, observation := range payload.Observations {
		pinnedBySyncID[observation.SyncID] = observation.Pinned
	}
	for syncID, wantPinned := range map[string]bool{
		sourceObservation.SyncID: true,
		targetObservation.SyncID: false,
	} {
		gotPinned, found := pinnedBySyncID[syncID]
		if !found || gotPinned != wantPinned {
			t.Fatalf("backup pinned state for %q = %t, found=%t, want %t", syncID, gotPinned, found, wantPinned)
		}
	}
	if len(payload.Relations) != 2 {
		t.Fatalf("backup relations = %+v, want two complete relation records", payload.Relations)
	}
	var firstRelation *struct {
		SyncID                     string   `json:"sync_id"`
		Reason                     *string  `json:"reason"`
		Evidence                   *string  `json:"evidence"`
		Confidence                 *float64 `json:"confidence"`
		JudgmentStatus             string   `json:"judgment_status"`
		MarkedByActor              *string  `json:"marked_by_actor"`
		MarkedByKind               *string  `json:"marked_by_kind"`
		MarkedByModel              *string  `json:"marked_by_model"`
		SessionID                  *string  `json:"session_id"`
		SupersededAt               *string  `json:"superseded_at"`
		SupersededByRelationSyncID *string  `json:"superseded_by_relation_sync_id"`
	}
	for i := range payload.Relations {
		if payload.Relations[i].SyncID == "rel-backup-first" {
			firstRelation = &payload.Relations[i]
			break
		}
	}
	if firstRelation == nil || firstRelation.Reason == nil || *firstRelation.Reason != "superseded reason" || firstRelation.Evidence == nil || *firstRelation.Evidence != `{"evidence":"backup"}` || firstRelation.Confidence == nil || *firstRelation.Confidence != confidence || firstRelation.JudgmentStatus != JudgmentStatusJudged || firstRelation.MarkedByActor == nil || *firstRelation.MarkedByActor != "agent:test" || firstRelation.MarkedByKind == nil || *firstRelation.MarkedByKind != "agent" || firstRelation.MarkedByModel == nil || *firstRelation.MarkedByModel != "test-model" || firstRelation.SessionID == nil || *firstRelation.SessionID != "backup-session" || firstRelation.SupersededAt == nil || *firstRelation.SupersededAt != "2026-01-03T00:00:00Z" || firstRelation.SupersededByRelationSyncID == nil || *firstRelation.SupersededByRelationSyncID != "rel-backup-replacement" {
		t.Fatalf("first backup relation = %+v, want complete judgment and supersession metadata", firstRelation)
	}

	var imported ExportData
	if err := json.Unmarshal(bytes, &imported); err != nil {
		t.Fatalf("decode export data: %v", err)
	}
	destination := newTestStore(t)
	if _, err := destination.Import(&imported); err != nil {
		t.Fatalf("import backup: %v", err)
	}
	for syncID, wantPinned := range map[string]bool{
		sourceObservation.SyncID: true,
		targetObservation.SyncID: false,
	} {
		var restoredPinned bool
		if err := destination.DB().QueryRow(`SELECT pinned FROM observations WHERE sync_id = ?`, syncID).Scan(&restoredPinned); err != nil || restoredPinned != wantPinned {
			t.Fatalf("restored pinned state for %q = %t, err=%v, want %t", syncID, restoredPinned, err, wantPinned)
		}
	}
	var restoredReason, restoredEvidence, restoredStatus, restoredActor, restoredKind, restoredModel, restoredSession, restoredSupersededAt, restoredSupersededBy string
	var restoredConfidence float64
	if err := destination.DB().QueryRow(`SELECT r.reason, r.evidence, r.confidence, r.judgment_status, r.marked_by_actor, r.marked_by_kind, r.marked_by_model, r.session_id, r.superseded_at, superseding.sync_id
		FROM memory_relations r
		LEFT JOIN memory_relations superseding ON superseding.id = r.superseded_by_relation_id
		WHERE r.sync_id = ?`, "rel-backup-first").Scan(&restoredReason, &restoredEvidence, &restoredConfidence, &restoredStatus, &restoredActor, &restoredKind, &restoredModel, &restoredSession, &restoredSupersededAt, &restoredSupersededBy); err != nil {
		t.Fatalf("read restored relation: %v", err)
	}
	if restoredReason != "superseded reason" || restoredEvidence != `{"evidence":"backup"}` || restoredConfidence != confidence || restoredStatus != JudgmentStatusJudged || restoredActor != "agent:test" || restoredKind != "agent" || restoredModel != "test-model" || restoredSession != "backup-session" || restoredSupersededAt != "2026-01-03T00:00:00Z" || restoredSupersededBy != "rel-backup-replacement" {
		t.Fatalf("restored relation metadata = reason=%q evidence=%q confidence=%v status=%q actor=%q kind=%q model=%q session=%q superseded_at=%q superseded_by=%q", restoredReason, restoredEvidence, restoredConfidence, restoredStatus, restoredActor, restoredKind, restoredModel, restoredSession, restoredSupersededAt, restoredSupersededBy)
	}

	t.Run("missing relation endpoint rolls back", func(t *testing.T) {
		invalid := []byte(`{
			"version":"0.2.0",
			"sessions":[{"id":"invalid-backup-session","project":"backup-project","directory":"/tmp/backup","started_at":"2026-01-01T00:00:00Z"}],
			"observations":[{"sync_id":"obs-valid-endpoint","session_id":"invalid-backup-session","type":"note","title":"valid","content":"valid","project":"backup-project","scope":"project","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}],
			"relations":[{"sync_id":"rel-invalid-endpoint","source_id":"obs-valid-endpoint","target_id":"obs-missing-endpoint","relation":"related","judgment_status":"judged","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}]
		}`)
		var data ExportData
		if err := json.Unmarshal(invalid, &data); err != nil {
			t.Fatalf("decode invalid backup: %v", err)
		}
		destination := newTestStore(t)
		if _, err := destination.Import(&data); err == nil || !strings.Contains(err.Error(), "relation endpoint") {
			t.Fatalf("import invalid relation error = %v, want missing endpoint error", err)
		}
		for _, table := range []string{"sessions", "observations", "memory_relations"} {
			var count int
			if err := destination.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			if count != 0 {
				t.Fatalf("invalid relation import persisted %d %s rows", count, table)
			}
		}
	})
}

func TestExportImportRoundTripPreservesOrphanedRelationsWithoutEndpoints(t *testing.T) {
	source := newTestStore(t)
	if err := source.CreateSession("orphaned-backup-session", "backup-project", "/tmp/backup"); err != nil {
		t.Fatalf("create source session: %v", err)
	}
	sourceID, err := source.AddObservation(AddObservationParams{SessionID: "orphaned-backup-session", Type: "decision", Title: "source", Content: "source content", Project: "backup-project", Scope: "project"})
	if err != nil {
		t.Fatalf("add source observation: %v", err)
	}
	targetID, err := source.AddObservation(AddObservationParams{SessionID: "orphaned-backup-session", Type: "decision", Title: "target", Content: "target content", Project: "backup-project", Scope: "project"})
	if err != nil {
		t.Fatalf("add target observation: %v", err)
	}
	sourceObservation, err := source.GetObservation(sourceID)
	if err != nil {
		t.Fatalf("get source observation: %v", err)
	}
	targetObservation, err := source.GetObservation(targetID)
	if err != nil {
		t.Fatalf("get target observation: %v", err)
	}
	reason := "endpoint was hard deleted"
	evidence := `{"audit":"preserve"}`
	confidence := 0.73
	actor := "agent:audit"
	kind := "agent"
	model := "audit-model"
	sessionID := "orphaned-backup-session"
	relations := []BackupRelation{
		{SyncID: "rel-orphaned-missing-source", SourceID: "obs-missing-source", TargetID: targetObservation.SyncID, Relation: RelationConflictsWith, Reason: &reason, Evidence: &evidence, Confidence: &confidence, JudgmentStatus: JudgmentStatusOrphaned, MarkedByActor: &actor, MarkedByKind: &kind, MarkedByModel: &model, SessionID: &sessionID, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-02T00:00:00Z"},
		{SyncID: "rel-orphaned-missing-target", SourceID: sourceObservation.SyncID, TargetID: "obs-missing-target", Relation: RelationSupersedes, Reason: &reason, Evidence: &evidence, Confidence: &confidence, JudgmentStatus: " ORPHANED ", MarkedByActor: &actor, MarkedByKind: &kind, MarkedByModel: &model, SessionID: &sessionID, CreatedAt: "2026-01-03T00:00:00Z", UpdatedAt: "2026-01-04T00:00:00Z"},
		{SyncID: "rel-orphaned-missing-both", SourceID: "obs-missing-both-source", TargetID: "obs-missing-both-target", Relation: RelationRelated, Reason: &reason, Evidence: &evidence, Confidence: &confidence, JudgmentStatus: JudgmentStatusOrphaned, MarkedByActor: &actor, MarkedByKind: &kind, MarkedByModel: &model, SessionID: &sessionID, CreatedAt: "2026-01-05T00:00:00Z", UpdatedAt: "2026-01-06T00:00:00Z"},
	}
	for _, relation := range relations {
		if _, err := source.DB().Exec(`INSERT INTO memory_relations
			(sync_id, source_id, target_id, relation, reason, evidence, confidence, judgment_status,
			 marked_by_actor, marked_by_kind, marked_by_model, session_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			relation.SyncID, relation.SourceID, relation.TargetID, relation.Relation, relation.Reason, relation.Evidence, relation.Confidence,
			relation.JudgmentStatus, relation.MarkedByActor, relation.MarkedByKind, relation.MarkedByModel, relation.SessionID,
			relation.CreatedAt, relation.UpdatedAt); err != nil {
			t.Fatalf("seed orphaned relation %q: %v", relation.SyncID, err)
		}
	}

	exported, err := source.Export()
	if err != nil {
		t.Fatalf("export source: %v", err)
	}
	bytes, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal backup: %v", err)
	}
	var imported ExportData
	if err := json.Unmarshal(bytes, &imported); err != nil {
		t.Fatalf("decode backup: %v", err)
	}
	destination := newTestStore(t)
	if _, err := destination.Import(&imported); err != nil {
		t.Fatalf("import backup: %v", err)
	}
	restored, err := destination.Export()
	if err != nil {
		t.Fatalf("export restored backup: %v", err)
	}
	for i := range exported.Relations {
		if exported.Relations[i].SyncID == "rel-orphaned-missing-target" {
			exported.Relations[i].JudgmentStatus = JudgmentStatusOrphaned
		}
	}
	if !reflect.DeepEqual(restored.Relations, exported.Relations) {
		t.Fatalf("restored orphaned relations = %#v, want canonical %#v", restored.Relations, exported.Relations)
	}

	visible, err := destination.GetRelationsForObservations([]string{sourceObservation.SyncID, targetObservation.SyncID})
	if err != nil {
		t.Fatalf("get restored relations: %v", err)
	}
	for syncID, relationSet := range visible {
		if len(relationSet.AsSource) != 0 || len(relationSet.AsTarget) != 0 {
			t.Fatalf("visible orphaned relations for %q = %#v", syncID, relationSet)
		}
	}
}

func TestImportRejectsNonOrphanedDanglingAndMissingSupersedingRelations(t *testing.T) {
	for _, status := range []string{JudgmentStatusPending, JudgmentStatusJudged, "rejected", "orphaned-rejected"} {
		t.Run(status, func(t *testing.T) {
			destination := newTestStore(t)
			project := "backup-project"
			data := &ExportData{
				Version:      "0.2.0",
				Sessions:     []Session{{ID: "invalid-relation-session", Project: "backup-project", Directory: "/tmp/backup", StartedAt: "2026-01-01T00:00:00Z"}},
				Observations: []Observation{{SyncID: "obs-valid-endpoint", SessionID: "invalid-relation-session", Type: "note", Title: "valid", Content: "valid", Project: &project, Scope: "project", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}},
				Relations:    []BackupRelation{{SyncID: "rel-invalid-endpoint", SourceID: "obs-valid-endpoint", TargetID: "obs-missing-endpoint", Relation: RelationRelated, JudgmentStatus: status, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}},
			}
			if _, err := destination.Import(data); err == nil || !strings.Contains(err.Error(), "relation endpoint") {
				t.Fatalf("import dangling %s relation error = %v, want missing endpoint error", status, err)
			}
			assertImportRelationRollback(t, destination)
		})
	}

	destination := newTestStore(t)
	project := "backup-project"
	missingSuperseding := "rel-not-in-backup"
	data := &ExportData{
		Version:  "0.2.0",
		Sessions: []Session{{ID: "missing-superseding-session", Project: "backup-project", Directory: "/tmp/backup", StartedAt: "2026-01-01T00:00:00Z"}},
		Observations: []Observation{
			{SyncID: "obs-superseding-source", SessionID: "missing-superseding-session", Type: "note", Title: "source", Content: "source", Project: &project, Scope: "project", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"},
			{SyncID: "obs-superseding-target", SessionID: "missing-superseding-session", Type: "note", Title: "target", Content: "target", Project: &project, Scope: "project", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"},
		},
		Relations: []BackupRelation{{SyncID: "rel-missing-superseding", SourceID: "obs-superseding-source", TargetID: "obs-superseding-target", Relation: RelationSupersedes, JudgmentStatus: JudgmentStatusOrphaned, SupersededByRelationSyncID: &missingSuperseding, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}},
	}
	if _, err := destination.Import(data); err == nil || !strings.Contains(err.Error(), "superseding relation") {
		t.Fatalf("import missing superseding relation error = %v, want missing superseding relation error", err)
	}
	assertImportRelationRollback(t, destination)
}

func TestImportValidatesMissingSupersedingRelationForExistingRelation(t *testing.T) {
	destination := newTestStore(t)
	const sessionID = "existing-relation-session"
	if err := destination.CreateSession(sessionID, "backup-project", "/tmp/backup"); err != nil {
		t.Fatalf("create existing session: %v", err)
	}
	sourceID, err := destination.AddObservation(AddObservationParams{SessionID: sessionID, Type: "note", Title: "source", Content: "source", Project: "backup-project", Scope: "project"})
	if err != nil {
		t.Fatalf("add existing source observation: %v", err)
	}
	targetID, err := destination.AddObservation(AddObservationParams{SessionID: sessionID, Type: "note", Title: "target", Content: "target", Project: "backup-project", Scope: "project"})
	if err != nil {
		t.Fatalf("add existing target observation: %v", err)
	}
	source, err := destination.GetObservation(sourceID)
	if err != nil {
		t.Fatalf("get existing source observation: %v", err)
	}
	target, err := destination.GetObservation(targetID)
	if err != nil {
		t.Fatalf("get existing target observation: %v", err)
	}
	if _, err := destination.SaveRelation(SaveRelationParams{SyncID: "rel-existing-no-superseder", SourceID: source.SyncID, TargetID: target.SyncID}); err != nil {
		t.Fatalf("seed existing relation: %v", err)
	}

	project := "backup-project"
	missingSuperseding := "rel-missing-superseder"
	data := &ExportData{
		Version:      "0.2.0",
		Sessions:     []Session{{ID: "rolled-back-session", Project: project, Directory: "/tmp/rollback", StartedAt: "2026-01-01T00:00:00Z"}},
		Observations: []Observation{{SyncID: "obs-rolled-back", SessionID: "rolled-back-session", Type: "note", Title: "rollback", Content: "rollback", Project: &project, Scope: "project", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}},
		Relations:    []BackupRelation{{SyncID: "rel-existing-no-superseder", SourceID: source.SyncID, TargetID: target.SyncID, Relation: RelationRelated, JudgmentStatus: JudgmentStatusPending, SupersededByRelationSyncID: &missingSuperseding, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}},
	}
	if _, err := destination.Import(data); err == nil || !strings.Contains(err.Error(), "superseding relation") {
		t.Fatalf("import existing relation with missing superseder error = %v, want missing superseding relation error", err)
	}

	for table, want := range map[string]int{"sessions": 1, "observations": 2, "memory_relations": 1} {
		var count int
		if err := destination.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != want {
			t.Fatalf("%s count = %d, want %d after rollback", table, count, want)
		}
	}
	var supersedingID sql.NullInt64
	if err := destination.DB().QueryRow(`SELECT superseded_by_relation_id FROM memory_relations WHERE sync_id = ?`, "rel-existing-no-superseder").Scan(&supersedingID); err != nil {
		t.Fatalf("read existing relation superseder: %v", err)
	}
	if supersedingID.Valid {
		t.Fatalf("existing relation superseder = %d, want no mutation", supersedingID.Int64)
	}
}

func assertImportRelationRollback(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range []string{"sessions", "observations", "memory_relations"} {
		var count int
		if err := s.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("invalid relation import persisted %d %s rows", count, table)
		}
	}
}

func TestImportRejectsUnsupportedExportVersion(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("existing-session", "backup-project", "/tmp/existing"); err != nil {
		t.Fatalf("seed existing session: %v", err)
	}
	data := &ExportData{Version: "9.0.0", Sessions: []Session{{ID: "future-session", Project: "backup-project", Directory: "/tmp/future", StartedAt: "2026-01-01T00:00:00Z"}}}
	if _, err := s.Import(data); err == nil || !strings.Contains(err.Error(), "unsupported export version") {
		t.Fatalf("future version import error = %v, want unsupported version error", err)
	}
	var sessions int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessions != 1 {
		t.Fatalf("future version import changed session count to %d, want 1", sessions)
	}
}

func TestImportLegacyExportWithoutRelationsAndPinned(t *testing.T) {
	raw := []byte(`{
		"version":"0.1.0",
		"sessions":[{"id":"legacy-backup-session","project":"backup-project","directory":"/tmp/legacy","started_at":"2026-01-01T00:00:00Z"}],
		"observations":[{"sync_id":"obs-legacy-backup","session_id":"legacy-backup-session","type":"note","title":"legacy","content":"legacy content","project":"backup-project","scope":"project","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}]
	}`)
	var data ExportData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("decode legacy export: %v", err)
	}
	s := newTestStore(t)
	if _, err := s.Import(&data); err != nil {
		t.Fatalf("import legacy export: %v", err)
	}
	var pinned bool
	if err := s.DB().QueryRow(`SELECT pinned FROM observations WHERE sync_id = ?`, "obs-legacy-backup").Scan(&pinned); err != nil || pinned {
		t.Fatalf("legacy pinned state = %t, err=%v, want false", pinned, err)
	}
	for _, table := range []string{"sessions", "observations", "memory_relations"} {
		var count int
		if err := s.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		want := 0
		if table != "memory_relations" {
			want = 1
		}
		if count != want {
			t.Fatalf("legacy import %s count = %d, want %d", table, count, want)
		}
	}
}

func TestImportSkipsObservationWithExistingSyncID(t *testing.T) {
	s := newTestStore(t)
	now := Now()
	project := "engram"
	observations := make([]Observation, 3)
	for i := range observations {
		observations[i] = Observation{
			SyncID:    fmt.Sprintf("obs-import-idempotent-%d", i),
			SessionID: "import-session",
			Type:      "bugfix",
			Title:     fmt.Sprintf("idempotent import %d", i),
			Content:   fmt.Sprintf("import observation %d once", i),
			Project:   &project,
			Scope:     "project",
			CreatedAt: now,
			UpdatedAt: now,
		}
	}
	data := &ExportData{
		Sessions: []Session{{
			ID:        "import-session",
			Project:   "engram",
			Directory: "/tmp/engram",
			StartedAt: now,
		}},
		Observations: observations,
	}

	first, err := s.Import(data)
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	if first.ObservationsImported != 3 {
		t.Fatalf("first import observations = %d, want 3", first.ObservationsImported)
	}

	for attempt := 2; attempt <= 3; attempt++ {
		result, err := s.Import(data)
		if err != nil {
			t.Fatalf("import attempt %d: %v", attempt, err)
		}
		if result.ObservationsImported != 0 || result.ObservationsUpdated != 0 || result.ObservationsSkippedStale != 3 {
			t.Fatalf("import attempt %d result = %+v, want three stale skips", attempt, result)
		}
	}

	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM observations WHERE sync_id LIKE 'obs-import-idempotent-%'").Scan(&count); err != nil {
		t.Fatalf("count imported observations: %v", err)
	}
	if count != 3 {
		t.Fatalf("stored observations = %d, want 3", count)
	}
}

func TestImportStoresObservationProjectAsText(t *testing.T) {
	s := newTestStore(t)
	now := Now()
	project := "engram"
	_, err := s.Import(&ExportData{
		Sessions:     []Session{{ID: "import-project-storage", Project: project, Directory: "/tmp/engram", StartedAt: now}},
		Observations: []Observation{{SyncID: "obs-import-project-storage", SessionID: "import-project-storage", Type: "bugfix", Title: "Import project as text", Content: "Import boundary stores text", Project: &project, Scope: "project", CreatedAt: now, UpdatedAt: now}},
	})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	var storageClass string
	if err := s.db.QueryRow(`SELECT typeof(project) FROM observations WHERE sync_id = ?`, "obs-import-project-storage").Scan(&storageClass); err != nil {
		t.Fatalf("read project storage class: %v", err)
	}
	if storageClass != "text" {
		t.Fatalf("project storage class = %q, want text", storageClass)
	}
}

func TestImportObservationUsesLastWriteWinsOrdering(t *testing.T) {
	s := newTestStore(t)
	project := "engram"
	base := &ExportData{
		Sessions:     []Session{{ID: "import-lww-session", Project: project, Directory: "/tmp", StartedAt: "2026-01-01 00:00:00"}},
		Observations: []Observation{{SyncID: "import-lww-observation", SessionID: "import-lww-session", Type: "note", Title: "old", Content: "old", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00"}},
	}
	if result, err := s.Import(base); err != nil || result.ObservationsImported != 1 {
		t.Fatalf("base import = %+v, %v", result, err)
	}

	newer := *base
	newer.Observations = []Observation{{SyncID: "import-lww-observation", SessionID: "import-lww-session", Type: "note", Title: "new", Content: "new", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-02 00:00:00"}}
	if result, err := s.Import(&newer); err != nil || result.ObservationsImported != 0 || result.ObservationsUpdated != 1 || result.ObservationsSkippedStale != 0 {
		t.Fatalf("newer import = %+v, %v; updates must not be counted as inserts", result, err)
	}
	offsetOlder := newer
	offsetOlder.Observations[0].Title = "offset older"
	offsetOlder.Observations[0].UpdatedAt = "2026-01-02T01:00:00+02:00"
	if result, err := s.Import(&offsetOlder); err != nil || result.ObservationsSkippedStale != 1 {
		t.Fatalf("offset older import = %+v, %v", result, err)
	}
	if got := scalarString(t, s, `SELECT title FROM observations WHERE sync_id = ?`, "import-lww-observation"); got != "new" {
		t.Fatalf("offset older changed title to %q", got)
	}
	older := newer
	older.Observations = []Observation{{SyncID: "import-lww-observation", SessionID: "import-lww-session", Type: "note", Title: "older", Content: "older", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 12:00:00"}}
	if result, err := s.Import(&older); err != nil || result.ObservationsSkippedStale != 1 {
		t.Fatalf("older import: %v", err)
	}
	if got := scalarString(t, s, `SELECT title FROM observations WHERE sync_id = ?`, "import-lww-observation"); got != "new" {
		t.Fatalf("title = %q, want newer snapshot", got)
	}

	for _, tc := range []struct {
		name, updatedAt, wantTitle string
	}{
		{name: "fractional newer", updatedAt: "2026-01-02 00:00:00.500000000", wantTitle: "fractional newer"},
		{name: "fractional older", updatedAt: "2026-01-02 00:00:00.400000000", wantTitle: "fractional newer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := s.Import(&ExportData{Observations: []Observation{{SyncID: "import-lww-observation", SessionID: "import-lww-session", Type: "note", Title: tc.name, Content: tc.name, Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: tc.updatedAt}}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "fractional newer" && (result.ObservationsUpdated != 1 || result.ObservationsSkippedStale != 0) {
				t.Fatalf("result = %+v, want update", result)
			}
			if tc.name == "fractional older" && (result.ObservationsUpdated != 0 || result.ObservationsSkippedStale != 1) {
				t.Fatalf("result = %+v, want stale skip", result)
			}
			if got := scalarString(t, s, `SELECT title FROM observations WHERE sync_id = ?`, "import-lww-observation"); got != tc.wantTitle {
				t.Fatalf("title = %q, want %q", got, tc.wantTitle)
			}
		})
	}

	result, err := s.Import(&ExportData{Observations: []Observation{{SyncID: "import-lww-observation", SessionID: "import-lww-session", Type: "note", Title: "invalid incoming", Content: "invalid incoming", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "not-a-time"}}})
	if err != nil || result.ObservationsSkippedStale != 1 {
		t.Fatalf("invalid incoming import = %+v, %v", result, err)
	}
	if got := scalarString(t, s, `SELECT title FROM observations WHERE sync_id = ?`, "import-lww-observation"); got != "fractional newer" {
		t.Fatalf("invalid incoming changed title to %q", got)
	}
	if _, err := s.db.Exec(`UPDATE observations SET updated_at = ? WHERE sync_id = ?`, "not-a-time", "import-lww-observation"); err != nil {
		t.Fatal(err)
	}
	result, err = s.Import(&ExportData{Observations: []Observation{{SyncID: "import-lww-observation", SessionID: "import-lww-session", Type: "note", Title: "invalid current", Content: "invalid current", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-03 00:00:00"}}})
	if err != nil || result.ObservationsSkippedStale != 1 {
		t.Fatalf("invalid current import = %+v, %v", result, err)
	}
	if got := scalarString(t, s, `SELECT title FROM observations WHERE sync_id = ?`, "import-lww-observation"); got != "fractional newer" {
		t.Fatalf("invalid current changed title to %q", got)
	}
}

// TestImportPreservesOrgOnInsertAndUpdate is a regression test for #776:
// Import must carry org through both the insert branch (new sync_id) and
// the update branch (an existing sync_id with a newer snapshot), mirroring
// how the last-write-wins ordering test already covers title/content.
func TestImportPreservesOrgOnInsertAndUpdate(t *testing.T) {
	s := newTestStore(t)
	project := "engram"
	acme := "acme-corp"
	globex := "globex-inc"

	base := &ExportData{
		Sessions:     []Session{{ID: "import-org-session", Project: project, Directory: "/tmp", StartedAt: "2026-01-01 00:00:00"}},
		Observations: []Observation{{SyncID: "import-org-observation", SessionID: "import-org-session", Type: "note", Title: "org on insert", Content: "org on insert", Project: &project, Scope: "project", Org: &acme, CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00"}},
	}
	if result, err := s.Import(base); err != nil || result.ObservationsImported != 1 {
		t.Fatalf("base import = %+v, %v", result, err)
	}
	obs, err := s.GetObservationBySyncID("import-org-observation")
	if err != nil {
		t.Fatalf("get imported observation: %v", err)
	}
	if obs.Org == nil || *obs.Org != acme {
		t.Fatalf("expected org %q after insert, got %#v", acme, obs.Org)
	}

	newer := *base
	newer.Observations = []Observation{{SyncID: "import-org-observation", SessionID: "import-org-session", Type: "note", Title: "org on update", Content: "org on update", Project: &project, Scope: "project", Org: &globex, CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-02 00:00:00"}}
	if result, err := s.Import(&newer); err != nil || result.ObservationsUpdated != 1 {
		t.Fatalf("newer import = %+v, %v", result, err)
	}
	obs, err = s.GetObservationBySyncID("import-org-observation")
	if err != nil {
		t.Fatalf("get updated observation: %v", err)
	}
	if obs.Org == nil || *obs.Org != globex {
		t.Fatalf("expected org %q after update, got %#v", globex, obs.Org)
	}
}

// TestImportLegacySnapshotPreservesOrg is a regression test: a legacy export
// snapshot from before org existed (#776) has no Org field set on its
// Observation values at all — decoding to nil, same shape as a real legacy
// JSON export file missing the "org" key entirely. Import's update branch
// must preserve the existing org in that case rather than overwriting it
// with NULL, the same nil-check-preserve pattern it already applies to
// created_at, revision_count, and duplicate_count. A newer snapshot that
// explicitly carries an empty org must still be honored as a real clear.
func TestImportLegacySnapshotPreservesOrg(t *testing.T) {
	s := newTestStore(t)
	project := "engram"
	acme := "acme-corp"
	empty := ""

	seed := &ExportData{
		Sessions:     []Session{{ID: "import-legacy-org-session", Project: project, Directory: "/tmp", StartedAt: "2026-01-01 00:00:00"}},
		Observations: []Observation{{SyncID: "import-legacy-org-observation", SessionID: "import-legacy-org-session", Type: "note", Title: "legacy org meta", Content: "seed with org", Project: &project, Scope: "project", Org: &acme, CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00"}},
	}
	if result, err := s.Import(seed); err != nil || result.ObservationsImported != 1 {
		t.Fatalf("seed import = %+v, %v", result, err)
	}

	// A legacy-shaped snapshot (Org never set, same as a pre-#776 export
	// file) must not clobber the seeded org.
	legacy := *seed
	legacy.Observations = []Observation{{SyncID: "import-legacy-org-observation", SessionID: "import-legacy-org-session", Type: "note", Title: "legacy org meta", Content: "updated by a pre-org snapshot", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-02 00:00:00"}}
	if result, err := s.Import(&legacy); err != nil || result.ObservationsUpdated != 1 {
		t.Fatalf("legacy-shaped import = %+v, %v", result, err)
	}
	obs, err := s.GetObservationBySyncID("import-legacy-org-observation")
	if err != nil {
		t.Fatalf("get observation after legacy-shaped import: %v", err)
	}
	if obs.Org == nil || *obs.Org != acme {
		t.Fatalf("expected org %q preserved through legacy-shaped snapshot, got %#v", acme, obs.Org)
	}
	if obs.Content != "updated by a pre-org snapshot" {
		t.Fatalf("expected content updated by legacy-shaped snapshot, got %q", obs.Content)
	}

	// A snapshot that explicitly carries an empty org must clear it, not
	// preserve the old value.
	cleared := *seed
	cleared.Observations = []Observation{{SyncID: "import-legacy-org-observation", SessionID: "import-legacy-org-session", Type: "note", Title: "legacy org meta", Content: "explicitly cleared org", Project: &project, Scope: "project", Org: &empty, CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-03 00:00:00"}}
	if result, err := s.Import(&cleared); err != nil || result.ObservationsUpdated != 1 {
		t.Fatalf("explicit-clear import = %+v, %v", result, err)
	}
	obs, err = s.GetObservationBySyncID("import-legacy-org-observation")
	if err != nil {
		t.Fatalf("get observation after explicit clear: %v", err)
	}
	if derefString(obs.Org) != "" {
		t.Fatalf("expected org cleared by an explicit empty value, got %#v", obs.Org)
	}
}

func TestImportObservationPreservesFieldsFromPartialNewerSnapshot(t *testing.T) {
	project := "engram"
	base := Observation{
		SyncID:         "import-partial-observation",
		SessionID:      "import-partial-session",
		Type:           "note",
		Title:          "base",
		Content:        "base",
		Project:        &project,
		Scope:          "project",
		RevisionCount:  4,
		DuplicateCount: 3,
		CreatedAt:      "2026-01-01 00:00:00",
		UpdatedAt:      "2026-01-01 00:00:00",
	}
	baseData := &ExportData{
		Sessions:     []Session{{ID: base.SessionID, Project: project, Directory: "/tmp", StartedAt: base.CreatedAt}},
		Observations: []Observation{base},
	}

	for _, tc := range []struct {
		name, createdAt string
		revisionCount   int
		duplicateCount  int
	}{
		{name: "empty created at and zero counts", revisionCount: 0, duplicateCount: 0},
		{name: "invalid created at and negative counts", createdAt: "not-a-time", revisionCount: -1, duplicateCount: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if _, err := s.Import(baseData); err != nil {
				t.Fatalf("base import: %v", err)
			}

			partial := base
			partial.Title = "newer partial"
			partial.Content = "newer partial"
			partial.CreatedAt = tc.createdAt
			partial.UpdatedAt = "2026-01-02 00:00:00"
			partial.RevisionCount = tc.revisionCount
			partial.DuplicateCount = tc.duplicateCount
			if result, err := s.Import(&ExportData{Observations: []Observation{partial}}); err != nil || result.ObservationsUpdated != 1 {
				t.Fatalf("partial newer import = %+v, %v", result, err)
			}

			if got := scalarString(t, s, `SELECT created_at FROM observations WHERE sync_id = ?`, base.SyncID); got != base.CreatedAt {
				t.Fatalf("created_at = %q, want %q", got, base.CreatedAt)
			}
			if got := scalarInt(t, s, `SELECT revision_count FROM observations WHERE sync_id = ?`, base.SyncID); got != base.RevisionCount {
				t.Fatalf("revision_count = %d, want %d", got, base.RevisionCount)
			}
			if got := scalarInt(t, s, `SELECT duplicate_count FROM observations WHERE sync_id = ?`, base.SyncID); got != base.DuplicateCount {
				t.Fatalf("duplicate_count = %d, want %d", got, base.DuplicateCount)
			}
		})
	}

	t.Run("valid created at and positive counts apply", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.Import(baseData); err != nil {
			t.Fatalf("base import: %v", err)
		}

		newer := base
		newer.CreatedAt = "2025-12-31 00:00:00"
		newer.UpdatedAt = "2026-01-02 00:00:00"
		newer.RevisionCount = 6
		newer.DuplicateCount = 5
		if result, err := s.Import(&ExportData{Observations: []Observation{newer}}); err != nil || result.ObservationsUpdated != 1 {
			t.Fatalf("newer import = %+v, %v", result, err)
		}

		if got := scalarString(t, s, `SELECT created_at FROM observations WHERE sync_id = ?`, base.SyncID); got != newer.CreatedAt {
			t.Fatalf("created_at = %q, want %q", got, newer.CreatedAt)
		}
		if got := scalarInt(t, s, `SELECT revision_count FROM observations WHERE sync_id = ?`, base.SyncID); got != newer.RevisionCount {
			t.Fatalf("revision_count = %d, want %d", got, newer.RevisionCount)
		}
		if got := scalarInt(t, s, `SELECT duplicate_count FROM observations WHERE sync_id = ?`, base.SyncID); got != newer.DuplicateCount {
			t.Fatalf("duplicate_count = %d, want %d", got, newer.DuplicateCount)
		}
	})
}

func TestImportOlderObservationDoesNotResurrectLocalDeletion(t *testing.T) {
	s := newTestStore(t)
	project := "engram"
	if _, err := s.Import(&ExportData{
		Sessions:     []Session{{ID: "import-delete-session", Project: project, Directory: "/tmp", StartedAt: "2026-01-01 00:00:00"}},
		Observations: []Observation{{SyncID: "import-delete-observation", SessionID: "import-delete-session", Type: "note", Title: "active", Content: "active", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET deleted_at = ?, updated_at = ? WHERE sync_id = ?`, "2026-01-02 00:00:00", "2026-01-02 00:00:00", "import-delete-observation"); err != nil {
		t.Fatal(err)
	}
	result, err := s.Import(&ExportData{Observations: []Observation{{SyncID: "import-delete-observation", SessionID: "import-delete-session", Type: "note", Title: "stale active", Content: "stale active", Project: &project, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 12:00:00"}}})
	if err != nil {
		t.Fatal(err)
	}
	if result.ObservationsImported != 0 || result.ObservationsSkippedStale != 1 || scalarInt(t, s, `SELECT count(*) FROM observations WHERE sync_id = ? AND deleted_at IS NOT NULL`, "import-delete-observation") != 1 {
		t.Fatalf("older active snapshot changed local deletion: result=%+v", result)
	}
}

func TestImportAdoptionAppendsCanonicalPromptMutation(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("adoption-pending", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPrompt(AddPromptParams{SessionID: "adoption-pending", Project: "engram", Content: "original"})
	if err != nil {
		t.Fatal(err)
	}
	syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
	before := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, syncID)
	_, err = s.Import(&ExportData{Prompts: []Prompt{{SyncID: syncID, SessionID: "adoption-pending", Project: "engram", Content: "original", SourceInboxID: "adopted"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, syncID); got != before+1 {
		t.Fatalf("mutation count = %d, want %d", got, before+1)
	}
	if got := scalarString(t, s, `SELECT ifnull(json_extract(payload, '$.source_inbox_id'), '') FROM sync_mutations WHERE entity = ? AND entity_key = ? ORDER BY seq ASC LIMIT 1`, SyncEntityPrompt, syncID); got != "" {
		t.Fatalf("original mutation identity changed to %q", got)
	}
	if got := scalarString(t, s, `SELECT json_extract(payload, '$.source_inbox_id') FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ? AND disposition = 'pending' ORDER BY seq DESC LIMIT 1`, SyncEntityPrompt, syncID, SyncOpUpsert); got != "adopted" {
		t.Fatalf("pending identity = %q", got)
	}
}

func TestImportAdoptionNormalizesLegacyProjectInMutation(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-adopt", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("alpha"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPrompt(AddPromptParams{SessionID: "legacy-adopt", Project: "alpha", Content: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
	if _, err := s.DB().Exec(`UPDATE user_prompts SET project = 'alpha ' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(&ExportData{Prompts: []Prompt{{SyncID: syncID, SessionID: "legacy-adopt", Project: "alpha", Content: "keep", SourceInboxID: "inbox"}}}); err != nil {
		t.Fatal(err)
	}
	var followUp SyncMutation
	if err := s.DB().QueryRow(`SELECT seq, entity, entity_key, op, payload FROM sync_mutations WHERE entity = 'prompt' AND entity_key = ? ORDER BY seq DESC LIMIT 1`, syncID).Scan(&followUp.Seq, &followUp.Entity, &followUp.EntityKey, &followUp.Op, &followUp.Payload); err != nil {
		t.Fatal(err)
	}
	if got := scalarString(t, s, `SELECT json_extract(payload, '$.project') FROM sync_mutations WHERE seq = ?`, followUp.Seq); got != "alpha" {
		t.Fatalf("pending project = %q", got)
	}
	peer := newTestStore(t)
	if err := peer.CreateSession("legacy-adopt", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	followUp.Seq = 1
	if err := peer.ApplyPulledMutation(DefaultSyncTargetKey, followUp); err != nil {
		t.Fatal(err)
	}
	exported, err := peer.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.Prompts) != 1 || exported.Prompts[0].SyncID != syncID || exported.Prompts[0].SourceInboxID != "inbox" {
		t.Fatalf("peer project prompts = %+v", exported.Prompts)
	}
}

func TestPulledPromptDeleteRejectsPairOwnedByOtherLivePrompt(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("pair-owner", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	a, err := s.AddPrompt(AddPromptParams{SessionID: "pair-owner", Project: "alpha", Content: "A", SourceInboxID: "key-a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.AddPrompt(AddPromptParams{SessionID: "pair-owner", Project: "alpha", Content: "B", SourceInboxID: "key-b"})
	if err != nil {
		t.Fatal(err)
	}
	aid := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, a)
	bid := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, b)
	payload := fmt.Sprintf(`{"sync_id":%q,"session_id":"pair-owner","source_inbox_id":"key-b","deleted":true}`, aid)
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: aid, Op: SyncOpDelete, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{aid, bid} {
		if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE sync_id = ?`, id); got != 1 {
			t.Fatalf("live %s = %d", id, got)
		}
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id IN (?,?)`, aid, bid); got != 0 {
		t.Fatalf("tombstones = %d", got)
	}
	rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead"})
	if err != nil || len(rows) != 1 || rows[0].PayloadRaw != payload || rows[0].ReasonCode != SyncPromptIdentityInvalidReasonCode || rows[0].RemoteSeq != 1 {
		t.Fatalf("dead evidence=%+v err=%v", rows, err)
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastPulledSeq != 1 {
		t.Fatalf("cursor=%+v err=%v", state, err)
	}
}

func TestImportAdoptionKeepsFollowUpAfterOriginalAck(t *testing.T) {
	for _, ackBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("ack before import=%t", ackBefore), func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("adoption-ack", "engram", "/tmp"); err != nil {
				t.Fatal(err)
			}
			if err := s.EnrollProject("engram"); err != nil {
				t.Fatal(err)
			}
			id, err := s.AddPrompt(AddPromptParams{SessionID: "adoption-ack", Project: "engram", Content: "canonical"})
			if err != nil {
				t.Fatal(err)
			}
			syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
			var originalSeq int64
			if err := s.db.QueryRow(`SELECT seq FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, syncID).Scan(&originalSeq); err != nil {
				t.Fatal(err)
			}
			// This seq models the immutable outbound request copied before import.
			if ackBefore {
				if err := s.AckSyncMutationSeqs(DefaultSyncTargetKey, []int64{originalSeq}); err != nil {
					t.Fatal(err)
				}
			}
			_, err = s.Import(&ExportData{Prompts: []Prompt{{SyncID: syncID, SessionID: "adoption-ack", Project: "engram", Content: "untrusted incoming", SourceInboxID: "adopted"}}})
			if err != nil {
				t.Fatal(err)
			}
			if !ackBefore {
				if err := s.AckSyncMutationSeqs(DefaultSyncTargetKey, []int64{originalSeq}); err != nil {
					t.Fatal(err)
				}
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND disposition = 'pending' AND seq > ? AND json_extract(payload, '$.source_inbox_id') = 'adopted' AND json_extract(payload, '$.content') = 'canonical'`, SyncEntityPrompt, syncID, originalSeq); got != 1 {
				t.Fatalf("canonical follow-up pending = %d, want 1", got)
			}
		})
	}
}

func TestImportAdoptionWithoutEnrollmentDoesNotEnqueue(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("adoption-unenrolled", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPrompt(AddPromptParams{SessionID: "adoption-unenrolled", Project: "engram", Content: "canonical"})
	if err != nil {
		t.Fatal(err)
	}
	syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
	before := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, syncID)
	if _, err := s.Import(&ExportData{Prompts: []Prompt{{SyncID: syncID, SessionID: "adoption-unenrolled", Project: "engram", SourceInboxID: "adopted"}}}); err != nil {
		t.Fatal(err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, syncID); got != before {
		t.Fatalf("mutation count = %d, want %d", got, before)
	}
}

func TestImportTombstoneRejectsForeignEffectiveProject(t *testing.T) {
	for _, project := range []string{"alpha", ""} {
		t.Run(fmt.Sprintf("persisted project %q", project), func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("foreign-project", "alpha", "/tmp"); err != nil {
				t.Fatal(err)
			}
			id, err := s.AddPrompt(AddPromptParams{SessionID: "foreign-project", Project: "alpha", Content: "live", SourceInboxID: "pair"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE user_prompts SET project = ? WHERE id = ?`, project, id); err != nil {
				t.Fatal(err)
			}
			if got := scalarString(t, s, `SELECT project FROM user_prompts WHERE id = ?`, id); got != project {
				t.Fatalf("persisted project = %q, want %q", got, project)
			}
			syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
			beta := "beta"
			_, err = s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "other-sync", SessionID: "foreign-project", SourceInboxID: "pair", Project: &beta, DeletedAt: Now()}}})
			if !errors.Is(err, ErrPulledPromptIdentityInvalid) {
				t.Fatalf("import error = %v", err)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE sync_id = ? AND content = 'live' AND project = ?`, syncID, project); got != 1 {
				t.Fatalf("live prompts = %d", got)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = 'other-sync'`); got != 0 {
				t.Fatalf("foreign tombstones = %d", got)
			}
		})
	}
}

func TestPulledDeleteRejectsPairOwnedByDifferentPrompt(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("pair-owner", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPrompt(AddPromptParams{SessionID: "pair-owner", Project: "alpha", Content: "live", SourceInboxID: "pair"})
	if err != nil {
		t.Fatal(err)
	}
	syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
	deleted := Now()
	payload := `{"sync_id":"unknown-pair","session_id":"pair-owner","source_inbox_id":"pair","deleted":true,"deleted_at":"` + deleted + `"}`
	err = s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntityPrompt, EntityKey: "unknown-pair", Op: SyncOpDelete, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = 'unknown-pair'`); got != 0 {
		t.Fatalf("conflicting tombstones = %d", got)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE sync_id = ?`, syncID); got != 1 {
		t.Fatalf("live prompts = %d", got)
	}
	rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead"})
	if err != nil || len(rows) != 1 || rows[0].PayloadRaw != payload || rows[0].ReasonCode != SyncPromptIdentityInvalidReasonCode || rows[0].RemoteSeq != 1 {
		t.Fatalf("dead evidence=%+v, err=%v", rows, err)
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastPulledSeq != 1 {
		t.Fatalf("pull cursor=%+v, err=%v", state, err)
	}
}

func TestImportAdoptsLegacyPromptInboxIdentity(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("adopt-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPrompt(AddPromptParams{SessionID: "adopt-session", Project: "engram", Content: "original"})
	if err != nil {
		t.Fatal(err)
	}
	syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
	incoming := &ExportData{Prompts: []Prompt{{SyncID: syncID, SessionID: "adopt-session", SourceInboxID: "inbox-a", Content: "imported", Project: "engram"}}}
	result, err := s.Import(incoming)
	if err != nil || result.PromptsImported != 0 {
		t.Fatalf("import = %+v, %v", result, err)
	}
	if got := scalarString(t, s, `SELECT ifnull(source_inbox_id, '') FROM user_prompts WHERE id = ?`, id); got != "inbox-a" {
		t.Fatalf("identity = %q", got)
	}
	replayed, inserted, err := s.AddPromptWithResult(AddPromptParams{SessionID: "adopt-session", Project: "engram", Content: "replay", SourceInboxID: "inbox-a"})
	if err != nil || inserted || replayed != id {
		t.Fatalf("replay = %d, %v, %v; original %d", replayed, inserted, err, id)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE session_id = ?`, "adopt-session"); got != 1 {
		t.Fatalf("prompt count = %d", got)
	}
}

func TestImportPromptInboxIdentityRequiresMatchingEffectiveProject(t *testing.T) {
	for _, tc := range []struct {
		name, localProject, incomingProject string
		conflict                            bool
	}{
		{"different shared projects", "alpha", "beta", true},
		{"same project", "alpha", "alpha", false},
		{"normalized project", " Alpha ", "ALPHA", false},
		{"canonical repeated separators", "Alpha--Project", "alpha-project", false},
		{"legacy blank project inherits session", "", "alpha", false},
		{"blank local inherits different session project", "", "beta", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("shared-project-session", "alpha", "/tmp"); err != nil {
				t.Fatal(err)
			}
			id, err := s.AddPrompt(AddPromptParams{SessionID: "shared-project-session", Project: "alpha", Content: "original"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE user_prompts SET project = ? WHERE id = ?`, tc.localProject, id); err != nil {
				t.Fatal(err)
			}
			syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
			_, err = s.Import(&ExportData{Prompts: []Prompt{{
				SyncID:        syncID,
				SessionID:     "shared-project-session",
				Project:       tc.incomingProject,
				SourceInboxID: "inbox-project",
				Content:       "replacement",
			}}})
			if tc.conflict && err == nil {
				t.Fatal("expected project conflict")
			}
			if !tc.conflict && err != nil {
				t.Fatal(err)
			}
			wantIdentity := "inbox-project"
			if tc.conflict {
				wantIdentity = ""
			}
			if got := scalarString(t, s, `SELECT ifnull(source_inbox_id, '') FROM user_prompts WHERE id = ?`, id); got != wantIdentity {
				t.Fatalf("identity = %q, want %q", got, wantIdentity)
			}
			if got := scalarString(t, s, `SELECT project FROM user_prompts WHERE id = ?`, id); got != tc.localProject {
				t.Fatalf("project = %q, want %q", got, tc.localProject)
			}
			if got := scalarString(t, s, `SELECT content FROM user_prompts WHERE id = ?`, id); got != "original" {
				t.Fatalf("content = %q, want original", got)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts`); got != 1 {
				t.Fatalf("row count = %d, want 1", got)
			}
		})
	}
}

func TestImportRejectsConflictingPromptInboxIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, localSession, localIdentity, incomingSession, incomingIdentity string
		owner                                                                bool
	}{
		{"established", "s1", "original", "s1", "different", false},
		{"cross session", "s1", "", "s2", "incoming", false},
		{"already owned", "s1", "", "s1", "incoming", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			for _, session := range []string{"s1", "s2"} {
				if err := s.CreateSession(session, "engram", "/tmp"); err != nil {
					t.Fatal(err)
				}
			}
			id, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: tc.localSession, Project: "engram", Content: "original", SourceInboxID: tc.localIdentity})
			if err != nil {
				t.Fatal(err)
			}
			if tc.owner {
				if _, _, err := s.AddPromptWithResult(AddPromptParams{SessionID: "s1", Project: "engram", Content: "owner", SourceInboxID: tc.incomingIdentity}); err != nil {
					t.Fatal(err)
				}
			}
			syncID := scalarString(t, s, `SELECT sync_id FROM user_prompts WHERE id = ?`, id)
			_, err = s.Import(&ExportData{Prompts: []Prompt{{SyncID: syncID, SessionID: tc.incomingSession, SourceInboxID: tc.incomingIdentity, Content: "replacement", Project: "engram"}}})
			if err == nil {
				t.Fatal("expected identity conflict")
			}
			if got := scalarString(t, s, `SELECT ifnull(source_inbox_id, '') FROM user_prompts WHERE id = ?`, id); got != tc.localIdentity {
				t.Fatalf("identity changed to %q", got)
			}
			if got := scalarString(t, s, `SELECT content FROM user_prompts WHERE id = ?`, id); got != "original" {
				t.Fatalf("content changed to %q", got)
			}
		})
	}
}

func TestPromptTombstoneIdentityCannotRebind(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("original", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("other", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	original := PromptTombstone{SyncID: "fixed", SessionID: "original", SourceInboxID: "key", DeletedAt: Now()}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{original}}); err != nil {
		t.Fatal(err)
	}
	for _, incoming := range []PromptTombstone{
		{SyncID: "fixed", SessionID: "other", SourceInboxID: "key", DeletedAt: Now()},
		{SyncID: "fixed", SessionID: "original", SourceInboxID: "different", DeletedAt: Now()},
	} {
		if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{incoming}}); !errors.Is(err, ErrPulledPromptIdentityInvalid) {
			t.Fatalf("conflicting import error = %v", err)
		}
		if got := scalarString(t, s, `SELECT session_id || ':' || source_inbox_id FROM prompt_tombstones WHERE sync_id = 'fixed'`); got != "original:key" {
			t.Fatalf("identity changed: %s", got)
		}
	}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "fixed", DeletedAt: Now()}}}); err != nil {
		t.Fatalf("sparse repeat: %v", err)
	}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "fixed", SessionID: "original", SourceInboxID: "key", DeletedAt: Now()}}}); err != nil {
		t.Fatalf("same identity: %v", err)
	}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "legacy", DeletedAt: Now()}, {SyncID: "legacy", SessionID: "original", SourceInboxID: "later", DeletedAt: Now()}}}); err != nil {
		t.Fatalf("legacy fill: %v", err)
	}
	if got := scalarString(t, s, `SELECT session_id || ':' || source_inbox_id FROM prompt_tombstones WHERE sync_id = 'legacy'`); got != "original:later" {
		t.Fatalf("legacy fill = %s", got)
	}
}

func TestImportPromptTombstoneProjectCannotRebind(t *testing.T) {
	s := newTestStore(t)
	original := PromptTombstone{SyncID: "fixed-project", SessionID: "owner", SourceInboxID: "key", Project: nullableString("alpha"), DeletedAt: Now()}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{original}}); err != nil {
		t.Fatal(err)
	}
	conflict := original
	conflict.Project = nullableString("beta")
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "rolled-back", DeletedAt: Now()}, conflict}}); !errors.Is(err, ErrPulledPromptIdentityInvalid) {
		t.Fatalf("conflicting project import error = %v", err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = 'rolled-back'`); got != 0 {
		t.Fatalf("failed import persisted earlier tombstone: %d", got)
	}
	owner, err := s.ExportProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(owner.PromptTombstones) != 1 || owner.PromptTombstones[0].SyncID != original.SyncID || owner.PromptTombstones[0].Project == nil || *owner.PromptTombstones[0].Project != "alpha" {
		t.Fatalf("owner lost tombstone: %+v", owner.PromptTombstones)
	}
	other, err := s.ExportProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if len(other.PromptTombstones) != 0 {
		t.Fatalf("other project leaked tombstone: %+v", other.PromptTombstones)
	}
	fresh := newTestStore(t)
	if _, err := fresh.Import(owner); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CreateSession("owner", "alpha", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if id, inserted, err := fresh.AddPromptWithResult(AddPromptParams{SessionID: "owner", Project: "alpha", Content: "replay", SourceInboxID: "key"}); !errors.Is(err, ErrPromptInboxDeleted) || id != 0 || inserted {
		t.Fatalf("replay accepted: id=%d inserted=%v err=%v", id, inserted, err)
	}
}

func TestImportConflictingTombstoneDoesNotDeleteMatchedPrompt(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("owner", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("other", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "fixed", SessionID: "owner", SourceInboxID: "key", DeletedAt: Now()}}}); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPrompt(AddPromptParams{SessionID: "other", Project: "engram", Content: "keep", SourceInboxID: "other-key"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE user_prompts SET sync_id = 'fixed' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(&ExportData{PromptTombstones: []PromptTombstone{{SyncID: "fixed", SessionID: "other", SourceInboxID: "other-key", DeletedAt: Now()}}}); !errors.Is(err, ErrPulledPromptIdentityInvalid) {
		t.Fatalf("conflicting matched import: %v", err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE id = ? AND content = 'keep'`, id); got != 1 {
		t.Fatalf("matched prompt lost: %d", got)
	}
	if got := scalarString(t, s, `SELECT session_id || ':' || source_inbox_id FROM prompt_tombstones WHERE sync_id = 'fixed'`); got != "owner:key" {
		t.Fatalf("identity changed: %s", got)
	}
}

func TestImportPromptIdentityAndTombstoneOrdering(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("import-prompt-session", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	base := &ExportData{Prompts: []Prompt{{SyncID: "import-prompt", SessionID: "import-prompt-session", Content: "first", Project: "engram", CreatedAt: "2026-01-01 00:00:00"}}}
	if result, err := s.Import(base); err != nil || result.PromptsImported != 1 {
		t.Fatalf("base prompt import = %+v, %v", result, err)
	}
	duplicate := &ExportData{Prompts: []Prompt{{SyncID: "import-prompt", SessionID: "import-prompt-session", Content: "must remain first", Project: "engram", CreatedAt: "2026-01-02 00:00:00"}}}
	if result, err := s.Import(duplicate); err != nil || result.PromptsImported != 0 {
		t.Fatalf("duplicate prompt import = %+v, %v", result, err)
	}
	if got := scalarString(t, s, `SELECT content FROM user_prompts WHERE sync_id = ?`, "import-prompt"); got != "first" {
		t.Fatalf("prompt content = %q, want immutable original", got)
	}

	if _, err := s.db.Exec(`INSERT INTO prompt_tombstones (sync_id, session_id, project, deleted_at) VALUES (?, ?, ?, ?)`, "import-tombstoned-prompt", "import-prompt-session", "engram", "2026-01-02 00:00:00"); err != nil {
		t.Fatal(err)
	}
	stale := &ExportData{Prompts: []Prompt{{SyncID: "import-tombstoned-prompt", SessionID: "import-prompt-session", Content: "stale", Project: "engram", CreatedAt: "2026-01-01 00:00:00"}}}
	if result, err := s.Import(stale); err != nil || result.PromptsImported != 0 {
		t.Fatalf("stale tombstoned prompt import = %+v, %v", result, err)
	}
	if _, err := s.db.Exec(`INSERT INTO prompt_tombstones (sync_id, session_id, project, deleted_at) VALUES (?, ?, ?, ?)`, "offset-tombstoned-prompt", "import-prompt-session", "engram", "2026-01-02T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	result, err := s.Import(&ExportData{Prompts: []Prompt{{SyncID: "offset-tombstoned-prompt", SessionID: "import-prompt-session", Content: "stale", Project: "engram", CreatedAt: "2026-01-02T01:00:00+02:00"}}})
	if err != nil || result.PromptsImported != 0 || scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "offset-tombstoned-prompt") != 1 || scalarInt(t, s, `SELECT count(*) FROM user_prompts WHERE sync_id = ?`, "offset-tombstoned-prompt") != 0 {
		t.Fatalf("offset stale tombstoned prompt import = %+v, %v", result, err)
	}
	newer := &ExportData{Prompts: []Prompt{{SyncID: "import-tombstoned-prompt", SessionID: "import-prompt-session", Content: "newer", Project: "engram", CreatedAt: "2026-01-03 00:00:00"}}}
	if result, err := s.Import(newer); err != nil || result.PromptsImported != 1 {
		t.Fatalf("newer tombstoned prompt import = %+v, %v", result, err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "import-tombstoned-prompt"); got != 0 {
		t.Fatalf("newer prompt left tombstone: %d", got)
	}

	if _, err := s.db.Exec(`INSERT INTO prompt_tombstones (sync_id, session_id, project, deleted_at) VALUES (?, ?, ?, ?)`, "fractional-tombstone", "import-prompt-session", "engram", "2026-01-04 00:00:00.500000000"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, createdAt              string
		wantImported, wantTombstones int
	}{
		{name: "fractional older", createdAt: "2026-01-04 00:00:00.400000000", wantImported: 0, wantTombstones: 1},
		{name: "fractional newer", createdAt: "2026-01-04 00:00:00.600000000", wantImported: 1, wantTombstones: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := s.Import(&ExportData{Prompts: []Prompt{{SyncID: "fractional-tombstone", SessionID: "import-prompt-session", Content: tc.name, Project: "engram", CreatedAt: tc.createdAt}}})
			if err != nil || result.PromptsImported != tc.wantImported {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "fractional-tombstone"); got != tc.wantTombstones {
				t.Fatalf("tombstones = %d, want %d", got, tc.wantTombstones)
			}
		})
	}
	if got := scalarString(t, s, `SELECT content FROM user_prompts WHERE sync_id = ?`, "fractional-tombstone"); got != "fractional newer" {
		t.Fatalf("prompt content = %q, want fractional newer", got)
	}
	if _, err := s.db.Exec(`INSERT INTO prompt_tombstones (sync_id, session_id, project, deleted_at) VALUES (?, ?, ?, ?)`, "invalid-tombstone", "import-prompt-session", "engram", "not-a-time"); err != nil {
		t.Fatal(err)
	}
	result, err = s.Import(&ExportData{Prompts: []Prompt{{SyncID: "invalid-tombstone", SessionID: "import-prompt-session", Content: "must remain deleted", Project: "engram", CreatedAt: "2026-01-05 00:00:00"}}})
	if err != nil || result.PromptsImported != 0 {
		t.Fatalf("invalid tombstone import = %+v, %v", result, err)
	}
	if got := scalarInt(t, s, `SELECT count(*) FROM prompt_tombstones WHERE sync_id = ?`, "invalid-tombstone"); got != 1 {
		t.Fatalf("invalid tombstone was removed: %d", got)
	}
}

func TestExportImportEdgeBranches(t *testing.T) {
	t.Run("export fails when observations query fails", func(t *testing.T) {
		s := newTestStore(t)

		if _, err := s.db.Exec(`
			DROP TRIGGER IF EXISTS obs_fts_insert;
			DROP TRIGGER IF EXISTS obs_fts_update;
			DROP TRIGGER IF EXISTS obs_fts_delete;
			DROP TABLE IF EXISTS observations_fts;
			DROP TABLE observations;
		`); err != nil {
			t.Fatalf("drop observations: %v", err)
		}

		_, err := s.Export()
		if err == nil || !strings.Contains(err.Error(), "export observations") {
			t.Fatalf("expected observations export error, got %v", err)
		}
	})

	t.Run("export fails when prompts query fails", func(t *testing.T) {
		s := newTestStore(t)

		if _, err := s.db.Exec(`
			DROP TRIGGER IF EXISTS prompt_fts_insert;
			DROP TRIGGER IF EXISTS prompt_fts_update;
			DROP TRIGGER IF EXISTS prompt_fts_delete;
			DROP TABLE IF EXISTS prompts_fts;
			DROP TABLE user_prompts;
		`); err != nil {
			t.Fatalf("drop prompts: %v", err)
		}

		_, err := s.Export()
		if err == nil || !strings.Contains(err.Error(), "export prompts") {
			t.Fatalf("expected prompts export error, got %v", err)
		}
	})

	t.Run("import begin tx fails on closed db", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		_, err := s.Import(&ExportData{})
		if err == nil || !strings.Contains(err.Error(), "begin tx") {
			t.Fatalf("expected begin tx import error, got %v", err)
		}
	})

	t.Run("import fails on observation fk error", func(t *testing.T) {
		s := newTestStore(t)
		_, err := s.Import(&ExportData{
			Observations: []Observation{{
				ID:        1,
				SessionID: "missing-session",
				Type:      "bugfix",
				Title:     "x",
				Content:   "y",
				Scope:     "project",
				CreatedAt: Now(),
				UpdatedAt: Now(),
			}},
		})
		if err == nil || !strings.Contains(err.Error(), "import observation") {
			t.Fatalf("expected observation import error, got %v", err)
		}
	})

	t.Run("import fails on prompt fk error", func(t *testing.T) {
		s := newTestStore(t)
		_, err := s.Import(&ExportData{
			Prompts: []Prompt{{
				ID:        1,
				SessionID: "missing-session",
				Content:   "prompt",
				Project:   "engram",
				CreatedAt: Now(),
			}},
		})
		if err == nil || !strings.Contains(err.Error(), "import prompt") {
			t.Fatalf("expected prompt import error, got %v", err)
		}
	})
}

func TestNewErrorBranches(t *testing.T) {
	t.Run("fails when data dir is a file", func(t *testing.T) {
		base := t.TempDir()
		badPath := filepath.Join(base, "not-a-dir")
		if err := os.WriteFile(badPath, []byte("x"), 0600); err != nil {
			t.Fatalf("write file: %v", err)
		}

		cfg := mustDefaultConfig(t)
		cfg.DataDir = badPath

		_, err := New(cfg)
		if err == nil || !strings.Contains(err.Error(), "create data dir") {
			t.Fatalf("expected create data dir error, got %v", err)
		}
	})

	t.Run("fails when db path is a directory", func(t *testing.T) {
		dataDir := t.TempDir()
		dbAsDir := filepath.Join(dataDir, "engram.db")
		if err := os.Mkdir(dbAsDir, 0755); err != nil {
			t.Fatalf("mkdir db path: %v", err)
		}

		cfg := mustDefaultConfig(t)
		cfg.DataDir = dataDir

		_, err := New(cfg)
		if err == nil {
			t.Fatalf("expected New to fail when db path is a directory")
		}
	})

	t.Run("fails when migration encounters conflicting object", func(t *testing.T) {
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "engram.db")

		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		_, err = db.Exec(`
			CREATE TABLE sessions (
				id TEXT PRIMARY KEY,
				project TEXT NOT NULL,
				directory TEXT NOT NULL,
				started_at TEXT NOT NULL,
				ended_at TEXT,
				summary TEXT
			);
			CREATE TABLE user_prompts (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL,
				content TEXT NOT NULL,
				created_at TEXT NOT NULL
			);
		`)
		if err != nil {
			_ = db.Close()
			t.Fatalf("create conflicting view: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}

		cfg := mustDefaultConfig(t)
		cfg.DataDir = dataDir

		_, err = New(cfg)
		if err == nil || !strings.Contains(err.Error(), "migration") {
			t.Fatalf("expected migration error, got %v", err)
		}
	})
}

func TestMigrationInternalErrorAndNoopBranches(t *testing.T) {
	t.Run("addColumnIfNotExists adds then noops", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.db.Exec(`CREATE TABLE extra_table (id INTEGER)`); err != nil {
			t.Fatalf("create extra table: %v", err)
		}

		if err := s.addColumnIfNotExists("extra_table", "name", "TEXT"); err != nil {
			t.Fatalf("add column: %v", err)
		}
		if err := s.addColumnIfNotExists("extra_table", "name", "TEXT"); err != nil {
			t.Fatalf("add existing column should noop: %v", err)
		}

		if err := s.addColumnIfNotExists("missing_table", "x", "TEXT"); err == nil {
			t.Fatalf("expected missing table error")
		}
	})

	t.Run("legacy migrate noops when id is primary key", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.migrateLegacyObservationsTable(); err != nil {
			t.Fatalf("expected noop for modern schema: %v", err)
		}
	})

	t.Run("legacy migrate fails if temp table already exists", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.db.Exec(`
			DROP TRIGGER IF EXISTS obs_fts_insert;
			DROP TRIGGER IF EXISTS obs_fts_update;
			DROP TRIGGER IF EXISTS obs_fts_delete;
			DROP TABLE IF EXISTS observations_fts;
			DROP TABLE observations;
			CREATE TABLE observations (
				id INT,
				session_id TEXT,
				type TEXT,
				title TEXT,
				content TEXT,
				created_at TEXT
			);
			CREATE TABLE observations_migrated (id INTEGER PRIMARY KEY);
		`); err != nil {
			t.Fatalf("prepare legacy schema: %v", err)
		}

		err := s.migrateLegacyObservationsTable()
		if err == nil || !strings.Contains(err.Error(), "create table") {
			t.Fatalf("expected create table error, got %v", err)
		}
	})

	t.Run("migrate returns deterministic exec hook errors", func(t *testing.T) {
		s := newTestStore(t)
		seedDirtyObservationForMigrationTest(t, s)

		origExec := s.hooks.exec
		s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
			if strings.Contains(query, "UPDATE observations SET scope = 'project'") {
				return nil, errors.New("forced migrate update failure")
			}
			return origExec(db, query, args...)
		}

		err := s.migrate()
		if err == nil || !strings.Contains(err.Error(), "forced migrate update failure") {
			t.Fatalf("expected forced migrate failure, got %v", err)
		}
	})

	t.Run("migrate fails when creating missing triggers", func(t *testing.T) {
		s := newTestStore(t)

		if _, err := s.db.Exec(`
			DROP TRIGGER IF EXISTS obs_fts_insert;
			DROP TRIGGER IF EXISTS obs_fts_update;
			DROP TRIGGER IF EXISTS obs_fts_delete;
		`); err != nil {
			t.Fatalf("drop obs triggers: %v", err)
		}

		origExec := s.hooks.exec
		s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
			if strings.Contains(query, "CREATE TRIGGER obs_fts_insert") {
				return nil, errors.New("forced obs trigger failure")
			}
			return origExec(db, query, args...)
		}

		err := s.migrate()
		if err == nil || !strings.Contains(err.Error(), "forced obs trigger failure") {
			t.Fatalf("expected forced trigger failure, got %v", err)
		}
	})

	t.Run("legacy migrate surfaces begin and commit hook failures", func(t *testing.T) {
		prepareLegacyStore := func(t *testing.T) *Store {
			t.Helper()
			s := newTestStore(t)
			if _, err := s.db.Exec(`
				DROP TRIGGER IF EXISTS obs_fts_insert;
				DROP TRIGGER IF EXISTS obs_fts_update;
				DROP TRIGGER IF EXISTS obs_fts_delete;
				DROP TABLE IF EXISTS observations_fts;
				DROP TABLE observations;
				INSERT OR IGNORE INTO sessions (id, project, directory) VALUES ('s1', 'engram', '/tmp/engram');
				CREATE TABLE observations (
					id INT,
					session_id TEXT,
					type TEXT,
					title TEXT,
					content TEXT,
					tool_name TEXT,
					project TEXT,
					scope TEXT,
					topic_key TEXT,
					normalized_hash TEXT,
					revision_count INTEGER,
					duplicate_count INTEGER,
					last_seen_at TEXT,
					created_at TEXT,
					updated_at TEXT,
					deleted_at TEXT
				);
				INSERT INTO observations (id, session_id, type, title, content, project, created_at, updated_at)
				VALUES (1, 's1', 'bugfix', 'legacy', 'legacy row', 'engram', datetime('now'), datetime('now'));
			`); err != nil {
				t.Fatalf("prepare legacy table: %v", err)
			}
			return s
		}

		t.Run("begin tx", func(t *testing.T) {
			s := prepareLegacyStore(t)
			s.hooks.beginTx = func(_ *sql.DB) (*sql.Tx, error) {
				return nil, errors.New("forced begin failure")
			}

			err := s.migrateLegacyObservationsTable()
			if err == nil || !strings.Contains(err.Error(), "forced begin failure") {
				t.Fatalf("expected begin failure, got %v", err)
			}
		})

		t.Run("commit", func(t *testing.T) {
			s := prepareLegacyStore(t)
			s.hooks.commit = func(_ *sql.Tx) error {
				return errors.New("forced legacy commit failure")
			}

			err := s.migrateLegacyObservationsTable()
			if err == nil || !strings.Contains(err.Error(), "forced legacy commit failure") {
				t.Fatalf("expected commit failure, got %v", err)
			}
		})
	})
}

func TestImportExportSeamErrors(t *testing.T) {
	t.Run("export query hooks", func(t *testing.T) {
		s := newTestStore(t)

		origQueryIt := s.hooks.queryIt
		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "FROM sessions") {
				return nil, errors.New("forced sessions export query error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Export(); err == nil || !strings.Contains(err.Error(), "export sessions") {
			t.Fatalf("expected sessions export error, got %v", err)
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "FROM observations") {
				return nil, errors.New("forced observations export query error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Export(); err == nil || !strings.Contains(err.Error(), "export observations") {
			t.Fatalf("expected observations export error, got %v", err)
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "FROM user_prompts") {
				return nil, errors.New("forced prompts export query error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Export(); err == nil || !strings.Contains(err.Error(), "export prompts") {
			t.Fatalf("expected prompts export error, got %v", err)
		}
	})

	t.Run("import tx and exec hooks", func(t *testing.T) {
		s := newTestStore(t)

		s.hooks.beginTx = func(_ *sql.DB) (*sql.Tx, error) {
			return nil, errors.New("forced import begin failure")
		}
		if _, err := s.Import(&ExportData{}); err == nil || !strings.Contains(err.Error(), "begin tx") {
			t.Fatalf("expected begin tx error, got %v", err)
		}

		s.hooks = defaultStoreHooks()
		origExec := s.hooks.exec
		s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
			if strings.Contains(query, "INSERT OR IGNORE INTO sessions") {
				return nil, errors.New("forced import session insert failure")
			}
			return origExec(db, query, args...)
		}
		if _, err := s.Import(&ExportData{Sessions: []Session{{ID: "s-x", Project: "p", Directory: "/tmp", StartedAt: Now()}}}); err == nil || !strings.Contains(err.Error(), "import session") {
			t.Fatalf("expected session import error, got %v", err)
		}

		s.hooks = defaultStoreHooks()
		s.hooks.commit = func(_ *sql.Tx) error {
			return errors.New("forced import commit failure")
		}
		if _, err := s.Import(&ExportData{}); err == nil || !strings.Contains(err.Error(), "import: commit") {
			t.Fatalf("expected commit error, got %v", err)
		}
	})
}

func TestHookFallbacksAndAdditionalBranches(t *testing.T) {
	t.Run("hook fallbacks call default DB methods", func(t *testing.T) {
		s := newTestStore(t)
		s.hooks = storeHooks{}

		if _, err := s.execHook(s.db, "SELECT 1"); err != nil {
			t.Fatalf("exec hook fallback: %v", err)
		}
		rows, err := s.queryHook(s.db, "SELECT 1")
		if err != nil {
			t.Fatalf("query hook fallback: %v", err)
		}
		_ = rows.Close()

		iter, err := s.queryItHook(s.db, "SELECT 1")
		if err != nil {
			t.Fatalf("query iterator fallback: %v", err)
		}
		_ = iter.Close()

		tx, err := s.beginTxHook()
		if err != nil {
			t.Fatalf("begin tx hook fallback: %v", err)
		}
		if err := s.commitHook(tx); err != nil {
			t.Fatalf("commit hook fallback: %v", err)
		}

		s2 := newTestStore(t)
		rows2, err := s2.queryHook(s2.db, "SELECT 1")
		if err != nil {
			t.Fatalf("query hook default closure: %v", err)
		}
		_ = rows2.Close()

		s.hooks.query = func(db queryer, query string, args ...any) (*sql.Rows, error) {
			return nil, errors.New("forced query hook error")
		}
		s.hooks.queryIt = nil
		if _, err := s.queryItHook(s.db, "SELECT 1"); err == nil {
			t.Fatalf("expected queryItHook error through queryHook fallback")
		}
	})

	t.Run("sessions and observations filters with default limits", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-p", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatalf("create session proj-a: %v", err)
		}
		if err := s.CreateSession("s-q", "proj-b", "/tmp/proj-b"); err != nil {
			t.Fatalf("create session proj-b: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-p", Type: "note", Title: "a", Content: "a", Project: "proj-a", Scope: "project"}); err != nil {
			t.Fatalf("add observation proj-a: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-q", Type: "note", Title: "b", Content: "b", Project: "proj-b", Scope: "project"}); err != nil {
			t.Fatalf("add observation proj-b: %v", err)
		}

		recent, err := s.RecentSessions("proj-a", 0)
		if err != nil {
			t.Fatalf("recent sessions filtered: %v", err)
		}
		if len(recent) != 1 || recent[0].Project != "proj-a" {
			t.Fatalf("expected one proj-a recent session, got %+v", recent)
		}

		all, err := s.AllSessions("proj-b", -1)
		if err != nil {
			t.Fatalf("all sessions filtered: %v", err)
		}
		if len(all) != 1 || all[0].Project != "proj-b" {
			t.Fatalf("expected one proj-b session, got %+v", all)
		}

		obs, err := s.AllObservations("proj-a", "project", 0)
		if err != nil {
			t.Fatalf("all observations defaults: %v", err)
		}
		if len(obs) != 1 || obs[0].SessionID != "s-p" {
			t.Fatalf("expected one proj-a observation, got %+v", obs)
		}

		sessionObs, err := s.SessionObservations("s-p", 0)
		if err != nil {
			t.Fatalf("session observations default limit: %v", err)
		}
		if len(sessionObs) != 1 {
			t.Fatalf("expected one session observation, got %d", len(sessionObs))
		}

		recentObs, err := s.RecentObservations("proj-a", "project", 0)
		if err != nil {
			t.Fatalf("recent observations default limit: %v", err)
		}
		if len(recentObs) != 1 {
			t.Fatalf("expected one recent observation, got %d", len(recentObs))
		}

		recentPrompts, err := s.RecentPrompts("", 0)
		if err != nil {
			t.Fatalf("recent prompts default limit: %v", err)
		}
		if len(recentPrompts) != 0 {
			t.Fatalf("expected zero prompts, got %d", len(recentPrompts))
		}
	})

	t.Run("timeline includes before and after in chronological order", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-tl", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}

		firstID, err := s.AddObservation(AddObservationParams{SessionID: "s-tl", Type: "note", Title: "1", Content: "one", Project: "engram"})
		if err != nil {
			t.Fatalf("add first observation: %v", err)
		}
		middleID, err := s.AddObservation(AddObservationParams{SessionID: "s-tl", Type: "note", Title: "2", Content: "two", Project: "engram"})
		if err != nil {
			t.Fatalf("add middle observation: %v", err)
		}
		lastID, err := s.AddObservation(AddObservationParams{SessionID: "s-tl", Type: "note", Title: "3", Content: "three", Project: "engram"})
		if err != nil {
			t.Fatalf("add last observation: %v", err)
		}

		tl, err := s.Timeline(middleID, 5, 5)
		if err != nil {
			t.Fatalf("timeline middle: %v", err)
		}
		if len(tl.Before) != 1 || tl.Before[0].ID != firstID {
			t.Fatalf("expected first in before list, got %+v", tl.Before)
		}
		if len(tl.After) != 1 || tl.After[0].ID != lastID {
			t.Fatalf("expected last in after list, got %+v", tl.After)
		}
	})

	t.Run("format context returns specific query stage errors", func(t *testing.T) {
		t.Run("recent sessions error", func(t *testing.T) {
			s := newTestStore(t)
			_ = s.Close()
			if _, err := s.FormatContext("", ""); err == nil {
				t.Fatalf("expected format context to fail from recent sessions")
			}
		})

		t.Run("recent observations error", func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("s-ctx", "engram", "/tmp/engram"); err != nil {
				t.Fatalf("create session: %v", err)
			}
			if _, err := s.db.Exec("DROP TABLE observations"); err != nil {
				t.Fatalf("drop observations: %v", err)
			}
			if _, err := s.FormatContext("", ""); err == nil {
				t.Fatalf("expected format context to fail from recent observations")
			}
		})

		t.Run("recent prompts error", func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("s-ctx2", "engram", "/tmp/engram"); err != nil {
				t.Fatalf("create session: %v", err)
			}
			if _, err := s.db.Exec("DROP TABLE user_prompts"); err != nil {
				t.Fatalf("drop prompts: %v", err)
			}
			if _, err := s.FormatContext("", ""); err == nil {
				t.Fatalf("expected format context to fail from recent prompts")
			}
		})
	})
}

func TestSQLiteWriteRetryRetriesTransientLockErrors(t *testing.T) {
	oldBackoffs := sqliteWriteRetryBackoffs
	sqliteWriteRetryBackoffs = []time.Duration{0, 0, 0, 0, 0}
	t.Cleanup(func() { sqliteWriteRetryBackoffs = oldBackoffs })

	t.Run("begin lock is retried and succeeds", func(t *testing.T) {
		s := newTestStore(t)
		origBegin := s.hooks.beginTx
		attempts := 0
		s.hooks.beginTx = func(db *sql.DB) (*sql.Tx, error) {
			attempts++
			if attempts < 3 {
				return nil, errors.New("database is locked")
			}
			return origBegin(db)
		}

		if err := s.CreateSession("retry-session", "retry-project", "/tmp/retry-project"); err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if attempts != 3 {
			t.Fatalf("expected 3 begin attempts, got %d", attempts)
		}
	})

	t.Run("non lock error is not retried", func(t *testing.T) {
		s := newTestStore(t)
		attempts := 0
		s.hooks.beginTx = func(_ *sql.DB) (*sql.Tx, error) {
			attempts++
			return nil, errors.New("permanent begin failure")
		}

		err := s.CreateSession("no-retry-session", "retry-project", "/tmp/retry-project")
		if err == nil || !strings.Contains(err.Error(), "permanent begin failure") {
			t.Fatalf("expected permanent error, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("expected one attempt for permanent error, got %d", attempts)
		}
	})

	t.Run("lock errors remain bounded", func(t *testing.T) {
		s := newTestStore(t)
		attempts := 0
		s.hooks.beginTx = func(_ *sql.DB) (*sql.Tx, error) {
			attempts++
			return nil, errors.New("SQLITE_BUSY: database is locked")
		}

		err := s.CreateSession("bounded-session", "retry-project", "/tmp/retry-project")
		if err == nil || !isRetryableSQLiteLockError(err) {
			t.Fatalf("expected retryable lock error after exhaustion, got %v", err)
		}
		if attempts != len(sqliteWriteRetryBackoffs)+1 {
			t.Fatalf("expected bounded attempts=%d, got %d", len(sqliteWriteRetryBackoffs)+1, attempts)
		}
	})
}

func TestSQLiteWriteRetryPersistsAfterIndependentStoreReleasesLock(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour

	writer, err := New(cfg)
	if err != nil {
		t.Fatalf("open writer store: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	locker, err := New(cfg)
	if err != nil {
		t.Fatalf("open locker store: %v", err)
	}
	t.Cleanup(func() { _ = locker.Close() })

	if err := writer.CreateSession("retry-lock-session", "retry-lock-project", "/tmp/retry-lock-project"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := writer.DB().Exec("PRAGMA busy_timeout = 0"); err != nil {
		t.Fatalf("disable writer SQLite busy timeout: %v", err)
	}

	lockConn, err := locker.DB().Conn(context.Background())
	if err != nil {
		t.Fatalf("acquire locker connection: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	if _, err := lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("acquire SQLite write lock: %v", err)
	}
	locked := true
	t.Cleanup(func() {
		if locked {
			_, _ = lockConn.ExecContext(context.Background(), "ROLLBACK")
		}
	})

	const lockFailuresBeforeRelease = 5
	originalExec := writer.hooks.exec
	originalBeginTx := writer.hooks.beginTx
	lockFailures := 0
	var releaseErr error
	recordLockFailure := func(err error) {
		if isRetryableSQLiteLockError(err) {
			lockFailures++
			if lockFailures == lockFailuresBeforeRelease {
				_, releaseErr = lockConn.ExecContext(context.Background(), "COMMIT")
				locked = false
			}
		}
	}
	writer.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
		result, err := originalExec(db, query, args...)
		recordLockFailure(err)
		return result, err
	}
	writer.hooks.beginTx = func(db *sql.DB) (*sql.Tx, error) {
		tx, err := originalBeginTx(db)
		recordLockFailure(err)
		return tx, err
	}
	t.Cleanup(func() {
		writer.hooks.exec = originalExec
		writer.hooks.beginTx = originalBeginTx
	})

	id, err := writer.AddObservation(AddObservationParams{
		SessionID: "retry-lock-session",
		Project:   "retry-lock-project",
		Type:      "bugfix",
		Title:     "SQLite lock retry",
		Content:   "The retry completed after the lock was released.",
	})
	if releaseErr != nil {
		t.Fatalf("release SQLite write lock: %v", releaseErr)
	}
	if err != nil {
		t.Fatalf("add observation after lock release: %v", err)
	}
	if lockFailures != lockFailuresBeforeRelease {
		t.Fatalf("SQLite lock failures before success = %d, want %d", lockFailures, lockFailuresBeforeRelease)
	}

	var title string
	if err := writer.DB().QueryRow("SELECT title FROM observations WHERE id = ?", id).Scan(&title); err != nil {
		t.Fatalf("read persisted observation: %v", err)
	}
	if title != "SQLite lock retry" {
		t.Fatalf("persisted observation title = %q, want %q", title, "SQLite lock retry")
	}
}

func TestStoreUncoveredBranchesPushToHundred(t *testing.T) {
	t.Run("new open database hook error", func(t *testing.T) {
		orig := openDB
		t.Cleanup(func() { openDB = orig })
		openDB = func(_ string, _ *databaseGeneration) (*sql.DB, error) {
			return nil, errors.New("forced open error")
		}

		cfg := mustDefaultConfig(t)
		cfg.DataDir = t.TempDir()
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "open database") {
			t.Fatalf("expected open database error, got %v", err)
		}
	})

	t.Run("migrate forced failures for remaining exec branches", func(t *testing.T) {
		failCases := []string{
			"CREATE INDEX IF NOT EXISTS idx_obs_scope",
			"UPDATE observations SET topic_key = NULL",
			"UPDATE observations SET revision_count = 1",
			"UPDATE observations SET duplicate_count = 1",
			"UPDATE observations SET updated_at = created_at",
			"UPDATE user_prompts SET project = ''",
			"CREATE TRIGGER prompt_fts_insert",
		}
		for _, needle := range failCases {
			t.Run(needle, func(t *testing.T) {
				s := newTestStore(t)
				if strings.Contains(needle, "UPDATE observations") {
					seedDirtyObservationForMigrationTest(t, s)
				}
				if strings.Contains(needle, "CREATE TRIGGER prompt_fts_insert") {
					if _, err := s.db.Exec(`
						DROP TRIGGER IF EXISTS prompt_fts_insert;
						DROP TRIGGER IF EXISTS prompt_fts_update;
						DROP TRIGGER IF EXISTS prompt_fts_delete;
					`); err != nil {
						t.Fatalf("drop prompt triggers: %v", err)
					}
				}
				origExec := s.hooks.exec
				s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
					if strings.Contains(query, needle) {
						return nil, errors.New("forced migrate failure")
					}
					return origExec(db, query, args...)
				}
				if err := s.migrate(); err == nil {
					t.Fatalf("expected migrate error for %q", needle)
				}
			})
		}
	})

	t.Run("migrate addColumn and legacy-call propagation", func(t *testing.T) {
		t.Run("propagates addColumn error", func(t *testing.T) {
			s := newTestStore(t)
			origQueryIt := s.hooks.queryIt
			called := 0
			s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
				if strings.Contains(query, "PRAGMA table_info(observations)") {
					called++
					if called == 1 {
						return nil, errors.New("forced addColumn failure")
					}
				}
				return origQueryIt(db, query, args...)
			}
			if err := s.migrate(); err == nil {
				t.Fatalf("expected migrate to propagate addColumn failure")
			}
		})

		t.Run("propagates legacy migrate error", func(t *testing.T) {
			s := newTestStore(t)
			origQueryIt := s.hooks.queryIt
			called := 0
			legacyErr := errors.New("forced legacy call failure")
			s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
				if strings.Contains(query, "PRAGMA table_info(observations)") {
					called++
					// The first read covers the additive batch; the second
					// belongs to migrateLegacyObservationsTable.
					if called == 2 {
						return nil, legacyErr
					}
				}
				return origQueryIt(db, query, args...)
			}
			if err := s.migrate(); !errors.Is(err, legacyErr) || called != 2 {
				t.Fatalf("legacy failure: err=%v reads=%d, want %v after 2 reads", err, called, legacyErr)
			}
		})
	})

	t.Run("add observation, prompt, update forced errors", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-e", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}

		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-e", Type: "note", Title: "top", Content: "x", Project: "engram", TopicKey: "x"}); err != nil {
			t.Fatalf("seed topic observation: %v", err)
		}
		origExec := s.hooks.exec
		s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
			if strings.Contains(query, "SET session_id = ?") {
				return nil, errors.New("forced topic update error")
			}
			return origExec(db, query, args...)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-e", Type: "note", Title: "top", Content: "x", Project: "engram", TopicKey: "x"}); err == nil {
			t.Fatalf("expected topic upsert exec error")
		}

		s.hooks = defaultStoreHooks()
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-e", Type: "note", Title: "dup", Content: "dup content", Project: "engram"}); err != nil {
			t.Fatalf("seed dedupe observation: %v", err)
		}
		origExec = s.hooks.exec
		s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
			if strings.Contains(query, "SET duplicate_count = duplicate_count + 1") {
				return nil, errors.New("forced dedupe update error")
			}
			return origExec(db, query, args...)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-e", Type: "note", Title: "dup", Content: "dup content", Project: "engram"}); err == nil {
			t.Fatalf("expected dedupe exec error")
		}

		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-e", Type: "note", Title: "x", Content: "y", Project: "engram", TopicKey: "t"}); err == nil {
			t.Fatalf("expected topic query error on closed db")
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-e", Type: "note", Title: "x", Content: "y", Project: "engram"}); err == nil {
			t.Fatalf("expected dedupe query error on closed db")
		}
		if _, err := s.AddPrompt(AddPromptParams{SessionID: "s-e", Content: "x"}); err == nil {
			t.Fatalf("expected add prompt error on closed db")
		}
	})

	t.Run("update observation remaining branches", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-u", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		id, err := s.AddObservation(AddObservationParams{SessionID: "s-u", Type: "old", Title: "t", Content: "c", Project: "engram", TopicKey: "topic/key"})
		if err != nil {
			t.Fatalf("seed observation: %v", err)
		}

		if _, err := s.UpdateObservation(999999, UpdateObservationParams{}); err == nil {
			t.Fatalf("expected update missing observation error")
		}

		newType := "new-type"
		longContent := strings.Repeat("z", s.cfg.MaxObservationLength+50)
		if _, err := s.UpdateObservation(id, UpdateObservationParams{Type: &newType, Content: &longContent}); err != nil {
			t.Fatalf("update with type+truncation: %v", err)
		}

		origExec := s.hooks.exec
		s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
			if strings.Contains(query, "UPDATE observations") {
				return nil, errors.New("forced update exec error")
			}
			return origExec(db, query, args...)
		}
		if _, err := s.UpdateObservation(id, UpdateObservationParams{}); err == nil {
			t.Fatalf("expected update exec error")
		}
	})

	t.Run("query iterator scan and rows.Err branches", func(t *testing.T) {
		s := newTestStore(t)
		origQueryIt := s.hooks.queryIt
		origQueryItContext := s.hooks.queryItContext

		setScanErr := func(match string) {
			s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
				if strings.Contains(query, match) {
					return &fakeRows{next: []bool{true, false}, scanErr: errors.New("forced scan error")}, nil
				}
				return origQueryIt(db, query, args...)
			}
			s.hooks.queryItContext = func(ctx context.Context, db *sql.DB, query string, args ...any) (rowScanner, error) {
				if strings.Contains(query, match) {
					return &fakeRows{next: []bool{true, false}, scanErr: errors.New("forced scan error")}, nil
				}
				return origQueryItContext(ctx, db, query, args...)
			}
		}

		setRowsErr := func(match string) {
			s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
				if strings.Contains(query, match) {
					return &fakeRows{next: []bool{false}, err: errors.New("forced rows err")}, nil
				}
				return origQueryIt(db, query, args...)
			}
			s.hooks.queryItContext = func(ctx context.Context, db *sql.DB, query string, args ...any) (rowScanner, error) {
				if strings.Contains(query, match) {
					return &fakeRows{next: []bool{false}, err: errors.New("forced rows err")}, nil
				}
				return origQueryItContext(ctx, db, query, args...)
			}
		}

		if err := s.CreateSession("s-iter", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-iter", Type: "note", Title: "one", Content: "one", Project: "engram"}); err != nil {
			t.Fatalf("add observation: %v", err)
		}
		if _, err := s.AddPrompt(AddPromptParams{SessionID: "s-iter", Content: "prompt", Project: "engram"}); err != nil {
			t.Fatalf("add prompt: %v", err)
		}

		setScanErr("FROM sessions s")
		if _, err := s.RecentSessions("", 10); err == nil {
			t.Fatalf("expected recent sessions scan error")
		}

		setScanErr("FROM sessions s")
		if _, err := s.AllSessions("", 10); err == nil {
			t.Fatalf("expected all sessions scan error")
		}

		setScanErr("FROM user_prompts")
		if _, err := s.RecentPrompts("", 10); err == nil {
			t.Fatalf("expected recent prompts scan error")
		}

		setScanErr("FROM prompts_fts")
		if _, err := s.SearchPrompts("prompt", "", 10); err == nil {
			t.Fatalf("expected search prompts scan error")
		}

		setScanErr("FROM observations_fts")
		if _, err := s.Search("one", SearchOptions{}); err == nil {
			t.Fatalf("expected search scan error")
		}

		setRowsErr("FROM observations_fts")
		if _, err := s.Search("one", SearchOptions{}); err == nil {
			t.Fatalf("expected search rows err")
		}

		setScanErr("SELECT id, ifnull(project, ''), directory")
		if _, err := s.Export(); err == nil {
			t.Fatalf("expected export sessions scan error")
		}

		setRowsErr("SELECT id, ifnull(project, ''), directory")
		if _, err := s.Export(); err == nil {
			t.Fatalf("expected export sessions rows err")
		}

		setScanErr("FROM observations ORDER BY id")
		if _, err := s.Export(); err == nil {
			t.Fatalf("expected export observations scan error")
		}

		setRowsErr("FROM observations ORDER BY id")
		if _, err := s.Export(); err == nil {
			t.Fatalf("expected export observations rows err")
		}

		setScanErr("FROM user_prompts ORDER BY id")
		if _, err := s.Export(); err == nil {
			t.Fatalf("expected export prompts scan error")
		}

		setRowsErr("FROM user_prompts ORDER BY id")
		if _, err := s.Export(); err == nil {
			t.Fatalf("expected export prompts rows err")
		}

		setScanErr("FROM sync_chunks")
		if _, err := s.GetSyncedChunks(); err == nil {
			t.Fatalf("expected synced chunks scan error")
		}

		setRowsErr("PRAGMA table_info(extra_table)")
		if _, err := s.db.Exec(`CREATE TABLE extra_table (id INTEGER)`); err != nil {
			t.Fatalf("create extra table: %v", err)
		}
		if err := s.addColumnIfNotExists("extra_table", "n", "TEXT"); err == nil {
			t.Fatalf("expected add column rows err")
		}

		setScanErr("PRAGMA table_info(extra_table)")
		if err := s.addColumnIfNotExists("extra_table", "n2", "TEXT"); err == nil {
			t.Fatalf("expected add column scan error")
		}

		setRowsErr("PRAGMA table_info(observations)")
		if err := s.migrateLegacyObservationsTable(); err == nil {
			t.Fatalf("expected legacy migrate pragma rows err")
		}

		setScanErr("PRAGMA table_info(observations)")
		if err := s.migrateLegacyObservationsTable(); err == nil {
			t.Fatalf("expected legacy migrate pragma scan error")
		}

		s.hooks.queryIt = origQueryIt
	})

	t.Run("migration helpers close rows on scan errors", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.db.Exec(`CREATE TABLE extra_table (id INTEGER)`); err != nil {
			t.Fatalf("create extra table: %v", err)
		}

		cases := []struct {
			name        string
			queryNeedle string
			run         func() error
		}{
			{
				name:        "add column",
				queryNeedle: "PRAGMA table_info(extra_table)",
				run:         func() error { return s.addColumnIfNotExists("extra_table", "n3", "TEXT") },
			},
			{
				name:        "sync chunks migration",
				queryNeedle: "PRAGMA table_info(sync_chunks)",
				run:         s.migrateSyncChunksTable,
			},
			{
				name:        "legacy observations migration",
				queryNeedle: "PRAGMA table_info(observations)",
				run:         s.migrateLegacyObservationsTable,
			},
		}

		origQueryIt := s.hooks.queryIt
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				forcedRows := &fakeRows{next: []bool{true}, scanErr: errors.New("forced migration scan error")}
				s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
					if strings.Contains(query, tc.queryNeedle) {
						return forcedRows, nil
					}
					return origQueryIt(db, query, args...)
				}

				if err := tc.run(); err == nil {
					t.Fatalf("expected scan error")
				}
				if !forcedRows.closed {
					t.Fatalf("expected rows to be closed after scan error")
				}
			})
		}
		s.hooks.queryIt = origQueryIt
	})

	t.Run("timeline and search type filter branches", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-t2", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		first, _ := s.AddObservation(AddObservationParams{SessionID: "s-t2", Type: "decision", Title: "a", Content: "a", Project: "engram"})
		_, _ = s.AddObservation(AddObservationParams{SessionID: "s-t2", Type: "decision", Title: "aa", Content: "aa", Project: "engram"})
		focus, _ := s.AddObservation(AddObservationParams{SessionID: "s-t2", Type: "decision", Title: "b", Content: "b", Project: "engram"})
		_, _ = s.AddObservation(AddObservationParams{SessionID: "s-t2", Type: "decision", Title: "c", Content: "c", Project: "engram"})

		if _, err := s.Search("b", SearchOptions{Type: "decision", Project: "engram", Scope: "project", Limit: 5}); err != nil {
			t.Fatalf("search with type filter: %v", err)
		}

		origQueryIt := s.hooks.queryIt
		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "id < ?") {
				return nil, errors.New("forced before query error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Timeline(focus, 2, 2); err == nil {
			t.Fatalf("expected timeline before query error")
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "id < ?") {
				return &fakeRows{next: []bool{true, false}, scanErr: errors.New("forced before scan error")}, nil
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Timeline(focus, 2, 2); err == nil {
			t.Fatalf("expected timeline before scan error")
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "id < ?") {
				return &fakeRows{next: []bool{false}, err: errors.New("forced before rows err")}, nil
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Timeline(focus, 2, 2); err == nil {
			t.Fatalf("expected timeline before rows err")
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "id > ?") {
				return nil, errors.New("forced after query error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Timeline(focus, 2, 2); err == nil {
			t.Fatalf("expected timeline after query error")
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "id > ?") {
				return &fakeRows{next: []bool{true, false}, scanErr: errors.New("forced after scan error")}, nil
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Timeline(focus, 2, 2); err == nil {
			t.Fatalf("expected timeline after scan error")
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "id > ?") {
				return &fakeRows{next: []bool{false}, err: errors.New("forced after rows err")}, nil
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Timeline(focus, 2, 2); err == nil {
			t.Fatalf("expected timeline after rows err")
		}

		s.hooks.queryIt = origQueryIt
		tl, err := s.Timeline(first, 5, 5)
		if err != nil {
			t.Fatalf("timeline reverse branch run: %v", err)
		}
		if len(tl.After) == 0 {
			t.Fatalf("expected timeline after entries")
		}
	})

	t.Run("format context and stats remaining branches", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-c", "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-c", Type: "note", Title: "n", Content: "n", Project: "engram"}); err != nil {
			t.Fatalf("add obs: %v", err)
		}

		origQueryIt := s.hooks.queryIt
		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "FROM observations o") && strings.Contains(query, "WHERE o.deleted_at IS NULL") {
				return nil, errors.New("forced recent observations error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.FormatContext("engram", "project"); err == nil {
			t.Fatalf("expected format context observations error")
		}

		s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
			if strings.Contains(query, "GROUP BY project") {
				return nil, errors.New("forced stats query error")
			}
			return origQueryIt(db, query, args...)
		}
		if _, err := s.Stats(); err == nil {
			t.Fatal("stats must propagate project query errors")
		}

		if err := s.EndSession("s-c", "has summary"); err != nil {
			t.Fatalf("end session: %v", err)
		}
		s.hooks.queryIt = origQueryIt
		ctx, err := s.FormatContext("engram", "project")
		if err != nil {
			t.Fatalf("format context with summary: %v", err)
		}
		if !strings.Contains(ctx, "has summary") {
			t.Fatalf("expected session summary included in context")
		}
	})

	t.Run("helper query errors and legacy migration late-stage failures", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := s.GetSyncedChunks(); err == nil {
			t.Fatalf("expected synced chunks query error")
		}
		if _, err := s.queryObservations("SELECT id FROM observations"); err == nil {
			t.Fatalf("expected queryObservations query error")
		}
		if err := s.addColumnIfNotExists("observations", "x", "TEXT"); err == nil {
			t.Fatalf("expected addColumn query error")
		}
		if err := s.migrateLegacyObservationsTable(); err == nil {
			t.Fatalf("expected legacy migrate query error")
		}

		s2 := newTestStore(t)
		if _, err := s2.db.Exec(`
			DROP TRIGGER IF EXISTS obs_fts_insert;
			DROP TRIGGER IF EXISTS obs_fts_update;
			DROP TRIGGER IF EXISTS obs_fts_delete;
			DROP TABLE IF EXISTS observations_fts;
			DROP TABLE observations;
			INSERT OR IGNORE INTO sessions (id, project, directory) VALUES ('s1', 'engram', '/tmp/engram');
			CREATE TABLE observations (
				id INT,
				session_id TEXT,
				type TEXT,
				title TEXT,
				content TEXT,
				tool_name TEXT,
				project TEXT,
				scope TEXT,
				topic_key TEXT,
				normalized_hash TEXT,
				revision_count INTEGER,
				duplicate_count INTEGER,
				last_seen_at TEXT,
				created_at TEXT,
				updated_at TEXT,
				deleted_at TEXT
			);
			INSERT INTO observations (id, session_id, type, title, content, project, created_at, updated_at)
			VALUES (1, 's1', 'bugfix', 'legacy', 'legacy row', 'engram', datetime('now'), datetime('now'));
		`); err != nil {
			t.Fatalf("prepare legacy table: %v", err)
		}

		lateFail := []string{"INSERT INTO observations_migrated", "DROP TABLE observations", "RENAME TO observations", "CREATE VIRTUAL TABLE observations_fts"}
		for _, needle := range lateFail {
			t.Run(needle, func(t *testing.T) {
				s3 := newTestStore(t)
				if _, err := s3.db.Exec(`
					DROP TRIGGER IF EXISTS obs_fts_insert;
					DROP TRIGGER IF EXISTS obs_fts_update;
					DROP TRIGGER IF EXISTS obs_fts_delete;
					DROP TABLE IF EXISTS observations_fts;
					DROP TABLE observations;
					INSERT OR IGNORE INTO sessions (id, project, directory) VALUES ('s1', 'engram', '/tmp/engram');
					CREATE TABLE observations (
						id INT,
						session_id TEXT,
						type TEXT,
						title TEXT,
						content TEXT,
						tool_name TEXT,
						project TEXT,
						scope TEXT,
						topic_key TEXT,
						normalized_hash TEXT,
						revision_count INTEGER,
						duplicate_count INTEGER,
						last_seen_at TEXT,
						created_at TEXT,
						updated_at TEXT,
						deleted_at TEXT
					);
					INSERT INTO observations (id, session_id, type, title, content, project, created_at, updated_at)
					VALUES (1, 's1', 'bugfix', 'legacy', 'legacy row', 'engram', datetime('now'), datetime('now'));
				`); err != nil {
					t.Fatalf("prepare legacy schema: %v", err)
				}

				origExec := s3.hooks.exec
				s3.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
					if strings.Contains(query, needle) {
						return nil, errors.New("forced legacy late failure")
					}
					return origExec(db, query, args...)
				}
				if err := s3.migrateLegacyObservationsTable(); err == nil {
					t.Fatalf("expected legacy migrate error for %q", needle)
				}
			})
		}
	})
}

// ─── Issue #25: Session collision regression tests ──────────────────────────

func TestCreateSessionRejectsEmptyProjectWithoutPartialState(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-upsert", "", ""); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("empty-project create error = %v, want ErrProjectRequired", err)
	}
	if _, err := s.GetSession("sess-upsert"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty-project create left session state: %v", err)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&mutations); err != nil || mutations != 0 {
		t.Fatalf("empty-project create mutations = %d, err=%v, want 0", mutations, err)
	}

	// A later valid request remains an ordinary normalized create.
	if err := s.CreateSession("sess-upsert", "projectA", "/tmp/a"); err != nil {
		t.Fatalf("valid create session: %v", err)
	}

	sess, err := s.GetSession("sess-upsert")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.Project != "projecta" {
		t.Fatalf("expected project=projecta after upsert (normalized), got %q", sess.Project)
	}
	if sess.Directory != "/tmp/a" {
		t.Fatalf("expected directory=/tmp/a after upsert, got %q", sess.Directory)
	}
}

func TestCreateSessionRejectsBlankIDWithoutPersistence(t *testing.T) {
	for _, id := range []string{"", " \t\n "} {
		t.Run(fmt.Sprintf("%q", id), func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession(id, "engram", "/tmp/engram"); err == nil || !strings.Contains(err.Error(), "session id is required") {
				t.Fatalf("CreateSession error = %v, want required-id error", err)
			}
			var sessions, mutations int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
				t.Fatalf("count sessions: %v", err)
			}
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&mutations); err != nil {
				t.Fatalf("count mutations: %v", err)
			}
			if sessions != 0 || mutations != 0 {
				t.Fatalf("blank ID persisted sessions=%d mutations=%d", sessions, mutations)
			}
		})
	}
}

func TestSessionIdentityPreservesNonblankWhitespace(t *testing.T) {
	const id = " session with surrounding whitespace "

	t.Run("creation and journal", func(t *testing.T) {
		s := newTestStore(t)
		enrollTestProject(t, s, "engram")
		if err := s.CreateSession(id, "engram", "/tmp/engram"); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		session, err := s.GetSession(id)
		if err != nil || session.ID != id {
			t.Fatalf("GetSession = %+v, %v; want exact ID %q", session, err, id)
		}
		var entityKey, raw string
		if err := s.db.QueryRow(`SELECT entity_key, payload FROM sync_mutations WHERE entity = ?`, SyncEntitySession).Scan(&entityKey, &raw); err != nil {
			t.Fatalf("load session mutation: %v", err)
		}
		var payload syncSessionPayload
		if err := decodeSyncPayload([]byte(raw), &payload); err != nil {
			t.Fatalf("decode mutation: %v", err)
		}
		if entityKey != id || payload.ID != id {
			t.Fatalf("journal identity key=%q payload=%q, want %q", entityKey, payload.ID, id)
		}
	})

	t.Run("import", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.Import(&ExportData{Sessions: []Session{{ID: id, Project: "engram", Directory: "/tmp/engram"}}}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		session, err := s.GetSession(id)
		if err != nil || session.ID != id {
			t.Fatalf("GetSession = %+v, %v; want exact ID %q", session, err, id)
		}
	})

	t.Run("pulled mutation", func(t *testing.T) {
		s := newTestStore(t)
		payload := fmt.Sprintf(`{"id":%q,"project":"engram","directory":"/tmp/engram"}`, id)
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 1, Entity: SyncEntitySession, EntityKey: id, Op: SyncOpUpsert, Payload: payload}); err != nil {
			t.Fatalf("ApplyPulledMutation: %v", err)
		}
		session, err := s.GetSession(id)
		if err != nil || session.ID != id {
			t.Fatalf("GetSession = %+v, %v; want exact ID %q", session, err, id)
		}
	})
}

func TestCreateSessionMutationUsesPersistedCanonicalData(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if err := s.CreateSession("canonical-session", "engram", "/canonical"); err != nil {
		t.Fatalf("initial CreateSession: %v", err)
	}
	if err := s.CreateSession("canonical-session", "ENGRAM", "/stale"); err != nil {
		t.Fatalf("idempotent CreateSession: %v", err)
	}
	var raw string
	if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ? ORDER BY seq DESC LIMIT 1`, SyncEntitySession, "canonical-session").Scan(&raw); err != nil {
		t.Fatalf("load mutation: %v", err)
	}
	var payload syncSessionPayload
	if err := decodeSyncPayload([]byte(raw), &payload); err != nil {
		t.Fatalf("decode mutation: %v", err)
	}
	if payload.Project != "engram" || payload.Directory != "/canonical" {
		t.Fatalf("mutation payload = %+v, want persisted canonical session", payload)
	}
}

func TestLocalSessionUpsertsCoalescePendingState(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "alpha")
	enrollTestProject(t, s, "beta")

	if err := s.CreateSession("session-a", "alpha", "/alpha"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.StartSession("session-a", "alpha", "/ignored"); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := s.EndSession("session-a", "first completion"); err != nil {
		t.Fatalf("end session: %v", err)
	}

	var pending int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ? AND source = ? AND acked_at IS NULL`, SyncEntitySession, "session-a", SyncOpUpsert, SyncSourceLocal).Scan(&pending); err != nil {
		t.Fatalf("count pending session upserts: %v", err)
	}
	if pending != 1 {
		t.Fatalf("pending session upserts = %d, want 1", pending)
	}
	if _, err := s.DB().Exec(`UPDATE sync_mutations SET acked_at = datetime('now') WHERE entity = ? AND entity_key = ? AND op = ? AND source = ?`, SyncEntitySession, "session-a", SyncOpUpsert, SyncSourceLocal); err != nil {
		t.Fatalf("acknowledge session history: %v", err)
	}

	if err := s.CreateSession("session-a", "alpha", "/alpha"); err != nil {
		t.Fatalf("refresh ended session: %v", err)
	}
	if err := s.DeleteSession("session-a"); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if err := s.CreateSession("session-a", "alpha", "/replacement"); err != nil {
		t.Fatalf("recreate session: %v", err)
	}
	if err := s.CreateSession("session-b", "alpha", "/other"); err != nil {
		t.Fatalf("create unrelated session: %v", err)
	}
	if err := s.CreateSession("session-c", "beta", "/beta"); err != nil {
		t.Fatalf("create other-project session: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntitySession, "session-a", SyncOpUpsert, `{"id":"session-a","project":"alpha","directory":"/remote"}`, SyncSourceRemote, "alpha"); err != nil {
		t.Fatalf("seed remote upsert: %v", err)
	}

	rows, err := s.DB().Query(`SELECT seq, entity_key, op, source, acked_at FROM sync_mutations WHERE entity = ? ORDER BY seq`, SyncEntitySession)
	if err != nil {
		t.Fatalf("list session mutations: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close session mutation rows: %v", err)
		}
	}()
	var localUpsertSeq, deleteSeq int64
	seen := map[string]int{}
	for rows.Next() {
		var seq int64
		var entityKey, op, source string
		var ackedAt sql.NullString
		if err := rows.Scan(&seq, &entityKey, &op, &source, &ackedAt); err != nil {
			t.Fatalf("scan session mutation: %v", err)
		}
		seen[entityKey+":"+op+":"+source]++
		if entityKey == "session-a" && op == SyncOpUpsert && source == SyncSourceLocal && !ackedAt.Valid {
			localUpsertSeq = seq
		}
		if entityKey == "session-a" && op == SyncOpDelete && source == SyncSourceLocal {
			deleteSeq = seq
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate session mutations: %v", err)
	}
	if localUpsertSeq == 0 || deleteSeq == 0 || deleteSeq >= localUpsertSeq {
		t.Fatalf("delete seq=%d and replacement upsert seq=%d, want delete before upsert", deleteSeq, localUpsertSeq)
	}
	if seen["session-a:upsert:local"] != 2 || seen["session-a:delete:local"] != 1 || seen["session-a:upsert:remote"] != 1 || seen["session-b:upsert:local"] != 1 || seen["session-c:upsert:local"] != 1 {
		t.Fatalf("session mutation coverage = %#v", seen)
	}
}

func TestPartialLocalSessionWaitsForDirectoryBeforeJournal(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("partial-session", "engram", " \t "); err != nil {
		t.Fatalf("create partial session: %v", err)
	}
	partial, err := s.GetSession("partial-session")
	if err != nil || strings.TrimSpace(partial.Directory) != "" {
		t.Fatalf("partial session = %+v, %v; want persisted blank directory", partial, err)
	}
	enrollTestProject(t, s, "engram")
	var mutations int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "partial-session").Scan(&mutations); err != nil {
		t.Fatalf("count partial mutations: %v", err)
	}
	if mutations != 0 {
		t.Fatalf("partial session mutations = %d, want 0", mutations)
	}

	if err := s.CreateSession("partial-session", "engram", "/ready"); err != nil {
		t.Fatalf("complete partial session: %v", err)
	}
	if err := s.StartSession("partial-session", "engram", "/ignored"); err != nil {
		t.Fatalf("refresh completed session: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ? AND source = ? AND acked_at IS NULL`, SyncEntitySession, "partial-session", SyncOpUpsert, SyncSourceLocal).Scan(&mutations); err != nil {
		t.Fatalf("count completed mutations: %v", err)
	}
	if mutations != 1 {
		t.Fatalf("completed session mutations = %d, want 1", mutations)
	}
	var payload syncSessionPayload
	var raw string
	if err := s.DB().QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ? AND source = ?`, SyncEntitySession, "partial-session", SyncSourceLocal).Scan(&raw); err != nil {
		t.Fatalf("load completed payload: %v", err)
	}
	if err := decodeSyncPayload([]byte(raw), &payload); err != nil || payload.Directory != "/ready" {
		t.Fatalf("completed payload = %+v, %v; want /ready", payload, err)
	}
}

func TestStartSessionCreatesAndIdempotentlyStartsActiveSession(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")

	if err := s.StartSession("strict-active", "engram", "/original"); err != nil {
		t.Fatalf("initial StartSession: %v", err)
	}
	if err := s.StartSession("strict-active", "other", "/replacement"); err != nil {
		t.Fatalf("idempotent StartSession: %v", err)
	}

	session, err := s.GetSession("strict-active")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if session.Project != "engram" || session.Directory != "/original" || session.EndedAt != nil {
		t.Fatalf("active session = %+v, want original active session", session)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "strict-active").Scan(&mutations); err != nil {
		t.Fatalf("count session mutations: %v", err)
	}
	if mutations != 1 {
		t.Fatalf("session mutations = %d, want one newest pending upsert", mutations)
	}
}

func TestStartSessionAdoptsLegacyUnownedProject(t *testing.T) {
	type legacySession struct{ id, project string }
	s := newTestStoreWithNullableLegacySessions(t,
		legacySession{"null-start-session", "<NULL>"},
		legacySession{"empty-start-session", ""},
		legacySession{"blank-start-session", " \t"},
	)

	for _, sessionID := range []string{"null-start-session", "empty-start-session", "blank-start-session"} {
		t.Run(sessionID, func(t *testing.T) {
			if err := s.StartSession(sessionID, "target", "/tmp/target"); err != nil {
				t.Fatalf("StartSession: %v", err)
			}
			session, err := s.GetSession(sessionID)
			if err != nil {
				t.Fatalf("get adopted session: %v", err)
			}
			if session.Project != "target" || session.OwnershipMode != SessionOwnershipShared {
				t.Fatalf("session = %#v, want project target and shared mode", session)
			}
		})
	}
}

func TestStartSessionRejectsEndedSessionWithoutMutation(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("strict-ended", "engram", "/original"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.EndSession("strict-ended", "completed"); err != nil {
		t.Fatalf("end session: %v", err)
	}
	before, err := s.GetSession("strict-ended")
	if err != nil {
		t.Fatalf("get ended session: %v", err)
	}
	var mutationsBefore int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "strict-ended").Scan(&mutationsBefore); err != nil {
		t.Fatalf("count session mutations before refusal: %v", err)
	}

	if err := s.StartSession("strict-ended", "other", "/replacement"); !errors.Is(err, ErrSessionAlreadyEnded) {
		t.Fatalf("StartSession error = %v, want ErrSessionAlreadyEnded", err)
	}

	after, err := s.GetSession("strict-ended")
	if err != nil {
		t.Fatalf("get ended session after refusal: %v", err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("ended session changed: before=%+v after=%+v", before, after)
	}
	var mutationsAfter int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "strict-ended").Scan(&mutationsAfter); err != nil {
		t.Fatalf("count session mutations after refusal: %v", err)
	}
	if mutationsAfter != mutationsBefore {
		t.Fatalf("session mutations changed from %d to %d after refusal", mutationsBefore, mutationsAfter)
	}
}

func TestImportRejectsBlankSessionIDAtomically(t *testing.T) {
	s := newTestStore(t)
	data := &ExportData{Sessions: []Session{
		{ID: "valid-import", Project: "engram", Directory: "/tmp/engram"},
		{ID: " \t", Project: "engram", Directory: "/tmp/engram"},
	}}
	if _, err := s.Import(data); err == nil || !strings.Contains(err.Error(), "session id is required") {
		t.Fatalf("Import error = %v, want required-id error", err)
	}
	var sessions int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessions != 0 {
		t.Fatalf("import partially persisted %d sessions", sessions)
	}
}

func TestEndSessionRejectsRawBlankIDWithoutMutation(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory, summary) VALUES ('', 'engram', '/tmp', 'before')`); err != nil {
		t.Fatalf("seed corrupt session: %v", err)
	}
	if err := s.EndSession("", "after"); !errors.Is(err, ErrSessionIDRequired) {
		t.Fatalf("EndSession error = %v, want ErrSessionIDRequired", err)
	}
	var endedAt, summary sql.NullString
	if err := s.DB().QueryRow(`SELECT ended_at, summary FROM sessions WHERE id = ''`).Scan(&endedAt, &summary); err != nil || endedAt.Valid || !summary.Valid || summary.String != "before" {
		t.Fatalf("corrupt session ended_at=%+v summary=%+v err=%v", endedAt, summary, err)
	}
	var mutations int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND `+sqlSessionIDBlank("entity_key"), SyncEntitySession, sqlWhitespaceTrimSet).Scan(&mutations); err != nil || mutations != 0 {
		t.Fatalf("blank session mutations=%d, err=%v", mutations, err)
	}
}

func TestDeleteSessionRejectsRawBlankIDsWithoutMutation(t *testing.T) {
	for _, tc := range []struct {
		name, id, project string
		enrolled          bool
	}{
		{name: "unenrolled empty", id: "", project: "local"},
		{name: "enrolled whitespace", id: " \t", project: "synced", enrolled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, '/tmp'); INSERT INTO sync_enrolled_projects (project) SELECT ? WHERE ?`, tc.id, tc.project, tc.project, tc.enrolled); err != nil {
				t.Fatalf("seed corrupt session: %v", err)
			}
			if err := s.DeleteSession(tc.id); !errors.Is(err, ErrSessionIDRequired) {
				t.Fatalf("DeleteSession error = %v, want ErrSessionIDRequired", err)
			}
			var sessions, mutations int
			if err := s.DB().QueryRow(`SELECT count(*) FROM sessions WHERE id = ?`, tc.id).Scan(&sessions); err != nil {
				t.Fatalf("count corrupt session: %v", err)
			}
			if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND `+sqlSessionIDBlank("entity_key"), SyncEntitySession, sqlWhitespaceTrimSet).Scan(&mutations); err != nil || sessions != 1 || mutations != 0 {
				t.Fatalf("sessions=%d blank mutations=%d err=%v", sessions, mutations, err)
			}
		})
	}
}

func TestEnqueueSessionMutationRejectsBlankKeyAndRollsBack(t *testing.T) {
	s := newTestStore(t)
	err := s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('prior-write', 'engram', '/tmp')`); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntitySession, "", SyncOpUpsert, syncSessionPayload{})
	})
	if !errors.Is(err, ErrSessionIDRequired) {
		t.Fatalf("enqueue error = %v, want ErrSessionIDRequired", err)
	}
	var sessions, mutations int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sessions WHERE id = 'prior-write'`).Scan(&sessions); err != nil {
		t.Fatalf("count preceding write: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND `+sqlSessionIDBlank("entity_key"), SyncEntitySession, sqlWhitespaceTrimSet).Scan(&mutations); err != nil || sessions != 0 || mutations != 0 {
		t.Fatalf("sessions=%d blank mutations=%d err=%v", sessions, mutations, err)
	}
}

func TestInboundSessionDirectoryAdmissionRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      string
		payload string
	}{
		// A blank string or omitted directory is admitted as an inert partial
		// session; see TestCloudPulledMutationAcceptsBlankOrMissingDirectory.
		{name: "pulled mutation with null directory", id: "null-directory", payload: `{"id":"null-directory","project":"engram","directory":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{
				Seq: 1, Entity: SyncEntitySession, EntityKey: tc.id, Op: SyncOpUpsert,
				Payload: tc.payload,
			})
			if !errors.Is(err, ErrPulledSessionDirectoryInvalid) {
				t.Fatalf("ApplyPulledMutation error = %v, want ErrPulledSessionDirectoryInvalid", err)
			}
			if _, err := s.GetSession(tc.id); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("invalid pulled session persisted: %v", err)
			}
		})
	}
}

func TestApplyPulledSessionMutationSkipsInvalidIdentityWithEvidence(t *testing.T) {
	tests := []struct {
		name    string
		entity  string
		payload string
	}{
		{name: "both IDs empty", entity: " ", payload: `{"id":"","project":"engram","directory":"/remote"}`},
		{name: "empty entity key", entity: " ", payload: `{"id":"remote","project":"engram","directory":"/remote"}`},
		{name: "mismatched identity", entity: "other", payload: `{"id":"remote","project":"engram","directory":"/remote"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			mutation := SyncMutation{Seq: 1, Entity: SyncEntitySession, EntityKey: tc.entity, Op: SyncOpUpsert, Payload: tc.payload}
			if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
				t.Fatalf("ApplyPulledMutation: %v", err)
			}
			var sessions int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
				t.Fatalf("count sessions: %v", err)
			}
			if sessions != 0 {
				t.Fatalf("invalid mutation persisted %d sessions", sessions)
			}
			rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead"})
			if err != nil || len(rows) != 1 || rows[0].PayloadRaw != tc.payload || rows[0].TargetKey != DefaultSyncTargetKey || rows[0].ReasonCode != SyncSessionIdentityInvalidReasonCode || rows[0].RemoteSeq != 1 || rows[0].EntityKey != tc.entity || rows[0].Op != SyncOpUpsert {
				t.Fatalf("dead evidence=%+v, err=%v", rows, err)
			}
			if row, err := s.GetDeferred(rows[0].SyncID); err != nil || row.PayloadRaw != tc.payload {
				t.Fatalf("GetDeferred = %+v, %v", row, err)
			}
			state, err := s.GetSyncState(DefaultSyncTargetKey)
			if err != nil || state.LastPulledSeq != 1 {
				t.Fatalf("sync state=%+v, err=%v", state, err)
			}
		})
	}
}

func TestApplyPulledSessionInvalidIdentityDoesNotBlockLaterMutations(t *testing.T) {
	s := newTestStore(t)
	invalid := SyncMutation{Seq: 1, Entity: SyncEntitySession, EntityKey: " ", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/bad"}`}
	valid := SyncMutation{Seq: 2, Entity: SyncEntitySession, EntityKey: "opaque id", Op: SyncOpUpsert, Payload: `{"id":"opaque id","project":"engram","directory":"/good"}`}
	for _, mutation := range []SyncMutation{invalid, valid} {
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
			t.Fatalf("ApplyPulledMutation seq=%d: %v", mutation.Seq, err)
		}
	}
	if session, err := s.GetSession("opaque id"); err != nil || session.Directory != "/good" {
		t.Fatalf("GetSession = %+v, %v", session, err)
	}
	if replay, err := s.ReplayDeferred(); err != nil || replay.Retried != 0 {
		t.Fatalf("ReplayDeferred = %+v, %v; want no retry", replay, err)
	}
}

func TestPulledObservationIdentityInvalidQuarantinesDirectPull(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "observation-quarantine-parent"
	if err := s.CreateSession(sessionID, "engram", "/tmp/observation-quarantine"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	invalid := SyncMutation{
		Seq:       1,
		Entity:    SyncEntityObservation,
		EntityKey: "observation-mutation-id",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"observation-payload-id","session_id":"observation-quarantine-parent","type":"decision","title":"invalid identity","content":"must be retained as evidence","project":"payload-project","scope":"project"}`,
		Project:   " Engram ",
	}
	valid := SyncMutation{
		Seq:       2,
		Entity:    SyncEntityObservation,
		EntityKey: "observation-valid-id",
		Op:        SyncOpUpsert,
		Payload:   `{"sync_id":"observation-valid-id","session_id":"observation-quarantine-parent","type":"decision","title":"valid identity","content":"must apply after the invalid mutation","project":"engram","scope":"project"}`,
	}
	for _, mutation := range []SyncMutation{invalid, valid} {
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
			t.Fatalf("ApplyPulledMutation seq=%d: %v", mutation.Seq, err)
		}
	}

	if _, err := s.GetObservationBySyncID(invalid.EntityKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("invalid observation persisted: %v", err)
	}
	if _, err := s.GetObservationBySyncID(valid.EntityKey); err != nil {
		t.Fatalf("valid observation missing after quarantine: %v", err)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM observations`); got != 1 {
		t.Fatalf("observations=%d, want only the later valid observation", got)
	}

	var payload, targetKey, entityKey, op, reasonCode, project, scopeClass, applyStatus string
	var remoteSeq int64
	if err := s.db.QueryRow(`
		SELECT payload, target_key, remote_seq, entity_key, op, reason_code, project, scope_class, apply_status
		FROM sync_apply_deferred
		WHERE entity = ?`, SyncEntityObservation,
	).Scan(&payload, &targetKey, &remoteSeq, &entityKey, &op, &reasonCode, &project, &scopeClass, &applyStatus); err != nil {
		t.Fatalf("read observation evidence: %v", err)
	}
	if payload != invalid.Payload || targetKey != DefaultSyncTargetKey || remoteSeq != invalid.Seq || entityKey != invalid.EntityKey || op != invalid.Op {
		t.Fatalf("observation evidence coordinates = payload=%q target=%q seq=%d entity_key=%q op=%q", payload, targetKey, remoteSeq, entityKey, op)
	}
	if reasonCode != SyncObservationIdentityInvalidReasonCode || project != "engram" || scopeClass != "scoped" || applyStatus != "dead" {
		t.Fatalf("observation evidence metadata = reason=%q project=%q scope=%q status=%q", reasonCode, project, scopeClass, applyStatus)
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastPulledSeq != valid.Seq {
		t.Fatalf("sync state=%+v, err=%v; cursor must advance with evidence", state, err)
	}
}

func TestApplyPulledChunkObservationIdentityInvalidQuarantinesAndContinues(t *testing.T) {
	s := newTestStore(t)
	const sessionID = "observation-chunk-parent"
	if err := s.CreateSession(sessionID, "engram", "/tmp/observation-chunk"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	invalidA := SyncMutation{Entity: SyncEntityObservation, EntityKey: "shared-mutation-id", Op: SyncOpUpsert, Payload: `{"sync_id":"payload-id-a","session_id":"observation-chunk-parent","type":"decision","title":"invalid A","content":"first discarded payload","project":"engram","scope":"project"}`}
	invalidB := SyncMutation{Entity: SyncEntityObservation, EntityKey: "shared-mutation-id", Op: SyncOpUpsert, Payload: `{"sync_id":"payload-id-b","session_id":"observation-chunk-parent","type":"decision","title":"invalid B","content":"second discarded payload","project":"engram","scope":"project"}`}
	firstValid := SyncMutation{Entity: SyncEntityObservation, EntityKey: "chunk-valid-one", Op: SyncOpUpsert, Payload: `{"sync_id":"chunk-valid-one","session_id":"observation-chunk-parent","type":"decision","title":"valid one","content":"applies after malformed observations","project":"engram","scope":"project"}`}
	secondValid := SyncMutation{Entity: SyncEntityObservation, EntityKey: "chunk-valid-two", Op: SyncOpUpsert, Payload: `{"sync_id":"chunk-valid-two","session_id":"observation-chunk-parent","type":"decision","title":"valid two","content":"applies after redelivery","project":"engram","scope":"project"}`}

	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "observation-identity-one", []SyncMutation{invalidA, invalidB, firstValid}); err != nil {
		t.Fatalf("ApplyPulledChunk first delivery: %v", err)
	}
	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "observation-identity-two", []SyncMutation{invalidA, secondValid}); err != nil {
		t.Fatalf("ApplyPulledChunk redelivery: %v", err)
	}

	for _, syncID := range []string{firstValid.EntityKey, secondValid.EntityKey} {
		if _, err := s.GetObservationBySyncID(syncID); err != nil {
			t.Fatalf("valid observation %q missing after chunk quarantine: %v", syncID, err)
		}
	}
	var evidenceCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_apply_deferred WHERE entity = ? AND reason_code = ?`, SyncEntityObservation, SyncObservationIdentityInvalidReasonCode).Scan(&evidenceCount); err != nil {
		t.Fatalf("count observation evidence: %v", err)
	}
	if evidenceCount != 2 {
		t.Fatalf("observation evidence rows=%d, want 2; distinct mutations must not collapse and redelivery must stay idempotent", evidenceCount)
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastPulledSeq != 5 {
		t.Fatalf("sync state=%+v, err=%v; chunks must advance after every mutation", state, err)
	}
}

func TestApplyPulledChunkObservationFailuresRemainClosed(t *testing.T) {
	valid := SyncMutation{Entity: SyncEntityObservation, EntityKey: "closed-valid", Op: SyncOpUpsert, Payload: `{"sync_id":"closed-valid","session_id":"closed-parent","type":"decision","title":"valid","content":"must roll back","project":"engram","scope":"project"}`}
	injectedForeignKeyErr := errors.New("injected foreign-key failure")
	tests := []struct {
		name    string
		bad     SyncMutation
		wantErr error
		setup   func(t *testing.T, s *Store)
	}{
		{name: "decode error", bad: SyncMutation{Entity: SyncEntityObservation, EntityKey: "decode-invalid", Op: SyncOpUpsert, Payload: "not JSON"}},
		{
			name:    "injected foreign key error",
			bad:     SyncMutation{Entity: SyncEntityObservation, EntityKey: "injected-fk", Op: SyncOpUpsert, Payload: `{"sync_id":"injected-fk","session_id":"injected-fk-parent","type":"decision","title":"injected FK","content":"must not quarantine","project":"engram","scope":"project"}`},
			wantErr: injectedForeignKeyErr,
			setup: func(t *testing.T, s *Store) {
				t.Helper()
				if err := s.CreateSession("injected-fk-parent", "engram", "/tmp/injected-fk-parent"); err != nil {
					t.Fatalf("create observation parent: %v", err)
				}
				originalExec := s.hooks.exec
				s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
					if strings.Contains(query, "INSERT INTO observations") {
						return nil, injectedForeignKeyErr
					}
					return originalExec(db, query, args...)
				}
				t.Cleanup(func() { s.hooks.exec = originalExec })
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if tc.setup != nil {
				tc.setup(t, s)
			}
			err := s.ApplyPulledChunk(DefaultSyncTargetKey, "closed-"+tc.name, []SyncMutation{tc.bad, valid})
			if err == nil {
				t.Fatal("ApplyPulledChunk succeeded for a fail-closed observation error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("ApplyPulledChunk error = %v, want injected error", err)
			}
			if _, err := s.GetObservationBySyncID(valid.EntityKey); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("valid observation applied despite rollback: %v", err)
			}
			if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_apply_deferred WHERE entity = ?`, SyncEntityObservation); got != 0 {
				t.Fatalf("observation evidence rows=%d, want none for fail-closed errors", got)
			}
			state, err := s.GetSyncState(DefaultSyncTargetKey)
			if err != nil || state.LastPulledSeq != 0 {
				t.Fatalf("sync state=%+v, err=%v; fail-closed errors must not advance the cursor", state, err)
			}
		})
	}
}

// TestPulledSessionDeadLetterKeepsDistinctMutationsWithEqualSequence pins the
// dead-letter row identity to the mutation itself rather than to its position in
// the pull.
//
// The evidence row is the only record that remote data was discarded, so two
// different dropped mutations must never share one sync_id: the insert uses
// ON CONFLICT(sync_id) DO UPDATE, which would silently overwrite the first row
// and turn skip-plus-evidence back into a silent drop. Sequence numbers do not
// distinguish mutations on their own — ApplyPulledChunk replaces the remote
// sequence with the local cursor position, so a mutation carries whatever
// sequence the cursor happened to be at, including zero.
func TestPulledSessionDeadLetterKeepsDistinctMutationsWithEqualSequence(t *testing.T) {
	for _, seq := range []int64{0, 7} {
		t.Run(fmt.Sprintf("seq_%d", seq), func(t *testing.T) {
			s := newTestStore(t)
			mutations := []SyncMutation{
				{Seq: seq, Entity: SyncEntitySession, EntityKey: " ", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/first"}`},
				{Seq: seq, Entity: SyncEntitySession, EntityKey: "\t", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/second"}`},
			}
			if err := s.withTx(func(tx *sql.Tx) error {
				for _, mutation := range mutations {
					if err := s.deadLetterPulledIdentityTx(tx, DefaultSyncTargetKey, mutation, SyncSessionIdentityInvalidReasonCode); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("dead letter: %v", err)
			}

			rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead", Limit: 50})
			if err != nil {
				t.Fatalf("ListDeferred: %v", err)
			}
			if len(rows) != 2 {
				t.Fatalf("dead rows=%d, want 2; distinct dropped mutations collapsed onto one sync_id: %+v", len(rows), rows)
			}
			payloads := map[string]bool{}
			for _, row := range rows {
				payloads[row.PayloadRaw] = true
			}
			for _, mutation := range mutations {
				if !payloads[mutation.Payload] {
					t.Fatalf("payload %q lost from dead-letter evidence: %+v", mutation.Payload, rows)
				}
			}

			evidence, err := s.ListQuarantinedPulledSessionEvidence("engram")
			if err != nil {
				t.Fatalf("ListQuarantinedPulledSessionEvidence: %v", err)
			}
			if len(evidence) != 2 {
				t.Fatalf("quarantine evidence=%+v, want both dropped mutations reported", evidence)
			}
		})
	}
}

// TestPulledSessionDeadLetterIsIdempotentAcrossRedelivery keeps the evidence
// honest in the other direction: one dropped remote mutation must stay one row.
//
// Chunks are deduplicated by a hash of their contents, so the same invalid
// session redelivered beside different companions arrives under a new chunk id
// and applies again at a later cursor position. Identity derived from that
// position would accumulate a fresh row per redelivery and overstate how much
// remote data was actually discarded.
func TestPulledSessionDeadLetterIsIdempotentAcrossRedelivery(t *testing.T) {
	s := newTestStore(t)
	invalid := SyncMutation{Entity: SyncEntitySession, EntityKey: " ", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/bad"}`}
	first := SyncMutation{Entity: SyncEntitySession, EntityKey: "first", Op: SyncOpUpsert, Payload: `{"id":"first","project":"engram","directory":"/first"}`}
	second := SyncMutation{Entity: SyncEntitySession, EntityKey: "second", Op: SyncOpUpsert, Payload: `{"id":"second","project":"engram","directory":"/second"}`}

	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "chunk-one", []SyncMutation{invalid, first}); err != nil {
		t.Fatalf("ApplyPulledChunk chunk-one: %v", err)
	}
	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "chunk-two", []SyncMutation{invalid, second}); err != nil {
		t.Fatalf("ApplyPulledChunk chunk-two: %v", err)
	}

	rows, err := s.ListDeferred(ListDeferredOptions{Status: "dead", Limit: 50})
	if err != nil {
		t.Fatalf("ListDeferred: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("dead rows=%d, want 1; one dropped mutation must not accumulate evidence per redelivery: %+v", len(rows), rows)
	}
	if rows[0].PayloadRaw != invalid.Payload {
		t.Fatalf("dead row payload=%q, want %q", rows[0].PayloadRaw, invalid.Payload)
	}
	for _, id := range []string{"first", "second"} {
		if _, err := s.GetSession(id); err != nil {
			t.Fatalf("valid session %q missing after redelivery: %v", id, err)
		}
	}
}

// TestApplyPulledChunkRetainsEveryInvalidSessionInOneChunk proves the evidence
// survives the public apply path when a single chunk carries more than one
// invalid session, which is the shape no earlier test covered.
func TestApplyPulledChunkRetainsEveryInvalidSessionInOneChunk(t *testing.T) {
	s := newTestStore(t)
	mutations := []SyncMutation{
		{Entity: SyncEntitySession, EntityKey: " ", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/a"}`},
		{Entity: SyncEntitySession, EntityKey: "\t", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/b"}`},
	}
	if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "two-invalid-sessions", mutations); err != nil {
		t.Fatalf("ApplyPulledChunk: %v", err)
	}
	evidence, err := s.ListQuarantinedPulledSessionEvidence("engram")
	if err != nil {
		t.Fatalf("ListQuarantinedPulledSessionEvidence: %v", err)
	}
	if len(evidence) != 2 {
		t.Fatalf("quarantine evidence=%+v, want one row per dropped mutation", evidence)
	}
	if evidence[0].SyncID == evidence[1].SyncID {
		t.Fatalf("dropped mutations share sync_id %q", evidence[0].SyncID)
	}
}

func TestApplyPulledChunkSkipsInvalidSessionButMalformedPayloadFailsClosed(t *testing.T) {
	valid := SyncMutation{Entity: SyncEntitySession, EntityKey: "valid", Op: SyncOpUpsert, Payload: `{"id":"valid","project":"engram","directory":"/good"}`}
	invalid := SyncMutation{Entity: SyncEntitySession, EntityKey: " ", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/bad"}`}
	t.Run("skip and continue atomically", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "invalid-session", []SyncMutation{invalid, valid}); err != nil {
			t.Fatalf("ApplyPulledChunk: %v", err)
		}
		if _, err := s.GetSession("valid"); err != nil {
			t.Fatalf("valid session missing: %v", err)
		}
		state, _ := s.GetSyncState(DefaultSyncTargetKey)
		if state.LastPulledSeq != 2 {
			t.Fatalf("last pulled sequence=%d, want 2", state.LastPulledSeq)
		}
	})
	t.Run("malformed remains closed", func(t *testing.T) {
		s := newTestStore(t)
		bad := invalid
		bad.Payload = "not json"
		if err := s.ApplyPulledChunk(DefaultSyncTargetKey, "malformed-session", []SyncMutation{bad, valid}); err == nil {
			t.Fatal("ApplyPulledChunk succeeded for malformed session payload")
		}
		if _, err := s.GetSession("valid"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("valid session applied despite rollback: %v", err)
		}
		rows, err := s.ListDeferred(ListDeferredOptions{})
		if err != nil || len(rows) != 0 {
			t.Fatalf("deferred rows=%+v, err=%v; want none", rows, err)
		}
	})
}

func TestApplyPulledLegacySessionMutationUsesEntityKeyForMissingPayloadID(t *testing.T) {
	s := newTestStore(t)
	const id = " legacy session "
	if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{
		Seq:       1,
		Entity:    SyncEntitySession,
		EntityKey: id,
		Op:        SyncOpUpsert,
		Payload:   `{"project":"engram","directory":"/remote"}`,
	}); err != nil {
		t.Fatalf("ApplyPulledMutation: %v", err)
	}
	session, err := s.GetSession(id)
	if err != nil || session.ID != id {
		t.Fatalf("GetSession = %+v, %v; want exact legacy ID %q", session, err, id)
	}
}

func TestApplyPulledSessionMutationDoesNotNormalizeOpaqueIdentity(t *testing.T) {
	s := newTestStore(t)
	err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{
		Seq:       1,
		Entity:    SyncEntitySession,
		EntityKey: " session ",
		Op:        SyncOpUpsert,
		Payload:   `{"id":"session","project":"engram","directory":"/tmp/engram"}`,
	})
	if err != nil {
		t.Fatalf("ApplyPulledMutation: %v", err)
	}
	if _, err := s.GetSession("session"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("mismatched opaque identity was normalized: %v", err)
	}
}

func TestBackfillSkipsInvalidSourceAndBackfillsValidSession(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('', 'engram', '/tmp/engram')`); err != nil {
		t.Fatalf("seed invalid session: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('valid-session', 'engram', '/tmp/engram')`); err != nil {
		t.Fatalf("seed valid session: %v", err)
	}
	err := s.withTx(func(tx *sql.Tx) error { return s.backfillSessionSyncMutationsTx(tx, "engram") })
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	var validMutations, invalidMutations int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "valid-session").Scan(&validMutations); err != nil {
		t.Fatalf("count valid mutations: %v", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ''`, SyncEntitySession).Scan(&invalidMutations); err != nil {
		t.Fatalf("count invalid mutations: %v", err)
	}
	if validMutations != 1 || invalidMutations != 0 {
		t.Fatalf("valid mutations=%d invalid mutations=%d", validMutations, invalidMutations)
	}
	var raw string
	if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "valid-session").Scan(&raw); err != nil {
		t.Fatalf("load valid mutation: %v", err)
	}
	var payload syncSessionPayload
	if err := decodeSyncPayload([]byte(raw), &payload); err != nil {
		t.Fatalf("decode valid mutation: %v", err)
	}
	if payload.OwnershipMode != "" {
		t.Fatalf("legacy ownership mode = %q, want empty", payload.OwnershipMode)
	}
}

// blankSessionIDCases enumerates source identities that strings.TrimSpace
// reduces to the empty string. SQLite's bare trim() only strips U+0020, so
// every non-space case here proves the SQL predicates share the Go blank rule
// instead of falling back to the SQLite default.
var blankSessionIDCases = []struct {
	name string
	id   string
}{
	{name: "empty", id: ""},
	{name: "space only", id: " "},
	{name: "tab only", id: "\t"},
	{name: "newline only", id: "\n"},
	{name: "carriage return only", id: "\r"},
	{name: "vertical tab only", id: "\v"},
	{name: "form feed only", id: "\f"},
	{name: "mixed whitespace", id: " \t\r\n\v\f "},
	{name: "unicode space only", id: "  "},
}

// TestSQLSessionIDBlankPredicateMatchesGoRule is the contract test for the one
// blank rule: whatever isBlankSessionID answers in Go, the SQL predicate built
// from sqlWhitespaceTrimSet must answer the same inside SQLite.
func TestSQLSessionIDBlankPredicateMatchesGoRule(t *testing.T) {
	s := newTestStore(t)
	candidates := []string{
		"", " ", "\t", "\n", "\r", "\v", "\f", " \t\r\n\v\f ",
		"", " ", " ", " ", " ", " ", " ", " ", " ", "　",
		"  ", "session", " session ", "\tsession", "session\n", "-", "0",
	}
	for _, id := range candidates {
		var sqlBlank, sqlNotBlank bool
		if err := s.DB().QueryRow(`SELECT `+sqlSessionIDBlank("?")+`, `+sqlSessionIDNotBlank("?"), id, sqlWhitespaceTrimSet, id, sqlWhitespaceTrimSet).Scan(&sqlBlank, &sqlNotBlank); err != nil {
			t.Fatalf("evaluate predicate for %q: %v", id, err)
		}
		goBlank := isBlankSessionID(id)
		if sqlBlank != goBlank || sqlNotBlank == goBlank {
			t.Fatalf("id=%q sql blank=%t not-blank=%t, go blank=%t", id, sqlBlank, sqlNotBlank, goBlank)
		}
	}
}

// TestSQLWhitespaceTrimSetCoversEveryTrimSpaceRune keeps the generated trim set
// exhaustive: strings.TrimSpace strips exactly unicode.IsSpace runes, so every
// one of them must appear in the set handed to SQLite.
func TestSQLWhitespaceTrimSetCoversEveryTrimSpaceRune(t *testing.T) {
	inSet := make(map[rune]bool, len(sqlWhitespaceTrimSet))
	for _, r := range sqlWhitespaceTrimSet {
		if !unicode.IsSpace(r) {
			t.Fatalf("trim set contains non-whitespace rune %U", r)
		}
		inSet[r] = true
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.IsSpace(r) && !inSet[r] {
			t.Fatalf("trim set is missing whitespace rune %U", r)
		}
	}
}

func TestProjectNeedsBackfillIgnoresBlankSessions(t *testing.T) {
	for _, tc := range blankSessionIDCases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, 'engram', '/tmp')`, tc.id); err != nil {
				t.Fatalf("seed blank session: %v", err)
			}
			if err := s.EnrollProject("engram"); err != nil {
				t.Fatalf("EnrollProject: %v", err)
			}
			needs, err := s.projectNeedsBackfill("engram")
			if err != nil || needs {
				t.Fatalf("blank-only projectNeedsBackfill = %v, %v", needs, err)
			}
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES ('valid', 'engram', '/tmp')`); err != nil {
				t.Fatalf("seed valid session: %v", err)
			}
			if err := s.repairEnrolledProjectSyncMutations(); err != nil {
				t.Fatalf("backfill mixed sessions: %v", err)
			}
			var mutations int
			if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ?`, SyncEntitySession).Scan(&mutations); err != nil || mutations != 1 {
				t.Fatalf("session mutations=%d, err=%v; want only valid session", mutations, err)
			}
			var blankMutations int
			if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, tc.id).Scan(&blankMutations); err != nil || blankMutations != 0 {
				t.Fatalf("blank session mutations=%d, err=%v", blankMutations, err)
			}
		})
	}
}

// TestBackfillSessionSyncMutationsSkipsBlankSourceRows proves the SELECT that
// feeds the backfill uses the same blank rule as enqueueSyncMutationTx. A
// source row the SELECT keeps but the enqueue guard rejects aborts the whole
// transaction and rolls back every valid session backfilled alongside it.
func TestBackfillSessionSyncMutationsSkipsBlankSourceRows(t *testing.T) {
	for _, tc := range blankSessionIDCases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			enrollTestProject(t, s, "engram")
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, 'engram', '/tmp/blank')`, tc.id); err != nil {
				t.Fatalf("seed blank session: %v", err)
			}
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES ('valid-session', 'engram', '/tmp/valid')`); err != nil {
				t.Fatalf("seed valid session: %v", err)
			}
			if err := s.withTx(func(tx *sql.Tx) error { return s.backfillSessionSyncMutationsTx(tx, "engram") }); err != nil {
				t.Fatalf("backfill: %v", err)
			}
			var valid, blank int
			if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = 'valid-session'`, SyncEntitySession).Scan(&valid); err != nil {
				t.Fatalf("count valid mutations: %v", err)
			}
			if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, tc.id).Scan(&blank); err != nil {
				t.Fatalf("count blank mutations: %v", err)
			}
			if valid != 1 || blank != 0 {
				t.Fatalf("valid mutations=%d blank mutations=%d", valid, blank)
			}
		})
	}
}

// TestListInvalidSessionIdentityEvidenceDetectsEveryBlankSourceRow proves the
// doctor source-row scan cannot be bypassed by a legacy identity built from
// whitespace SQLite's trim() does not strip.
func TestListInvalidSessionIdentityEvidenceDetectsEveryBlankSourceRow(t *testing.T) {
	for _, tc := range blankSessionIDCases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, 'engram', '/tmp/blank')`, tc.id); err != nil {
				t.Fatalf("seed blank session: %v", err)
			}
			if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES ('valid-session', 'engram', '/tmp/valid')`); err != nil {
				t.Fatalf("seed valid session: %v", err)
			}
			evidence, err := s.ListInvalidSessionIdentityEvidence("engram")
			if err != nil {
				t.Fatalf("ListInvalidSessionIdentityEvidence: %v", err)
			}
			if len(evidence) != 1 || evidence[0].SessionID != tc.id {
				t.Fatalf("evidence=%+v, want the single blank source row %q", evidence, tc.id)
			}
		})
	}
}

func TestBackfillSessionSyncMutationsBackfillsProjectOwnedBlankDirectory(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")

	// 1. Shared session with blank directory - should NOT be backfilled.
	if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory, ownership_mode) VALUES ('shared-blank', 'engram', '', 'shared')`); err != nil {
		t.Fatalf("seed shared blank session: %v", err)
	}

	// 2. Project-owned session with blank directory - SHOULD be backfilled.
	if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory, ownership_mode) VALUES ('po-blank', 'engram', '', 'project_owned')`); err != nil {
		t.Fatalf("seed po blank session: %v", err)
	}

	needs, err := s.projectNeedsBackfill("engram")
	if err != nil {
		t.Fatalf("projectNeedsBackfill: %v", err)
	}
	if !needs {
		t.Fatal("expected projectNeedsBackfill = true")
	}

	projects, err := s.enrolledProjectsNeedingBackfill()
	if err != nil {
		t.Fatalf("enrolledProjectsNeedingBackfill: %v", err)
	}
	found := false
	for _, p := range projects {
		if p == "engram" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("enrolledProjectsNeedingBackfill didn't include engram: %v", projects)
	}
	// A concrete session must not mask exclusion of the blank-directory row
	// from discovery. Add it only after checking discovery with po-blank alone.
	if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory, ownership_mode) VALUES ('po-dir', 'engram', '/tmp/dir', 'project_owned')`); err != nil {
		t.Fatalf("seed po dir session: %v", err)
	}

	if err := s.withTx(func(tx *sql.Tx) error { return s.backfillSessionSyncMutationsTx(tx, "engram") }); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	var poBlankCount, poDirCount, sharedBlankCount int
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = 'po-blank'`, SyncEntitySession).Scan(&poBlankCount); err != nil {
		t.Fatalf("count po-blank: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = 'po-dir'`, SyncEntitySession).Scan(&poDirCount); err != nil {
		t.Fatalf("count po-dir: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = 'shared-blank'`, SyncEntitySession).Scan(&sharedBlankCount); err != nil {
		t.Fatalf("count shared-blank: %v", err)
	}

	if poBlankCount != 1 || poDirCount != 1 || sharedBlankCount != 0 {
		t.Fatalf("poBlank=%d (want 1), poDir=%d (want 1), sharedBlank=%d (want 0)", poBlankCount, poDirCount, sharedBlankCount)
	}
	for _, key := range []string{"po-blank", "po-dir"} {
		var op, source, raw string
		if err := s.db.QueryRow(`SELECT op, source, payload FROM sync_mutations WHERE entity_key = ?`, key).Scan(&op, &source, &raw); err != nil {
			t.Fatal(err)
		}
		var payload Session
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatal(err)
		}
		wantDirectory := ""
		if key == "po-dir" {
			wantDirectory = "/tmp/dir"
		}
		if op != SyncOpUpsert || source != SyncSourceLocal || payload.ID != key || payload.Project != "engram" || payload.OwnershipMode != SessionOwnershipProjectOwned || payload.Directory != wantDirectory {
			t.Fatalf("backfill mutation %s/%s = %+v", op, source, payload)
		}
	}
	before := isolatedSnapshot(t, s)
	if err := s.withTx(func(tx *sql.Tx) error { return s.backfillSessionSyncMutationsTx(tx, "engram") }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, isolatedSnapshot(t, s)) {
		t.Fatal("backfill replay changed sessions or journal")
	}
	if _, err := s.db.Exec(`DELETE FROM sync_mutations WHERE entity_key IN ('po-blank', 'po-dir')`); err != nil {
		t.Fatal(err)
	}
	before = isolatedSnapshot(t, s)
	originalExec := s.hooks.exec
	injected := errors.New("injected session backfill failure")
	s.hooks.exec = func(db execer, query string, args ...any) (sql.Result, error) {
		if strings.Contains(query, "INSERT INTO sync_mutations") && len(args) > 2 && args[2] == "po-dir" {
			return nil, injected
		}
		return originalExec(db, query, args...)
	}
	err = s.withTx(func(tx *sql.Tx) error { return s.backfillSessionSyncMutationsTx(tx, "engram") })
	s.hooks.exec = originalExec
	if !errors.Is(err, injected) || !reflect.DeepEqual(before, isolatedSnapshot(t, s)) {
		t.Fatalf("failed backfill did not roll back: %v", err)
	}
	if err := s.withTx(func(tx *sql.Tx) error { return s.backfillSessionSyncMutationsTx(tx, "engram") }); err != nil {
		t.Fatalf("retry backfill: %v", err)
	}
	var retried int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity_key IN ('po-blank', 'po-dir')`).Scan(&retried); err != nil || retried != 2 {
		t.Fatalf("retry journal count=%d, error=%v", retried, err)
	}
}

// TestSessionIdentityPreservesWhitespacePaddedIdentities guards the other
// direction: identities that merely contain whitespace are not blank, stay
// byte-exact, and are never reported as corrupt.
func TestSessionIdentityPreservesWhitespacePaddedIdentities(t *testing.T) {
	for _, id := range []string{"\tsession", "session\n", " \r session \v ", " session "} {
		t.Run(fmt.Sprintf("%q", id), func(t *testing.T) {
			s := newTestStore(t)
			enrollTestProject(t, s, "engram")
			if err := s.CreateSession(id, "engram", "/tmp"); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			evidence, err := s.ListInvalidSessionIdentityEvidence("engram")
			if err != nil || len(evidence) != 0 {
				t.Fatalf("evidence=%+v, err=%v; want no invalid identity", evidence, err)
			}
			var entityKey string
			if err := s.DB().QueryRow(`SELECT entity_key FROM sync_mutations WHERE entity = ?`, SyncEntitySession).Scan(&entityKey); err != nil {
				t.Fatalf("load session mutation: %v", err)
			}
			if entityKey != id {
				t.Fatalf("entity_key=%q, want byte-exact %q", entityKey, id)
			}
		})
	}
}

func TestNewAllowsEnrolledInvalidSessionIdentityForDiagnostics(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	seed, err := New(cfg)
	if err != nil {
		t.Fatalf("initialize store: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close initialized store: %v", err)
	}

	db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('', 'engram', '/tmp/engram');
		INSERT INTO sessions (id, project, directory) VALUES ('valid-session', 'engram', '/tmp/engram');
		INSERT INTO sync_enrolled_projects (project) VALUES ('engram');`); err != nil {
		_ = db.Close()
		t.Fatalf("seed enrolled corrupt store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw database: %v", err)
	}

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("Store.New must allow diagnostics for corrupt enrolled store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	evidence, err := s.ListInvalidSessionIdentityEvidence("engram")
	if err != nil || len(evidence) != 1 {
		t.Fatalf("ListInvalidSessionIdentityEvidence = %+v, %v", evidence, err)
	}
	if evidence[0].SessionID != "" {
		t.Fatalf("diagnostic session ID = %q, want preserved invalid identity", evidence[0].SessionID)
	}
	var validMutations, invalidMutations int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "valid-session").Scan(&validMutations); err != nil {
		t.Fatalf("count valid session mutations: %v", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ''`, SyncEntitySession).Scan(&invalidMutations); err != nil {
		t.Fatalf("count invalid session mutations: %v", err)
	}
	if validMutations != 0 || invalidMutations != 0 {
		t.Fatalf("startup valid mutations=%d invalid mutations=%d", validMutations, invalidMutations)
	}

	if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
		t.Fatalf("ensure enrolled sync journal: %v", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "valid-session").Scan(&validMutations); err != nil {
		t.Fatalf("count valid session mutations after repair: %v", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ''`, SyncEntitySession).Scan(&invalidMutations); err != nil {
		t.Fatalf("count invalid session mutations after repair: %v", err)
	}
	if validMutations != 1 || invalidMutations != 0 {
		t.Fatalf("repaired valid mutations=%d invalid mutations=%d", validMutations, invalidMutations)
	}
}

func TestCreateSessionDoesNotOverwriteExistingProject(t *testing.T) {
	s := newTestStore(t)

	// Create session with project A (normalized to "projecta")
	if err := s.CreateSession("sess-preserve", "projectA", "/tmp/a"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// A matching normalized project must not overwrite persisted session data.
	if err := s.CreateSession("sess-preserve", "PROJECTA", "/tmp/b"); err != nil {
		t.Fatalf("upsert session: %v", err)
	}

	sess, err := s.GetSession("sess-preserve")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	// Project names are normalized to lowercase, so "projectA" is stored as "projecta"
	if sess.Project != "projecta" {
		t.Fatalf("expected project=projecta (preserved, normalized), got %q", sess.Project)
	}
	if sess.Directory != "/tmp/a" {
		t.Fatalf("expected directory=/tmp/a (preserved), got %q", sess.Directory)
	}
}

func TestCreateSessionPartialUpsert(t *testing.T) {
	s := newTestStore(t)

	t.Run("fills directory when project already set", func(t *testing.T) {
		if err := s.CreateSession("sess-partial-1", "myproject", ""); err != nil {
			t.Fatalf("create: %v", err)
		}
		// A matching project fills the missing directory.
		if err := s.CreateSession("sess-partial-1", "MYPROJECT", "/new/dir"); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		sess, err := s.GetSession("sess-partial-1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if sess.Project != "myproject" {
			t.Fatalf("project should be preserved, got %q", sess.Project)
		}
		if sess.Directory != "/new/dir" {
			t.Fatalf("directory should be filled, got %q", sess.Directory)
		}
	})

	t.Run("rejects missing project even when directory is present", func(t *testing.T) {
		if err := s.CreateSession("sess-partial-2", "", "/existing/dir"); !errors.Is(err, ErrProjectRequired) {
			t.Fatalf("create: %v, want ErrProjectRequired", err)
		}
		if _, err := s.GetSession("sess-partial-2"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("missing-project create left a session: %v", err)
		}
	})

	t.Run("rejects fully empty request without a session", func(t *testing.T) {
		if err := s.CreateSession("sess-partial-3", "", ""); !errors.Is(err, ErrProjectRequired) {
			t.Fatalf("create: %v, want ErrProjectRequired", err)
		}
		if _, err := s.GetSession("sess-partial-3"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("empty create left a session: %v", err)
		}
	})
}

func TestTruncateUTF8(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "short ascii", in: "abc", max: 10, want: "abc"},
		{name: "exact length", in: "hello", max: 5, want: "hello"},
		{name: "long ascii", in: "abcdef", max: 3, want: "abc..."},
		{name: "spanish accents", in: "Decisión de arquitectura", max: 8, want: "Decisión..."},
		{name: "emoji", in: "🐛🔧🚀✨🎉💡", max: 3, want: "🐛🔧🚀..."},
		{name: "mixed ascii and multibyte", in: "café☕latte", max: 5, want: "café☕..."},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncate(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("truncate(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
}

// ─── Project Enrollment CRUD Tests ───────────────────────────────────────────

func TestEnrollProjectBasic(t *testing.T) {
	s := newTestStore(t)

	// Enroll a project.
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	// Verify it shows up in the list.
	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list enrolled projects: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("expected 1 enrolled project, got %d", len(projects))
	}
	if projects[0].Project != "engram" {
		t.Fatalf("expected project 'engram', got %q", projects[0].Project)
	}
	if projects[0].EnrolledAt == "" {
		t.Fatal("expected enrolled_at to be set")
	}

	// Verify IsProjectEnrolled returns true.
	enrolled, err := s.IsProjectEnrolled("engram")
	if err != nil {
		t.Fatalf("is project enrolled: %v", err)
	}
	if !enrolled {
		t.Fatal("expected project to be enrolled")
	}
}

func TestEnrollProjectIdempotent(t *testing.T) {
	s := newTestStore(t)

	// Enroll twice — should not error.
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("first enroll: %v", err)
	}
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("second enroll (idempotent): %v", err)
	}

	// Should still be exactly one row.
	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("expected 1 enrolled project after double-enroll, got %d", len(projects))
	}
}

func TestEnrollAndLookupProjectNormalization(t *testing.T) {
	s := newTestStore(t)

	if err := s.EnrollProject("  ENGRAM__CORE  "); err != nil {
		t.Fatalf("enroll normalized project: %v", err)
	}

	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list enrolled: %v", err)
	}
	if len(projects) != 1 || projects[0].Project != "engram_core" {
		t.Fatalf("expected canonical enrolled project engram_core, got %+v", projects)
	}

	enrolled, err := s.IsProjectEnrolled("engram__core")
	if err != nil {
		t.Fatalf("is enrolled: %v", err)
	}
	if !enrolled {
		t.Fatal("expected normalized enrollment lookup to succeed")
	}

	if err := s.UnenrollProject("ENGRAM__CORE"); err != nil {
		t.Fatalf("unenroll normalized project: %v", err)
	}
	enrolled, err = s.IsProjectEnrolled("engram_core")
	if err != nil {
		t.Fatalf("is enrolled after unenroll: %v", err)
	}
	if enrolled {
		t.Fatal("expected project to be unenrolled after normalized removal")
	}
}

func TestDeleteSessionNormalizesPromptTombstoneProjectForReenrollment(t *testing.T) {
	const canonicalProject = "legacy_project"
	const sessionID = "legacy-padded-session"
	const promptSyncID = "prompt-legacy-padded"

	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, sessionID, "  LEGACY__PROJECT  ", "/tmp/legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, promptSyncID, sessionID, "legacy prompt", " \t "); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject(canonicalProject); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession(sessionID); err != nil {
		t.Fatal(err)
	}

	var project, op string
	if err := s.db.QueryRow(`SELECT project, op FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityPrompt, promptSyncID).Scan(&project, &op); err != nil {
		t.Fatalf("find re-enrolled prompt delete: %v", err)
	}
	if project != canonicalProject || op != SyncOpDelete {
		t.Fatalf("re-enrolled prompt mutation = project %q op %q, want project %q op %q", project, op, canonicalProject, SyncOpDelete)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND op = ?`, SyncEntitySession, SyncOpDelete); got != 1 {
		t.Fatalf("direct session deletes = %d, want 1", got)
	}
}

func TestUnenrolledHardDeletesReplayAfterReenrollment(t *testing.T) {
	t.Run("observation", func(t *testing.T) {
		const project = "unenrolled-hard-observation"
		s := newTestStore(t)
		if err := s.CreateSession("unenrolled-hard-observation-session", project, "/tmp/unenrolled-hard-observation"); err != nil {
			t.Fatal(err)
		}
		observationID, err := s.AddObservation(AddObservationParams{
			SessionID: "unenrolled-hard-observation-session",
			Type:      "decision",
			Title:     "delete while unenrolled",
			Content:   "keep delete intent",
			Project:   project,
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		var syncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, observationID).Scan(&syncID); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteObservation(observationID, true); err != nil {
			t.Fatal(err)
		}
		if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations`); got != 0 {
			t.Fatalf("unenrolled hard delete wrote %d sync mutations, want 0", got)
		}

		if err := s.EnrollProject(project); err != nil {
			t.Fatal(err)
		}
		mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(mutations) != 2 || mutations[0].Entity != SyncEntitySession || mutations[0].Op != SyncOpUpsert || mutations[1].Entity != SyncEntityObservation || mutations[1].EntityKey != syncID || mutations[1].Op != SyncOpDelete {
			t.Fatalf("re-enrollment mutations = %+v, want session upsert then observation delete", mutations)
		}
		firstDeleteSeq := mutations[1].Seq
		if err := s.AckSyncMutations(DefaultSyncTargetKey, firstDeleteSeq); err != nil {
			t.Fatal(err)
		}
		echoedDelete := mutations[1]
		echoedDelete.Seq = 1
		echoedDelete.Source = SyncSourceRemote
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, echoedDelete); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, SyncMutation{Seq: 2, Entity: SyncEntityObservation, EntityKey: syncID, Op: SyncOpUpsert, Payload: fmt.Sprintf(`{"sync_id":%q,"session_id":"unenrolled-hard-observation-session","type":"decision","title":"recreated","content":"body","project":%q,"scope":"project"}`, syncID, project)}); err != nil {
			t.Fatal(err)
		}
		if err := s.UnenrollProject(project); err != nil {
			t.Fatal(err)
		}
		recreated, err := s.GetObservationBySyncID(syncID)
		if err != nil || s.DeleteObservation(recreated.ID, true) != nil {
			t.Fatalf("delete reused observation: %+v, %v", recreated, err)
		}
		if err := s.EnrollProject(project); err != nil {
			t.Fatal(err)
		}
		secondDeleteSeq := scalarInt(t, s, `SELECT MAX(seq) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ?`, SyncEntityObservation, syncID, SyncOpDelete)
		if int64(secondDeleteSeq) <= firstDeleteSeq {
			t.Fatalf("reused delete seq = %d, want > %d", secondDeleteSeq, firstDeleteSeq)
		}
		beforeRepeat := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations`)
		if err := s.withTx(func(tx *sql.Tx) error { return s.backfillProjectSyncMutationsTx(tx, project) }); err != nil {
			t.Fatal(err)
		}
		if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations`); got != beforeRepeat {
			t.Fatalf("repeated backfill wrote duplicate mutations: got %d, want %d", got, beforeRepeat)
		}
	})

	t.Run("session and prompts", func(t *testing.T) {
		const project = "unenrolled-hard-session"
		const sessionID = "unenrolled-hard-session-id"
		s := newTestStore(t)
		if err := s.CreateSession(sessionID, project, "/tmp/unenrolled-hard-session"); err != nil {
			t.Fatal(err)
		}
		promptID, err := s.AddPrompt(AddPromptParams{SessionID: sessionID, Content: "delete with session", Project: project})
		if err != nil {
			t.Fatal(err)
		}
		var promptSyncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, promptID).Scan(&promptSyncID); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteSession(sessionID); err != nil {
			t.Fatal(err)
		}
		if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations`); got != 0 {
			t.Fatalf("unenrolled session delete wrote %d sync mutations, want 0", got)
		}

		if err := s.EnrollProject(project); err != nil {
			t.Fatal(err)
		}
		mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(mutations) != 2 || mutations[0].Entity != SyncEntityPrompt || mutations[0].EntityKey != promptSyncID || mutations[0].Op != SyncOpDelete || mutations[1].Entity != SyncEntitySession || mutations[1].EntityKey != sessionID || mutations[1].Op != SyncOpDelete {
			t.Fatalf("re-enrollment mutations = %+v, want prompt delete then session delete", mutations)
		}
	})
}

func TestEnrollProjectBackfillsHistoricalMutations(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory, ended_at, summary) VALUES (?, ?, ?, datetime('now'), ?)`,
		"legacy-session", "legacy-proj", "/tmp/legacy", "done",
	); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, last_seen_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 1, datetime('now'), datetime('now'))`,
		"obs-legacy", "legacy-session", "decision", "Legacy obs", "Historical content", "legacy-proj", "project", hashNormalized("Historical content"),
	); err != nil {
		t.Fatalf("insert observation: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`,
		"prompt-legacy", "legacy-session", "What happened before enterprise?", "legacy-proj",
	); err != nil {
		t.Fatalf("insert prompt: %v", err)
	}

	var before int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&before); err != nil {
		t.Fatalf("count mutations before enroll: %v", err)
	}
	if before != 0 {
		t.Fatalf("expected 0 sync mutations before enroll, got %d", before)
	}

	if err := s.EnrollProject("legacy-proj"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(mutations) != 3 {
		t.Fatalf("expected 3 backfilled mutations, got %d", len(mutations))
	}

	expected := map[string]string{
		SyncEntitySession:     "legacy-session",
		SyncEntityObservation: "obs-legacy",
		SyncEntityPrompt:      "prompt-legacy",
	}
	for _, mutation := range mutations {
		entityKey, ok := expected[mutation.Entity]
		if !ok {
			t.Fatalf("unexpected mutation entity %q", mutation.Entity)
		}
		if mutation.EntityKey != entityKey {
			t.Fatalf("expected entity_key %q for %s, got %q", entityKey, mutation.Entity, mutation.EntityKey)
		}
		if mutation.Project != "legacy-proj" {
			t.Fatalf("expected project legacy-proj, got %q", mutation.Project)
		}
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("get sync state: %v", err)
	}
	if state.LastEnqueuedSeq != 3 {
		t.Fatalf("expected last_enqueued_seq 3 after backfill, got %d", state.LastEnqueuedSeq)
	}
}

func TestEnrollProjectBackfillIsIdempotentAndSkipsExistingMutations(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`,
		"legacy-session", "legacy-proj", "/tmp/legacy",
	); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, last_seen_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 1, datetime('now'), datetime('now'))`,
		"obs-legacy", "legacy-session", "decision", "Legacy obs", "Historical content", "legacy-proj", "project", hashNormalized("Historical content"),
	); err != nil {
		t.Fatalf("insert observation: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`,
		"prompt-legacy", "legacy-session", "Historical prompt", "legacy-proj",
	); err != nil {
		t.Fatalf("insert prompt: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		DefaultSyncTargetKey, SyncEntityObservation, "obs-legacy", SyncOpUpsert, `{"sync_id":"obs-legacy","session_id":"legacy-session","project":"legacy-proj"}`, SyncSourceLocal, "legacy-proj",
	); err != nil {
		t.Fatalf("insert existing mutation: %v", err)
	}

	if err := s.EnrollProject("legacy-proj"); err != nil {
		t.Fatalf("first enroll: %v", err)
	}

	var afterFirst int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&afterFirst); err != nil {
		t.Fatalf("count after first enroll: %v", err)
	}
	if afterFirst != 3 {
		t.Fatalf("expected 3 total mutations after first enroll, got %d", afterFirst)
	}

	var observationMutations int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, "obs-legacy").Scan(&observationMutations); err != nil {
		t.Fatalf("count observation mutations: %v", err)
	}
	if observationMutations != 1 {
		t.Fatalf("expected existing observation mutation to remain single, got %d rows", observationMutations)
	}

	if err := s.EnrollProject("legacy-proj"); err != nil {
		t.Fatalf("second enroll: %v", err)
	}

	var afterSecond int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&afterSecond); err != nil {
		t.Fatalf("count after second enroll: %v", err)
	}
	if afterSecond != afterFirst {
		t.Fatalf("expected no duplicate backfill on re-enroll, got %d mutations after second enroll vs %d after first", afterSecond, afterFirst)
	}
}

func TestEnrollProjectBackfillsSessionOwnedEntitiesWithEmptyProject(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`,
		"legacy-empty-project", "legacy-proj", "/tmp/legacy",
	); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, NULL, ?, ?, 2, 4, ?, ?)`,
		"obs-empty-project", "legacy-empty-project", "decision", "Legacy empty project obs", "historical empty project observation", "project", hashNormalized("historical empty project observation"), "2024-01-01 10:00:00", "2024-01-02 11:00:00",
	); err != nil {
		t.Fatalf("insert observation with empty project: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO user_prompts (sync_id, session_id, content, project, created_at) VALUES (?, ?, ?, NULL, ?)`,
		"prompt-empty-project", "legacy-empty-project", "prompt for empty project entity", "2024-01-01 12:00:00",
	); err != nil {
		t.Fatalf("insert prompt with empty project: %v", err)
	}

	if err := s.EnrollProject("legacy-proj"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(mutations) != 3 {
		t.Fatalf("expected session + observation + prompt backfilled, got %d", len(mutations))
	}

	byEntity := map[string]string{}
	for _, mutation := range mutations {
		byEntity[mutation.Entity] = mutation.EntityKey
		if mutation.Project != "legacy-proj" {
			t.Fatalf("expected derived project legacy-proj for backfilled mutation, got %q", mutation.Project)
		}
	}
	if byEntity[SyncEntitySession] != "legacy-empty-project" {
		t.Fatalf("expected session backfill for legacy-empty-project, got %q", byEntity[SyncEntitySession])
	}
	if byEntity[SyncEntityObservation] != "obs-empty-project" {
		t.Fatalf("expected observation backfill for empty-project entity, got %q", byEntity[SyncEntityObservation])
	}
	if byEntity[SyncEntityPrompt] != "prompt-empty-project" {
		t.Fatalf("expected prompt backfill for empty-project entity, got %q", byEntity[SyncEntityPrompt])
	}

	var obsPayloadRaw string
	if err := s.db.QueryRow(
		`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ?`,
		SyncEntityObservation,
		"obs-empty-project",
	).Scan(&obsPayloadRaw); err != nil {
		t.Fatalf("query observation backfill payload: %v", err)
	}
	var obsPayload syncObservationPayload
	if err := decodeSyncPayload([]byte(obsPayloadRaw), &obsPayload); err != nil {
		t.Fatalf("decode observation backfill payload: %v", err)
	}
	if obsPayload.CreatedAt != "2024-01-01 10:00:00" || obsPayload.UpdatedAt != "2024-01-02 11:00:00" {
		t.Fatalf("expected backfill payload to preserve chronology metadata, got created_at=%q updated_at=%q", obsPayload.CreatedAt, obsPayload.UpdatedAt)
	}
	if obsPayload.RevisionCount != 2 || obsPayload.DuplicateCount != 4 {
		t.Fatalf("expected backfill payload to preserve revision metadata, got revision_count=%d duplicate_count=%d", obsPayload.RevisionCount, obsPayload.DuplicateCount)
	}
}

func TestEnrollProjectBackfillsSoftDeletedObservationDeleteMutations(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`,
		"legacy-soft-delete-session", "legacy-proj", "/tmp/legacy",
	); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at, deleted_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?, ?)`,
		"obs-soft-deleted", "legacy-soft-delete-session", "decision", "Legacy deleted obs", "historical deleted observation", "legacy-proj", "project", hashNormalized("historical deleted observation"),
		"2024-01-01 10:00:00", "2024-01-02 11:00:00", "2024-01-03 12:00:00",
	); err != nil {
		t.Fatalf("insert soft-deleted observation: %v", err)
	}

	if err := s.EnrollProject("legacy-proj"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}

	var foundDelete bool
	for _, mutation := range mutations {
		if mutation.Entity == SyncEntityObservation && mutation.EntityKey == "obs-soft-deleted" {
			if mutation.Op != SyncOpDelete {
				t.Fatalf("expected observation backfill op=delete for soft-deleted row, got %q", mutation.Op)
			}
			if mutation.Project != "legacy-proj" {
				t.Fatalf("expected derived project legacy-proj for soft-delete mutation, got %q", mutation.Project)
			}
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Fatalf("expected soft-deleted observation delete mutation to be backfilled")
	}
}

func TestEnrollProjectBackfillsPromptDeleteTombstonesWithDerivedProject(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`,
		"legacy-prompt-session", "legacy-proj", "/tmp/legacy",
	); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	if _, err := s.db.Exec(
		`INSERT INTO prompt_tombstones (sync_id, session_id, project, deleted_at) VALUES (?, ?, '', ?)`,
		"prompt-soft-delete", "legacy-prompt-session", "2024-01-05 12:34:56",
	); err != nil {
		t.Fatalf("insert prompt tombstone: %v", err)
	}

	if err := s.EnrollProject("legacy-proj"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}

	var foundDelete bool
	for _, mutation := range mutations {
		if mutation.Entity == SyncEntityPrompt && mutation.EntityKey == "prompt-soft-delete" {
			if mutation.Op != SyncOpDelete {
				t.Fatalf("expected prompt tombstone backfill op=delete, got %q", mutation.Op)
			}
			if mutation.Project != "legacy-proj" {
				t.Fatalf("expected project derived from session to be legacy-proj, got %q", mutation.Project)
			}
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Fatalf("expected prompt tombstone delete mutation to be backfilled")
	}
}

func TestEnsureRepairsSoftDeletedObservationDeleteMutationsForEnrolledProjects(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "engram.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	obsHash := hashNormalized("Historical deleted content")
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			directory TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at TEXT,
			summary TEXT
		);
		CREATE TABLE observations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sync_id TEXT,
			session_id TEXT NOT NULL,
			type TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			tool_name TEXT,
			project TEXT,
			scope TEXT NOT NULL DEFAULT 'project',
			topic_key TEXT,
			normalized_hash TEXT,
			revision_count INTEGER NOT NULL DEFAULT 1,
			duplicate_count INTEGER NOT NULL DEFAULT 1,
			last_seen_at TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			deleted_at TEXT,
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);
		CREATE TABLE user_prompts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sync_id TEXT,
			session_id TEXT NOT NULL,
			content TEXT NOT NULL,
			project TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);
		CREATE TABLE sync_state (
			target_key TEXT PRIMARY KEY,
			lifecycle TEXT NOT NULL DEFAULT 'idle',
			last_enqueued_seq INTEGER NOT NULL DEFAULT 0,
			last_acked_seq INTEGER NOT NULL DEFAULT 0,
			last_pulled_seq INTEGER NOT NULL DEFAULT 0,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			backoff_until TEXT,
			lease_owner TEXT,
			lease_until TEXT,
			last_error TEXT,
			updated_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		CREATE TABLE sync_mutations (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			target_key TEXT NOT NULL,
			entity TEXT NOT NULL,
			entity_key TEXT NOT NULL,
			op TEXT NOT NULL,
			payload TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'local',
			occurred_at TEXT NOT NULL DEFAULT (datetime('now')),
			acked_at TEXT,
			project TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE sync_enrolled_projects (
			project TEXT PRIMARY KEY,
			enrolled_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		INSERT INTO sessions (id, project, directory) VALUES ('legacy-session', 'legacy-proj', '/tmp/legacy');
		INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, updated_at, deleted_at)
		VALUES ('obs-soft-deleted', 'legacy-session', 'decision', 'Legacy deleted', 'Historical deleted content', 'legacy-proj', 'project', ?, 1, 1, '2024-01-03 12:00:00', '2024-01-03 12:00:00');
		INSERT INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, 'idle', datetime('now'));
		INSERT INTO sync_enrolled_projects (project) VALUES ('legacy-proj');
	`, obsHash, DefaultSyncTargetKey)
	if err != nil {
		_ = db.Close()
		t.Fatalf("seed legacy db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	cfg := mustDefaultConfig(t)
	cfg.DataDir = dataDir

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
		t.Fatalf("ensure enrolled sync journal: %v", err)
	}

	var op string
	if err := s.db.QueryRow(
		`SELECT op FROM sync_mutations WHERE entity = ? AND entity_key = ?`,
		SyncEntityObservation,
		"obs-soft-deleted",
	).Scan(&op); err != nil {
		t.Fatalf("query repaired soft-delete mutation: %v", err)
	}
	if op != SyncOpDelete {
		t.Fatalf("expected repaired observation mutation op=delete, got %q", op)
	}
}

func TestStoreNewDefersRepairUntilSynchronization(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "engram.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	obsHash := hashNormalized("Historical content")
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			directory TEXT NOT NULL,
			started_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at TEXT,
			summary TEXT
		);
		CREATE TABLE observations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sync_id TEXT,
			session_id TEXT NOT NULL,
			type TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			tool_name TEXT,
			project TEXT,
			scope TEXT NOT NULL DEFAULT 'project',
			topic_key TEXT,
			normalized_hash TEXT,
			revision_count INTEGER NOT NULL DEFAULT 1,
			duplicate_count INTEGER NOT NULL DEFAULT 1,
			last_seen_at TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			deleted_at TEXT,
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);
		CREATE TABLE user_prompts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sync_id TEXT,
			session_id TEXT NOT NULL,
			content TEXT NOT NULL,
			project TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			FOREIGN KEY (session_id) REFERENCES sessions(id)
		);
		CREATE TABLE sync_state (
			target_key TEXT PRIMARY KEY,
			lifecycle TEXT NOT NULL DEFAULT 'idle',
			last_enqueued_seq INTEGER NOT NULL DEFAULT 0,
			last_acked_seq INTEGER NOT NULL DEFAULT 0,
			last_pulled_seq INTEGER NOT NULL DEFAULT 0,
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			backoff_until TEXT,
			lease_owner TEXT,
			lease_until TEXT,
			last_error TEXT,
			updated_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		CREATE TABLE sync_mutations (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			target_key TEXT NOT NULL,
			entity TEXT NOT NULL,
			entity_key TEXT NOT NULL,
			op TEXT NOT NULL,
			payload TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'local',
			occurred_at TEXT NOT NULL DEFAULT (datetime('now')),
			acked_at TEXT,
			project TEXT NOT NULL DEFAULT '',
			FOREIGN KEY (target_key) REFERENCES sync_state(target_key)
		);
		CREATE TABLE sync_enrolled_projects (
			project TEXT PRIMARY KEY,
			enrolled_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		INSERT INTO sessions (id, project, directory, summary) VALUES ('legacy-session', 'legacy-proj', '/tmp/legacy', 'done');
		INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, last_seen_at, updated_at)
		VALUES ('obs-legacy', 'legacy-session', 'decision', 'Legacy obs', 'Historical content', 'legacy-proj', 'project', ?, 1, 1, datetime('now'), datetime('now'));
		INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES ('prompt-legacy', 'legacy-session', 'Historical prompt', 'legacy-proj');
		INSERT INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, 'idle', datetime('now'));
		INSERT INTO sync_enrolled_projects (project) VALUES ('legacy-proj');
	`, obsHash, DefaultSyncTargetKey)
	if err != nil {
		_ = db.Close()
		t.Fatalf("seed legacy db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	cfg := mustDefaultConfig(t)
	cfg.DataDir = dataDir

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store after enrolled legacy state: %v", err)
	}

	var beforeRepair int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&beforeRepair); err != nil {
		_ = s.Close()
		t.Fatalf("count mutations before deferred repair: %v", err)
	}
	if beforeRepair != 0 {
		_ = s.Close()
		t.Fatalf("Store.New repaired journal before synchronization: got %d mutations", beforeRepair)
	}
	if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
		_ = s.Close()
		t.Fatalf("ensure enrolled sync journal: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		_ = s.Close()
		t.Fatalf("list pending after repair: %v", err)
	}
	if len(mutations) != 3 {
		_ = s.Close()
		t.Fatalf("expected 3 repaired mutations, got %d", len(mutations))
	}

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil {
		_ = s.Close()
		t.Fatalf("get sync state after repair: %v", err)
	}
	if state.LastEnqueuedSeq != 3 {
		_ = s.Close()
		t.Fatalf("expected last_enqueued_seq 3 after deferred repair, got %d", state.LastEnqueuedSeq)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close repaired store: %v", err)
	}

	s, err = New(cfg)
	if err != nil {
		t.Fatalf("reopen repaired store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&count); err != nil {
		t.Fatalf("count repaired mutations after reopen: %v", err)
	}
	if count != 3 {
		t.Fatalf("expected repair to stay idempotent across reopen, got %d sync mutations", count)
	}
}

func TestEnrollProjectEmptyNameReturnsError(t *testing.T) {
	s := newTestStore(t)

	if err := s.EnrollProject(""); err == nil {
		t.Fatal("expected error when enrolling empty project name")
	}
}

func TestUnenrollProjectBasic(t *testing.T) {
	s := newTestStore(t)

	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	// Unenroll.
	if err := s.UnenrollProject("engram"); err != nil {
		t.Fatalf("unenroll: %v", err)
	}

	// Should be gone.
	enrolled, err := s.IsProjectEnrolled("engram")
	if err != nil {
		t.Fatalf("is enrolled after unenroll: %v", err)
	}
	if enrolled {
		t.Fatal("expected project to be unenrolled")
	}

	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(projects) != 0 {
		t.Fatalf("expected 0 enrolled projects after unenroll, got %d", len(projects))
	}
}

func TestUnenrollProjectIdempotent(t *testing.T) {
	s := newTestStore(t)

	// Unenroll a project that was never enrolled — should not error.
	if err := s.UnenrollProject("nonexistent"); err != nil {
		t.Fatalf("unenroll non-enrolled project should be idempotent: %v", err)
	}
}

func TestUnenrollProjectEmptyNameReturnsError(t *testing.T) {
	s := newTestStore(t)

	if err := s.UnenrollProject(""); err == nil {
		t.Fatal("expected error when unenrolling empty project name")
	}
}

func TestIsProjectEnrolledReturnsFalseForUnknown(t *testing.T) {
	s := newTestStore(t)

	enrolled, err := s.IsProjectEnrolled("unknown-project")
	if err != nil {
		t.Fatalf("is enrolled: %v", err)
	}
	if enrolled {
		t.Fatal("expected false for unknown project")
	}
}

func TestListEnrolledProjectsEmpty(t *testing.T) {
	s := newTestStore(t)

	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list enrolled projects: %v", err)
	}
	if projects != nil {
		t.Fatalf("expected nil for empty list, got %v", projects)
	}
}

func TestListEnrolledProjectsAlphabeticalOrder(t *testing.T) {
	s := newTestStore(t)

	// Enroll in non-alphabetical order.
	for _, p := range []string{"zebra", "alpha", "mango"} {
		if err := s.EnrollProject(p); err != nil {
			t.Fatalf("enroll %q: %v", p, err)
		}
	}

	projects, err := s.ListEnrolledProjects()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(projects) != 3 {
		t.Fatalf("expected 3 projects, got %d", len(projects))
	}
	expected := []string{"alpha", "mango", "zebra"}
	for i, ep := range projects {
		if ep.Project != expected[i] {
			t.Fatalf("position %d: expected %q, got %q", i, expected[i], ep.Project)
		}
	}
}

func TestSyncMutationProjectColumnExists(t *testing.T) {
	s := newTestStore(t)

	// Verify the project column exists on sync_mutations by inserting a row.
	_, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		DefaultSyncTargetKey, "session", "test-key", SyncOpUpsert, `{"project":"myproj"}`, SyncSourceLocal, "myproj",
	)
	if err != nil {
		t.Fatalf("insert sync_mutation with project: %v", err)
	}

	// Read it back and verify project is populated.
	var project string
	if err := s.db.QueryRow(`SELECT project FROM sync_mutations WHERE entity_key = ?`, "test-key").Scan(&project); err != nil {
		t.Fatalf("scan project: %v", err)
	}
	if project != "myproj" {
		t.Fatalf("expected project 'myproj', got %q", project)
	}
}

func TestSyncMutationProjectBackfill(t *testing.T) {
	s := newTestStore(t)

	// Insert a mutation that simulates a pre-migration row (project is empty, but payload has it).
	// The backfill runs during schema init, so we test it by inserting directly then re-running.
	// Since the store already ran migrations, let's verify backfill logic by inserting a new row
	// with empty project and manually running the backfill.
	_, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
		 VALUES (?, ?, ?, ?, ?, ?, '')`,
		DefaultSyncTargetKey, "observation", "backfill-key", SyncOpUpsert, `{"project":"backfilled"}`, SyncSourceLocal,
	)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	// Run the backfill manually.
	_, err = s.db.Exec(`
		UPDATE sync_mutations
		SET project = COALESCE(json_extract(payload, '$.project'), '')
		WHERE project = '' AND payload != ''
	`)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}

	var project string
	if err := s.db.QueryRow(`SELECT project FROM sync_mutations WHERE entity_key = ?`, "backfill-key").Scan(&project); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if project != "backfilled" {
		t.Fatalf("expected backfilled project 'backfilled', got %q", project)
	}
}

func TestSyncMutationProjectBackfillFromSessionID(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "sess-backfill", "derived-proj", "/tmp/derived"); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	_, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
		 VALUES (?, ?, ?, ?, ?, ?, '')`,
		DefaultSyncTargetKey, SyncEntityObservation, "obs-backfill-session", SyncOpDelete, `{"sync_id":"obs-backfill-session","session_id":"sess-backfill","deleted":true,"hard_delete":true}`, SyncSourceLocal,
	)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	// Same SQL used by migrate() for legacy rows that have empty project but include session metadata.
	_, err = s.db.Exec(`
		UPDATE sync_mutations
		SET project = COALESCE((
			SELECT sessions.project
			FROM sessions
			WHERE sessions.id = json_extract(sync_mutations.payload, '$.session_id')
		), '')
		WHERE project = ''
		  AND payload != ''
		  AND ifnull(json_extract(payload, '$.session_id'), '') != ''
	`)
	if err != nil {
		t.Fatalf("backfill from session_id: %v", err)
	}

	var project string
	if err := s.db.QueryRow(`SELECT project FROM sync_mutations WHERE entity_key = ?`, "obs-backfill-session").Scan(&project); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if project != "derived-proj" {
		t.Fatalf("expected session-derived project 'derived-proj', got %q", project)
	}
}

func TestListPendingSyncMutationsIncludesProject(t *testing.T) {
	s := newTestStore(t)

	// Enroll the project so mutations are visible in ListPendingSyncMutations.
	if err := s.EnrollProject("my-project"); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	if err := s.CreateSession("proj-session", "my-project", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	_, err := s.AddObservation(AddObservationParams{
		SessionID: "proj-session",
		Type:      "decision",
		Title:     "Test obs",
		Content:   "Content",
		Project:   "my-project",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}

	// There should be mutations (session create + observation create at minimum).
	if len(mutations) == 0 {
		t.Fatal("expected at least one pending mutation")
	}

	// Phase 3: Verify the Project field is populated at enqueue time.
	foundProject := false
	for _, m := range mutations {
		if m.Project == "my-project" {
			foundProject = true
			break
		}
	}
	if !foundProject {
		t.Fatal("expected at least one mutation with project='my-project'")
	}
}

func TestMaxPendingSyncMutationSeq(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("enrolled"); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	const target = "cloud:high-water-test"
	for _, key := range []string{target, "cloud:other-high-water"} {
		if _, err := s.db.Exec(`INSERT INTO sync_state (target_key, lifecycle, last_enqueued_seq, updated_at) VALUES (?, 'idle', 0, datetime('now'))`, key); err != nil {
			t.Fatalf("insert sync state %s: %v", key, err)
		}
	}
	insert := func(key, targetKey, project, ackedAt, disposition string) int64 {
		t.Helper()
		var acked any
		if ackedAt != "" {
			acked = ackedAt
		}
		result, err := s.db.Exec(`INSERT INTO sync_mutations
			(target_key, entity, entity_key, op, payload, source, project, acked_at, disposition)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, targetKey, SyncEntityObservation, key,
			SyncOpUpsert, `{}`, SyncSourceLocal, project, acked, disposition)
		if err != nil {
			t.Fatalf("insert %s: %v", key, err)
		}
		seq, err := result.LastInsertId()
		if err != nil {
			t.Fatalf("sequence %s: %v", key, err)
		}
		return seq
	}
	check := func(targetKey string, want int64) {
		t.Helper()
		got, err := s.MaxPendingSyncMutationSeq(targetKey)
		if err != nil || got != want {
			t.Fatalf("MaxPendingSyncMutationSeq(%q) = %d, %v; want %d", targetKey, got, err, want)
		}
	}
	check(target, 0)
	insert("other-target", "cloud:other-high-water", "", "", "pending")
	global := insert("global", target, "", "", "pending")
	insert("un-enrolled", target, "not-enrolled", "", "pending")
	insert("acked", target, "enrolled", "2025-01-01T00:00:00Z", "pending")
	insert("quarantined", target, "enrolled", "", "quarantined")
	eligible := insert("enrolled", target, "enrolled", "", "pending")
	if _, err := s.db.Exec(`UPDATE sync_state SET last_enqueued_seq = 0 WHERE target_key = ?`, target); err != nil {
		t.Fatalf("stale sync state: %v", err)
	}
	check(target, eligible)
	check("cloud:other-high-water", 1)
	if _, err := s.db.Exec(`UPDATE sync_mutations SET acked_at = ? WHERE seq = ?`, "2025-01-01T00:00:00Z", eligible); err != nil {
		t.Fatalf("ack eligible: %v", err)
	}
	check(target, global)
}

func TestCountPendingNonEnrolledSyncMutations(t *testing.T) {
	s := newTestStore(t)

	if err := s.EnrollProject("enrolled-project"); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	for i, project := range []string{"alpha", "alpha", "beta", "enrolled-project"} {
		if _, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey,
			SyncEntityObservation,
			fmt.Sprintf("key-%s-%d", project, i),
			SyncOpUpsert,
			`{}`,
			SyncSourceLocal,
			project,
		); err != nil {
			t.Fatalf("insert mutation for %s: %v", project, err)
		}
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, '')`,
		DefaultSyncTargetKey, SyncEntityObservation, "global-key", SyncOpUpsert, `{}`, SyncSourceLocal,
	); err != nil {
		t.Fatalf("insert global mutation: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, acked_at) VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'))`,
		DefaultSyncTargetKey, SyncEntityObservation, "acked-alpha", SyncOpUpsert, `{}`, SyncSourceLocal, "alpha",
	); err != nil {
		t.Fatalf("insert acked mutation: %v", err)
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, 'idle', datetime('now'))`, "cloud:other"); err != nil {
		t.Fatalf("insert other sync state: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"cloud:other", SyncEntityObservation, "other-target-alpha", SyncOpUpsert, `{}`, SyncSourceLocal, "alpha",
	); err != nil {
		t.Fatalf("insert other target mutation: %v", err)
	}

	counts, err := s.CountPendingNonEnrolledSyncMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("count pending non-enrolled: %v", err)
	}
	want := []PendingSyncMutationProjectCount{{Project: "alpha", Count: 2}, {Project: "beta", Count: 1}}
	if len(counts) != len(want) {
		t.Fatalf("expected %d counts, got %#v", len(want), counts)
	}
	for i := range want {
		if counts[i] != want[i] {
			t.Fatalf("count[%d]: expected %#v, got %#v", i, want[i], counts[i])
		}
	}
}

// ─── Phase 3: extractProjectFromPayload ──────────────────────────────────────

func TestExtractProjectFromSessionPayload(t *testing.T) {
	p := syncSessionPayload{ID: "s1", Project: "acme"}
	got := extractProjectFromPayload(p)
	if got != "acme" {
		t.Fatalf("expected 'acme', got %q", got)
	}
}

func TestExtractProjectFromObservationPayload(t *testing.T) {
	proj := "obs-project"
	p := syncObservationPayload{SyncID: "obs-1", Project: &proj}
	got := extractProjectFromPayload(p)
	if got != "obs-project" {
		t.Fatalf("expected 'obs-project', got %q", got)
	}
}

func TestExtractProjectFromObservationPayloadNil(t *testing.T) {
	p := syncObservationPayload{SyncID: "obs-1", Project: nil}
	got := extractProjectFromPayload(p)
	if got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
}

func TestExtractProjectFromPromptPayload(t *testing.T) {
	proj := "prompt-project"
	p := syncPromptPayload{SyncID: "p1", Project: &proj}
	got := extractProjectFromPayload(p)
	if got != "prompt-project" {
		t.Fatalf("expected 'prompt-project', got %q", got)
	}
}

func TestExtractProjectFromPromptPayloadNil(t *testing.T) {
	p := syncPromptPayload{SyncID: "p1", Project: nil}
	got := extractProjectFromPayload(p)
	if got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
}

func TestExtractProjectFromUnknownPayloadFallback(t *testing.T) {
	// Unknown struct with a project field — uses JSON fallback.
	p := struct {
		Project string `json:"project"`
		Other   string `json:"other"`
	}{Project: "fallback-proj", Other: "x"}
	got := extractProjectFromPayload(p)
	if got != "fallback-proj" {
		t.Fatalf("expected 'fallback-proj', got %q", got)
	}
}

func TestExtractProjectFromPayloadWithoutProjectField(t *testing.T) {
	// Unknown struct without a project field — returns empty.
	p := struct {
		Name string `json:"name"`
	}{Name: "test"}
	got := extractProjectFromPayload(p)
	if got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
}

// ─── Phase 3: enqueueSyncMutationTx populates project column ────────────────

func TestEnqueueSyncMutationPopulatesProjectFromSessionPayload(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "enqueued-project")
	if err := s.CreateSession("enq-session", "enqueued-project", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// CreateSession enqueues a sync mutation internally. Check the project column.
	var project string
	err := s.db.QueryRow(
		`SELECT project FROM sync_mutations WHERE entity = ? AND entity_key = ?`,
		SyncEntitySession, "enq-session",
	).Scan(&project)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if project != "enqueued-project" {
		t.Fatalf("expected project='enqueued-project', got %q", project)
	}
}

func TestEnqueueSyncMutationPopulatesProjectFromObservationPayload(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "obs-proj")
	if err := s.CreateSession("obs-enq", "obs-proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	_, err := s.AddObservation(AddObservationParams{
		SessionID: "obs-enq",
		Type:      "decision",
		Title:     "Test",
		Content:   "Content",
		Project:   "obs-proj",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	// Check the observation mutation's project column.
	var project string
	err = s.db.QueryRow(
		`SELECT project FROM sync_mutations WHERE entity = ? ORDER BY seq DESC LIMIT 1`,
		SyncEntityObservation,
	).Scan(&project)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if project != "obs-proj" {
		t.Fatalf("expected project='obs-proj', got %q", project)
	}
}

func TestEnqueueSyncMutationPopulatesProjectFromPromptPayload(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "prompt-proj")
	if err := s.CreateSession("prompt-enq", "prompt-proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	_, err := s.AddPrompt(AddPromptParams{
		SessionID: "prompt-enq",
		Content:   "What did we do?",
		Project:   "prompt-proj",
	})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	var project string
	err = s.db.QueryRow(
		`SELECT project FROM sync_mutations WHERE entity = ? ORDER BY seq DESC LIMIT 1`,
		SyncEntityPrompt,
	).Scan(&project)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if project != "prompt-proj" {
		t.Fatalf("expected project='prompt-proj', got %q", project)
	}
}

func TestEnqueueSyncMutationUsesProjectScopedTargetKey(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "target-proj")
	if err := s.CreateSession("target-session", "target-proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	state, err := s.GetSyncState(syncTargetKeyForProject("target-proj"))
	if err != nil {
		t.Fatalf("get project-scoped sync state: %v", err)
	}
	if state.Lifecycle != SyncLifecyclePending {
		t.Fatalf("expected project-scoped lifecycle pending, got %q", state.Lifecycle)
	}
	if state.LastEnqueuedSeq == 0 {
		t.Fatal("expected project-scoped sync state to track last_enqueued_seq")
	}
}

// ─── Phase 4: ListPendingSyncMutations enrollment filtering ──────────────────

func TestListPendingFiltersNonEnrolledProjects(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-enrolled", "enrolled-proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s-not-enrolled", "other-proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Enroll only "enrolled-proj".
	if err := s.EnrollProject("enrolled-proj"); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}

	// Only enrolled-proj mutations should appear.
	for _, m := range mutations {
		if m.Project == "other-proj" {
			t.Fatalf("non-enrolled project 'other-proj' should not appear in pending mutations")
		}
	}

	foundEnrolled := false
	for _, m := range mutations {
		if m.Project == "enrolled-proj" {
			foundEnrolled = true
			break
		}
	}
	if !foundEnrolled {
		t.Fatal("expected enrolled-proj mutations to appear")
	}
}

func TestListPendingReturnsNoMutationsWhenNoneEnrolled(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-no-enroll", "some-proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}

	// No projects enrolled → no mutations (all have project != '').
	if len(mutations) != 0 {
		t.Fatalf("expected 0 mutations when no projects enrolled, got %d", len(mutations))
	}
}

// ─── Phase 4: SkipAckNonEnrolledMutations ────────────────────────────────────

func TestSkipAckNonEnrolledMutationsBasic(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntitySession, "skip-session", SyncOpUpsert, `{"id":"skip-session","project":"skip-proj"}`, SyncSourceLocal, "skip-proj"); err != nil {
		t.Fatalf("seed non-enrolled mutation: %v", err)
	}

	// Do NOT enroll "skip-proj" → the legacy pending mutation is skip-acked.
	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("skip-ack: %v", err)
	}
	if skipped == 0 {
		t.Fatal("expected at least one mutation to be skip-acked")
	}

	// After skip-ack, there should be no pending mutations left.
	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(mutations) != 0 {
		t.Fatalf("expected 0 pending mutations after skip-ack, got %d", len(mutations))
	}
}

func TestSkipAckPreservesEnrolledProjectMutations(t *testing.T) {
	s := newTestStore(t)

	if err := s.EnrollProject("enrolled"); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	if err := s.CreateSession("s-enrolled", "enrolled", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntitySession, "s-not-enrolled", SyncOpUpsert, `{"id":"s-not-enrolled","project":"not-enrolled"}`, SyncSourceLocal, "not-enrolled"); err != nil {
		t.Fatalf("seed non-enrolled mutation: %v", err)
	}

	// Count total pending before skip-ack.
	var totalBefore int
	s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE acked_at IS NULL`).Scan(&totalBefore)

	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("skip-ack: %v", err)
	}
	if skipped == 0 {
		t.Fatal("expected at least one mutation to be skip-acked for 'not-enrolled'")
	}

	// Remaining pending should be only "enrolled" mutations.
	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	for _, m := range mutations {
		if m.Project == "not-enrolled" {
			t.Fatal("skip-acked mutation still appears as pending")
		}
	}
	if len(mutations) == 0 {
		t.Fatal("expected enrolled-project mutations to remain")
	}
}

// ─── Phase 5: Identity-less writes are rejected ──────────────────────────────

func TestIdentitylessSessionCreatesNoMutation(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("global-session", "", "/tmp"); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("identity-less create error = %v, want ErrProjectRequired", err)
	}
	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(mutations) != 0 {
		t.Fatalf("identity-less create left pending mutations: %+v", mutations)
	}
}

func TestSkipAckAfterIdentitylessSessionRejectionHasNoState(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("global-session-2", "", "/tmp"); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("identity-less create error = %v, want ErrProjectRequired", err)
	}
	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("skip-ack: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("expected 0 mutations to be skip-acked after rejection, got %d", skipped)
	}
	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(mutations) != 0 {
		t.Fatalf("identity-less create left pending mutations: %+v", mutations)
	}
}

func TestMixedEnrolledAndRejectedIdentitylessSessions(t *testing.T) {
	s := newTestStore(t)

	if err := s.EnrollProject("enrolled-mix"); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	// Create sessions with enrolled, rejected, and unenrolled project states.
	if err := s.CreateSession("mix-enrolled", "enrolled-mix", "/tmp"); err != nil {
		t.Fatalf("create enrolled session: %v", err)
	}
	if err := s.CreateSession("mix-global", "", "/tmp"); !errors.Is(err, ErrProjectRequired) {
		t.Fatalf("create identity-less session: %v, want ErrProjectRequired", err)
	}
	if err := s.CreateSession("mix-unenrolled", "unenrolled-mix", "/tmp"); err != nil {
		t.Fatalf("create unenrolled session: %v", err)
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}

	// Only enrolled identity-bearing mutations may remain pending.
	var hasEnrolled bool
	for _, m := range mutations {
		if m.Project == "unenrolled-mix" {
			t.Fatal("unenrolled project mutations should not appear")
		}
		if m.Project == "enrolled-mix" {
			hasEnrolled = true
		}
		if m.Project == "" {
			t.Fatal("identity-less mutation should never be enqueued")
		}
	}
	if !hasEnrolled {
		t.Fatal("expected enrolled-mix mutations to appear")
	}
}

// ─── MigrateProject ─────────────────────────────────────────────────────────

func TestMigrateProject(t *testing.T) {
	s := newTestStore(t)
	old, new_ := "old-name", "new-name"

	// Seed data under old project name
	s.CreateSession("s1", old, "/tmp/old")
	s.AddObservation(AddObservationParams{
		SessionID: "s1", Type: "decision", Title: "test obs",
		Content: "some content", Project: old, Scope: "project",
	})
	s.AddPrompt(AddPromptParams{SessionID: "s1", Content: "test prompt", Project: old})

	// Run migration
	result, err := s.MigrateProject(old, new_)
	if err != nil {
		t.Fatalf("MigrateProject: %v", err)
	}
	if !result.Migrated {
		t.Fatal("expected migration to happen")
	}
	if result.ObservationsUpdated != 1 {
		t.Fatalf("expected 1 observation migrated, got %d", result.ObservationsUpdated)
	}
	if result.SessionsUpdated != 1 {
		t.Fatalf("expected 1 session migrated, got %d", result.SessionsUpdated)
	}
	if result.PromptsUpdated != 1 {
		t.Fatalf("expected 1 prompt migrated, got %d", result.PromptsUpdated)
	}

	// Verify old project has no records
	obs, _ := s.RecentObservations(old, "", 10)
	if len(obs) != 0 {
		t.Fatalf("expected 0 observations under old name, got %d", len(obs))
	}

	// Verify new project has the records
	obs, _ = s.RecentObservations(new_, "", 10)
	if len(obs) != 1 {
		t.Fatalf("expected 1 observation under new name, got %d", len(obs))
	}

	// Verify FTS search finds it under new project
	results, _ := s.Search("test obs", SearchOptions{Project: new_, Limit: 10})
	if len(results) != 1 {
		t.Fatalf("expected FTS to find 1 result under new project, got %d", len(results))
	}
}

func TestMigrateProjectNoOp(t *testing.T) {
	s := newTestStore(t)

	// No records under "nonexistent" — should be a no-op
	result, err := s.MigrateProject("nonexistent", "anything")
	if err != nil {
		t.Fatalf("MigrateProject: %v", err)
	}
	if result.Migrated {
		t.Fatal("expected no migration for nonexistent project")
	}
}

func TestMigrateProjectIdempotent(t *testing.T) {
	s := newTestStore(t)
	old, new_ := "old-proj", "new-proj"

	s.CreateSession("s1", old, "/tmp")
	s.AddObservation(AddObservationParams{
		SessionID: "s1", Type: "decision", Title: "test",
		Content: "content", Project: old, Scope: "project",
	})

	// First migration
	r1, err := s.MigrateProject(old, new_)
	if err != nil {
		t.Fatalf("first MigrateProject: %v", err)
	}
	if !r1.Migrated {
		t.Fatal("first migration should migrate")
	}

	// Second migration — no records under old name anymore
	r2, err := s.MigrateProject(old, new_)
	if err != nil {
		t.Fatalf("second MigrateProject: %v", err)
	}
	if r2.Migrated {
		t.Fatal("second migration should be a no-op")
	}
}

// ─── Phase 2: project-name-drift — NormalizeProject, ListProjectNames,
//              ListProjectsWithStats, MergeProjects tests ─────────────────────

func TestNormalizeProjectFunction(t *testing.T) {
	tests := []struct {
		input       string
		wantName    string
		wantWarning bool
	}{
		{"engram", "engram", false},
		{"Engram", "engram", true},
		{"ENGRAM", "engram", true},
		{"  engram  ", "engram", true},
		{"Engram-Memory", "engram-memory", true},
		{"engram--memory", "engram-memory", true},
		{"engram__memory", "engram_memory", true},
		{"", "", false},
		{"already-lower", "already-lower", false},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, warning := NormalizeProject(tc.input)
			if got != tc.wantName {
				t.Errorf("NormalizeProject(%q) name = %q, want %q", tc.input, got, tc.wantName)
			}
			if tc.wantWarning && warning == "" {
				t.Errorf("NormalizeProject(%q) expected a warning, got empty string", tc.input)
			}
			if !tc.wantWarning && warning != "" {
				t.Errorf("NormalizeProject(%q) expected no warning, got %q", tc.input, warning)
			}
		})
	}
}

func TestAddObservationNormalizesProject(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Save with mixed-case project name
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Normalize test",
		Content:   "This should be stored under lowercase project",
		Project:   "Engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}

	// Stored project should be normalized to lowercase
	if obs.Project == nil || *obs.Project != "engram" {
		got := "<nil>"
		if obs.Project != nil {
			got = *obs.Project
		}
		t.Errorf("stored project = %q, want \"engram\"", got)
	}
}

func TestMigrateCreatesLowercaseObservationProjectIndex(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-project-index", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-project-index",
		Type:      "decision",
		Title:     "Legacy project index fixture",
		Content:   "exercise the lowercase project expression",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE observations SET project = 'EnGrAm' WHERE id = ?`, id); err != nil {
		t.Fatalf("seed legacy mixed-case project: %v", err)
	}

	// Drop the new index to model an existing database, then rerun the
	// idempotent migration that must install it.
	if _, err := s.DB().Exec(`DROP INDEX IF EXISTS idx_obs_project_lower`); err != nil {
		t.Fatalf("drop project expression index: %v", err)
	}
	if err := s.migrate(); err != nil {
		t.Fatalf("migrate existing database: %v", err)
	}

	var definition string
	if err := s.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_obs_project_lower'`).Scan(&definition); err != nil {
		t.Errorf("find project expression index: %v", err)
	} else if !strings.Contains(definition, "ON observations(LOWER(project))") {
		t.Errorf("project expression index definition = %q", definition)
	}

	var count int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM observations o WHERE LOWER(o.project) = ?`, "engram").Scan(&count); err != nil {
		t.Fatalf("query legacy project predicate: %v", err)
	}
	if count != 1 {
		t.Fatalf("legacy project predicate returned %d observations, want 1", count)
	}

	rows, err := s.DB().Query(`EXPLAIN QUERY PLAN SELECT o.id FROM observations o WHERE LOWER(o.project) = ?`, "engram")
	if err != nil {
		t.Fatalf("explain lowercase project predicate: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close query plan rows: %v", err)
		}
	}()

	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query plan: %v", err)
	}
	t.Logf("lowercase project query plan: %v", plan)
	if !strings.Contains(strings.Join(plan, "\n"), "idx_obs_project_lower") {
		t.Fatalf("lowercase project predicate did not use idx_obs_project_lower: %v", plan)
	}
}

func TestSearchNormalizesProjectFilter(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Store observation under already-lowercase project
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Search normalize test",
		Content:   "content for project filter normalization",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	// Search with UPPERCASE project filter — should still find the record
	results, err := s.Search("normalize test", SearchOptions{
		Project: "Engram", // intentionally mixed-case
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	if len(results) == 0 {
		t.Fatalf("expected ≥1 result when searching with normalized project filter, got 0")
	}
}

func TestRecentObservationsNormalizesProjectFilter(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Recent obs test",
		Content:   "some content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	// Query with uppercase project name
	obs, err := s.RecentObservations("ENGRAM", "", 10)
	if err != nil {
		t.Fatalf("RecentObservations: %v", err)
	}
	if len(obs) == 0 {
		t.Fatalf("expected ≥1 result with normalized project filter, got 0")
	}
}

func TestCreateSessionNormalizesProject(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-norm", "MyProject", "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	sess, err := s.GetSession("s-norm")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Project != "myproject" {
		t.Errorf("expected project=myproject (normalized), got %q", sess.Project)
	}
}

func TestListProjectNames(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "alpha", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s2", "beta", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s3", "gamma", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	for _, project := range []string{"alpha", "alpha", "beta", "gamma"} {
		sessionID := "s1"
		if project == "beta" {
			sessionID = "s2"
		}
		if project == "gamma" {
			sessionID = "s3"
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: sessionID,
			Type:      "decision",
			Title:     "test " + project,
			Content:   "content for " + project,
			Project:   project,
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add observation: %v", err)
		}
	}

	names, err := s.ListProjectNames()
	if err != nil {
		t.Fatalf("ListProjectNames: %v", err)
	}

	want := map[string]bool{"alpha": true, "beta": true, "gamma": true}
	for _, name := range names {
		if !want[name] {
			t.Errorf("unexpected project name %q in results", name)
		}
		delete(want, name)
	}
	if len(want) > 0 {
		t.Errorf("missing project names: %v", want)
	}
}

func TestListProjectsForCloudEnrollmentIncludesLocalIdentities(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`
		INSERT INTO sessions (id, project, directory) VALUES ('session-only', ' Session Project ', '/tmp');
		INSERT INTO user_prompts (session_id, content, project) VALUES ('session-only', 'prompt', 'Prompt Project');
		INSERT INTO sync_enrolled_projects (project) VALUES ('enrolled-project');
	`); err != nil {
		t.Fatalf("seed cloud enrollment identities: %v", err)
	}
	if err := s.CreateSession("observation-session", "observation-project", "/tmp"); err != nil {
		t.Fatalf("create observation session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "observation-session", Type: "note", Title: "title", Content: "content", Project: "observation-project", Scope: "project"}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	projects, err := s.ListProjectsForCloudEnrollment()
	if err != nil {
		t.Fatalf("list cloud enrollment projects: %v", err)
	}
	want := []string{"enrolled-project", "observation-project", "prompt project", "session project"}
	if !reflect.DeepEqual(projects, want) {
		t.Fatalf("cloud enrollment projects = %v, want %v", projects, want)
	}
}

func TestListProjectsWithStats(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "proj-a", "/work/a"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s2", "proj-b", "/work/b"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Add 3 observations to proj-a
	for i := 0; i < 3; i++ {
		_, err := s.AddObservation(AddObservationParams{
			SessionID: "s1",
			Type:      "decision",
			Title:     "obs a",
			Content:   strings.Repeat("x", i+1), // unique content per obs
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation proj-a: %v", err)
		}
	}

	// Add 1 observation to proj-b
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s2",
		Type:      "decision",
		Title:     "obs b",
		Content:   "content for proj-b",
		Project:   "proj-b",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation proj-b: %v", err)
	}

	stats, err := s.ListProjectsWithStats("")
	if err != nil {
		t.Fatalf("ListProjectsWithStats: %v", err)
	}

	if len(stats) < 2 {
		t.Fatalf("expected ≥2 project stats, got %d", len(stats))
	}

	// Find proj-a and proj-b in results
	statsMap := make(map[string]ProjectStats)
	for _, ps := range stats {
		statsMap[ps.Name] = ps
	}

	if a, ok := statsMap["proj-a"]; !ok {
		t.Error("proj-a not in ListProjectsWithStats results")
	} else {
		if a.ObservationCount != 3 {
			t.Errorf("proj-a: expected 3 observations, got %d", a.ObservationCount)
		}
		if a.SessionCount != 1 {
			t.Errorf("proj-a: expected 1 session, got %d", a.SessionCount)
		}
	}

	if b, ok := statsMap["proj-b"]; !ok {
		t.Error("proj-b not in ListProjectsWithStats results")
	} else {
		if b.ObservationCount != 1 {
			t.Errorf("proj-b: expected 1 observation, got %d", b.ObservationCount)
		}
	}

	// Results should be sorted by observation count descending
	if stats[0].Name != "proj-a" {
		t.Errorf("expected proj-a first (most observations), got %q", stats[0].Name)
	}
}

func TestMergeProjects(t *testing.T) {
	s := newTestStore(t)

	// Set up normalization-equivalent source projects.
	sources := []string{"engram", "Engram"}
	canonical := "engram"

	if err := s.CreateSession("s1", "engram", "/work"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Add observations to each source
	for _, src := range []string{"engram"} {
		for i := 0; i < 2; i++ {
			_, err := s.AddObservation(AddObservationParams{
				SessionID: "s1",
				Type:      "decision",
				Title:     "obs from " + src,
				Content:   strings.Repeat(src, i+1),
				Project:   src,
				Scope:     "project",
			})
			if err != nil {
				t.Fatalf("AddObservation %s: %v", src, err)
			}
		}
	}

	result, err := s.MergeProjects(sources, canonical)
	if err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	if result.Canonical != "engram" {
		t.Errorf("canonical = %q, want \"engram\"", result.Canonical)
	}

	// Equivalent sources are allowed, while the exact canonical source is skipped.
	for _, merged := range result.SourcesMerged {
		if merged == "engram" {
			t.Error("canonical 'engram' should not appear in SourcesMerged")
		}
	}

	// All records remain under "engram".
	obs, err := s.RecentObservations("engram", "", 20)
	if err != nil {
		t.Fatalf("RecentObservations: %v", err)
	}
	if len(obs) != 2 {
		t.Errorf("expected 2 observations under 'engram', got %d", len(obs))
	}

	// An unrelated project name is untouched.
	obsMerged, err := s.RecentObservations("engram-memory", "", 10)
	if err != nil {
		t.Fatalf("RecentObservations engram-memory: %v", err)
	}
	if len(obsMerged) != 0 {
		t.Errorf("expected 0 observations under 'engram-memory' after merge, got %d", len(obsMerged))
	}
}

func TestMergeProjectsIdempotent(t *testing.T) {
	s := newTestStore(t)

	// Merge an equivalent nonexistent source — should not error.
	result, err := s.MergeProjects([]string{"Engram"}, "engram")
	if err != nil {
		t.Fatalf("MergeProjects with nonexistent source: %v", err)
	}
	if result.ObservationsUpdated != 0 {
		t.Errorf("expected 0 observations updated for nonexistent source, got %d", result.ObservationsUpdated)
	}
}

func TestMergeProjectsMarksValidationErrorsInvalid(t *testing.T) {
	s := newTestStore(t)

	cases := []struct {
		name      string
		sources   []string
		canonical string
	}{
		{"empty canonical", []string{"engram"}, " "},
		{"reserved inbox", []string{"ENGRAM"}, "inbox"},
		{"empty source", []string{"engram", " "}, "engram"},
		{"non-normalizing source", []string{"other"}, "engram"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.MergeProjects(tc.sources, tc.canonical)
			if !errors.Is(err, ErrProjectMergeInvalid) {
				t.Fatalf("MergeProjects(%v, %q) error = %v, want ErrProjectMergeInvalid", tc.sources, tc.canonical, err)
			}
		})
	}
}

func TestMergeProjectsCanonicalInSources(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "engram", "/work"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Put some obs under "engram"
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "existing",
		Content:   "existing observation",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	// Sources include the canonical itself — should be silently skipped
	result, err := s.MergeProjects([]string{"engram", "Engram"}, "engram")
	if err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	// Nothing should have been changed (engram and Engram both normalize to "engram" = canonical)
	if result.ObservationsUpdated != 0 {
		t.Errorf("expected 0 observations updated when sources equal canonical, got %d", result.ObservationsUpdated)
	}
	if len(result.SourcesMerged) != 0 {
		t.Errorf("expected empty SourcesMerged when all sources equal canonical, got %v", result.SourcesMerged)
	}
}

func TestMergeProjectsReportsTrimmedLegacySourceWithoutLosingRows(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "legacy-session", "Engram Memory", "/work/engram"); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "legacy-obs", "legacy-session", "decision", "legacy", "legacy content", "Engram Memory", "project", "legacy-hash"); err != nil {
		t.Fatalf("seed legacy observation: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, "legacy-prompt", "legacy-session", "legacy prompt", "Engram Memory"); err != nil {
		t.Fatalf("seed legacy prompt: %v", err)
	}

	result, err := s.MergeProjects([]string{" Engram Memory "}, "engram memory")
	if err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}
	if result.ObservationsUpdated != 1 || result.SessionsUpdated != 1 || result.PromptsUpdated != 1 {
		t.Fatalf("unexpected merge result: %+v", result)
	}
	if len(result.SourcesMerged) != 1 || result.SourcesMerged[0] != "Engram Memory" {
		t.Fatalf("SourcesMerged = %v, want [Engram Memory]", result.SourcesMerged)
	}

	for _, table := range []string{"sessions", "observations", "user_prompts"} {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE project = ?`, "Engram Memory").Scan(&count); err != nil {
			t.Fatalf("count legacy rows in %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s still has %d legacy project rows", table, count)
		}
	}
}

func TestMergeProjectsConsolidatesDeterministicAliasSpellings(t *testing.T) {
	s := newTestStore(t)

	for i, project := range []string{"Engram Memory", "engram memory"} {
		sessionID := fmt.Sprintf("alias-session-%d", i)
		if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, sessionID, project, "/work/engram"); err != nil {
			t.Fatalf("seed alias session %q: %v", project, err)
		}
		if _, err := s.db.Exec(`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, fmt.Sprintf("alias-obs-%d", i), sessionID, "decision", "alias", "alias content", project, "project", fmt.Sprintf("alias-hash-%d", i)); err != nil {
			t.Fatalf("seed alias observation %q: %v", project, err)
		}
		if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, fmt.Sprintf("alias-prompt-%d", i), sessionID, "alias prompt", project); err != nil {
			t.Fatalf("seed alias prompt %q: %v", project, err)
		}
	}

	result, err := s.MergeProjects([]string{"Engram Memory"}, "engram memory")
	if err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}
	if result.ObservationsUpdated != 1 || result.SessionsUpdated != 1 || result.PromptsUpdated != 1 {
		t.Fatalf("unexpected merge result: %+v", result)
	}
}

func TestMergeProjectsAliasVariantsDoNotRewriteCanonicalProject(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "canonical-session", "engram memory", "/work/engram"); err != nil {
		t.Fatalf("seed canonical session: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "source-session", "Engram Memory", "/work/engram"); err != nil {
		t.Fatalf("seed source session: %v", err)
	}

	result, err := s.MergeProjects([]string{"Engram Memory"}, "engram memory")
	if err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}
	if result.SessionsUpdated != 1 {
		t.Fatalf("SessionsUpdated = %d, want 1", result.SessionsUpdated)
	}
	var canonicalRows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE project = ?`, "engram memory").Scan(&canonicalRows); err != nil {
		t.Fatalf("count canonical rows: %v", err)
	}
	if canonicalRows != 2 {
		t.Fatalf("canonical rows = %d, want 2", canonicalRows)
	}
}

func TestMergeProjectsRejectsNonEquivalentSources(t *testing.T) {
	tests := []struct {
		name      string
		source    string
		errorPart string
	}{
		{name: "empty", source: "", errorPart: "must not be empty"},
		{name: "substring", source: "engram-memory", errorPart: "must normalize"},
		{name: "levenshtein", source: "engramm", errorPart: "must normalize"},
		{name: "shared directory", source: "other-project", errorPart: "must normalize"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			if tt.name == "shared directory" {
				if err := s.CreateSession("shared-directory", tt.source, "/shared"); err != nil {
					t.Fatalf("create source session: %v", err)
				}
			}
			if _, err := s.MergeProjects([]string{tt.source}, "engram"); err == nil || !strings.Contains(err.Error(), tt.errorPart) {
				t.Fatalf("MergeProjects error = %v, want normalization rejection", err)
			}
		})
	}
}

func TestExplicitMergePreviewAndApply(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "acmeapi")
	if _, err := s.db.Exec(`UPDATE observations SET deleted_at = datetime('now') WHERE project = 'acmeapi'`); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewExplicitProjectMerge("acmeapi", "acme-api")
	if err != nil {
		t.Fatal(err)
	}
	if preview.ObservationsUpdated != 1 || preview.SessionsUpdated != 1 || preview.PromptsUpdated != 0 || preview.SyncIdentityChanges {
		t.Fatalf("preview = %+v", preview)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE project = 'acmeapi'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("preview mutated source: %d, %v", count, err)
	}
	result, err := s.MergeExplicitProjectVariants([]string{"acmeapi"}, "acme-api")
	if err != nil {
		t.Fatal(err)
	}
	if result.ObservationsUpdated != preview.ObservationsUpdated || result.SessionsUpdated != preview.SessionsUpdated {
		t.Fatalf("preview %+v apply %+v", preview, result)
	}
}

func TestExplicitMergePreviewValidationAndSyncOnly(t *testing.T) {
	s := newTestStore(t)
	for _, pair := range [][2]string{{"absent", "ab-sent"}, {"foo-bar", "foo_bar"}, {"café", "cafe"}, {"same", "same"}} {
		if _, err := s.PreviewExplicitProjectMerge(pair[0], pair[1]); err == nil {
			t.Fatalf("accepted %q -> %q", pair[0], pair[1])
		}
	}
	if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES ('foo-bar')`); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewExplicitProjectMerge("foo-bar", "foo_bar")
	if err != nil {
		t.Fatal(err)
	}
	if !preview.SyncIdentityChanges || preview.ObservationsUpdated != 0 || preview.SessionsUpdated != 0 || preview.PromptsUpdated != 0 {
		t.Fatalf("sync-only preview %+v", preview)
	}
}

func TestExplicitMergePreviewCases(t *testing.T) {
	for _, tc := range []struct {
		name, source, canonical string
		allowed                 bool
	}{
		{"inserted separator", "acmeapi", "acme-api", true},
		{"ASCII space", "plugin obsidian", "plugin-obsidian", true},
		{"tab is not a separator", "plugin\tobsidian", "plugin-obsidian", false},
		{"nonbreaking space is not a separator", "plugin\u00a0obsidian", "plugin-obsidian", false},
		{"unrelated words", "plugin obsidian", "plugin-other", false},
		{"Unicode separator", "caféapi", "café-api", true},
		{"Unicode mismatch", "caféapi", "cafe-api", false},
		{"normalized equal case", "Acme-api", "acme-api", true},
		{"normalized equal spacing", " acme-api ", "acme-api", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			seedLegacyMergeRecords(t, s, tc.source)
			_, err := s.PreviewExplicitProjectMerge(tc.source, tc.canonical)
			if (err == nil) != tc.allowed {
				t.Fatalf("preview %q -> %q error = %v", tc.source, tc.canonical, err)
			}
		})
	}
}

func TestExplicitMergePreviewPendingOnly(t *testing.T) {
	for _, tc := range []struct {
		name, project, payload string
		enrollment             bool
	}{
		{"journal column", "foo-bar", `{"project":"other"}`, false},
		{"payload only", "", `{"project":"foo-bar"}`, false},
		{"enrollment only", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if tc.enrollment {
				if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES ('foo-bar')`); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntitySession, "preview-only", SyncOpUpsert, tc.payload, SyncSourceLocal, tc.project); err != nil {
				t.Fatal(err)
			}
			preview, err := s.PreviewExplicitProjectMerge("foo-bar", "foo_bar")
			if err != nil || !preview.SyncIdentityChanges || preview.ObservationsUpdated != 0 || preview.SessionsUpdated != 0 || preview.PromptsUpdated != 0 {
				t.Fatalf("preview %+v, error %v", preview, err)
			}
			if _, err := s.MergeExplicitProjectVariants([]string{"foo-bar"}, "foo_bar"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExplicitMergePreviewPrompts(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('preview-session', 'other', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES ('preview-prompt', 'preview-session', 'text', 'foo-bar')`); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewExplicitProjectMerge("foo-bar", "foo_bar")
	if err != nil || preview.PromptsUpdated != 1 {
		t.Fatalf("preview %+v, error %v", preview, err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE project = 'foo-bar'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("preview changed prompt: %d, %v", count, err)
	}
	applied, err := s.MergeExplicitProjectVariants([]string{"foo-bar"}, "foo_bar")
	if err != nil || applied.PromptsUpdated != preview.PromptsUpdated {
		t.Fatalf("apply %+v, error %v", applied, err)
	}
}

func TestExplicitMergeProjectsSeparatorVariant(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "foo-bar")
	seedPendingLegacyMutations(t, s, "foo-bar")
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES ('explicit-prompt', 'legacy-session', 'prompt', 'foo-bar')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES ('foo-bar')`); err != nil {
		t.Fatal(err)
	}
	result, err := s.MergeExplicitProjectVariants([]string{"foo-bar"}, "foo_bar")
	if err != nil {
		t.Fatal(err)
	}
	if result.Canonical != "foo_bar" || result.ObservationsUpdated != 1 || result.SessionsUpdated != 1 || result.PromptsUpdated != 1 {
		t.Fatalf("unexpected merge: %+v", result)
	}
	for _, table := range []string{"sessions", "observations", "user_prompts", "sync_enrolled_projects"} {
		var sourceCount, canonicalCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE project = 'foo-bar'`).Scan(&sourceCount); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE project = 'foo_bar'`).Scan(&canonicalCount); err != nil {
			t.Fatal(err)
		}
		if sourceCount != 0 || canonicalCount != 1 {
			t.Fatalf("%s projects: source=%d canonical=%d, want 0 and 1", table, sourceCount, canonicalCount)
		}
	}
	for _, key := range []string{"legacy-session", "legacy-obs"} {
		mutation, ok := pendingMutationsByEntityKey(t, s)[key]
		if !ok || mutation.Project != "foo_bar" || payloadProject(t, mutation.Payload) != "foo_bar" {
			t.Fatalf("stale or missing sync mutation %q: %+v", key, mutation)
		}
	}
}

func TestExplicitMergeProjectsRejectsUnrelatedAndMissing(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "foo-bar")
	for _, source := range []string{"foo-baz", "foo_bar_extra", "bar-foo"} {
		if _, err := s.MergeExplicitProjectVariants([]string{"foo-bar", source}, "foo_bar"); err == nil {
			t.Fatalf("source %q accepted", source)
		}
	}
	if _, err := s.MergeExplicitProjectVariants([]string{"absent-name"}, "absent_name"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing source error = %v", err)
	}
	// The second source is eligible but absent; its failure must roll back the first update.
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('atomic-session', 'foo-bar-baz', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MergeExplicitProjectVariants([]string{"foo-bar-baz", "foo_bar-baz"}, "foo_bar_baz"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("second source error = %v", err)
	}
	var atomicCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE project = 'foo-bar-baz'`).Scan(&atomicCount); err != nil || atomicCount != 1 {
		t.Fatalf("atomic rollback source count = %d, err %v", atomicCount, err)
	}
	for _, table := range []string{"sessions", "observations"} {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE project = 'foo-bar'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s source after rejection = %d, err %v", table, count, err)
		}
	}
}

func TestExplicitMergeProjectsRejectsDifferentUnicodeWithoutMutation(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "café-bar")
	if _, err := s.MergeExplicitProjectVariants([]string{"café-bar"}, "cafà_bar"); err == nil {
		t.Fatal("unrelated Unicode names accepted")
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE project = 'café-bar'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("source observations = %d, err %v", count, err)
	}
	if _, err := s.MergeExplicitProjectVariants([]string{"café-bar"}, "café_bar"); err != nil {
		t.Fatalf("identical Unicode with separator variant rejected: %v", err)
	}
}

func TestExplicitMergeProjectsCanonicalRequiresExistingIdentity(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.MergeExplicitProjectVariants([]string{"missing_name"}, "missing_name"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing canonical source error = %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('canonical-session', 'missing_name', '')`); err != nil {
		t.Fatal(err)
	}
	result, err := s.MergeExplicitProjectVariants([]string{"missing_name"}, "missing_name")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.SourcesMerged) != 0 || result.SessionsUpdated != 0 {
		t.Fatalf("existing canonical identity should be a no-op: %+v", result)
	}
}

func TestExplicitMergeProjectsSyncOnlySources(t *testing.T) {
	for _, tc := range []struct {
		name, project, payload string
		enrollment             bool
	}{
		{name: "pending journal column", project: "foo-bar", payload: `{"project":"foo-bar"}`},
		{name: "pending payload only", project: "", payload: `{"project":"foo-bar"}`},
		{name: "enrollment only", enrollment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if tc.enrollment {
				if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES ('foo-bar')`); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntitySession, "sync-only", SyncOpUpsert, tc.payload, SyncSourceLocal, tc.project); err != nil {
					t.Fatal(err)
				}
			}
			result, err := s.MergeExplicitProjectVariants([]string{"foo-bar"}, "foo_bar")
			if err != nil {
				t.Fatal(err)
			}
			if len(result.SourcesMerged) != 1 || result.SourcesMerged[0] != "foo-bar" {
				t.Fatalf("sync-only source not reported: %+v", result)
			}
			if tc.enrollment {
				var count int
				if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_enrolled_projects WHERE project = 'foo_bar'`).Scan(&count); err != nil || count != 1 {
					t.Fatalf("canonical enrollment = %d, err %v", count, err)
				}
			} else {
				var project, payload string
				if err := s.db.QueryRow(`SELECT project, payload FROM sync_mutations WHERE entity_key = 'sync-only' AND acked_at IS NULL`).Scan(&project, &payload); err != nil {
					t.Fatal(err)
				}
				if project != "foo_bar" || payloadProject(t, payload) != "foo_bar" {
					t.Fatalf("unmigrated journal row: project=%q payload=%q", project, payload)
				}
			}
		})
	}
}

func TestExplicitMergeRejectsReservedInboxWithoutMutation(t *testing.T) {
	for _, method := range []string{"preview", "explicit", "space preview", "space explicit", "strict"} {
		t.Run(method, func(t *testing.T) {
			s := newTestStore(t)
			source := "in-box"
			if strings.HasPrefix(method, "space ") {
				source = "in box"
			}
			if method == "strict" {
				source = "INBOX"
			}
			if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES (?)`, source); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "reserved-session", source, "/reserved"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntitySession, "reserved-test", SyncOpUpsert, `{"project":"`+source+`"}`, SyncSourceLocal, source); err != nil {
				t.Fatal(err)
			}
			var err error
			switch method {
			case "preview", "space preview":
				_, err = s.PreviewExplicitProjectMerge(source, " INBOX ")
			case "explicit", "space explicit":
				_, err = s.MergeExplicitProjectVariants([]string{source}, " INBOX ")
			case "strict":
				_, err = s.MergeProjects([]string{"INBOX"}, " INBOX ")
			}
			if err == nil || !strings.Contains(err.Error(), "reserved inbox") {
				t.Fatalf("expected reserved inbox refusal, got %v", err)
			}
			for _, check := range []struct {
				query string
				args  []any
				want  int
			}{
				{`SELECT COUNT(*) FROM sync_enrolled_projects WHERE project = ?`, []any{source}, 1},
				{`SELECT COUNT(*) FROM sync_enrolled_projects WHERE project = 'inbox'`, nil, 0},
				{`SELECT COUNT(*) FROM sync_enrolled_projects`, nil, 1},
				{`SELECT COUNT(*) FROM sync_mutations WHERE project = ? AND payload = ?`, []any{source, `{"project":"` + source + `"}`}, 1},
				{`SELECT COUNT(*) FROM sync_mutations`, nil, 1},
				{`SELECT COUNT(*) FROM sessions WHERE id = 'reserved-session' AND project = ?`, []any{source}, 1},
				{`SELECT COUNT(*) FROM sessions`, nil, 1},
				{`SELECT COUNT(*) FROM observations`, nil, 0},
				{`SELECT COUNT(*) FROM user_prompts`, nil, 0},
			} {
				var count int
				if err := s.db.QueryRow(check.query, check.args...).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != check.want {
					t.Fatalf("%s: got %d, want %d", check.query, count, check.want)
				}
			}
		})
	}
}

func TestMergeProjectsRejectsSeparatorVariants(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.MergeProjects([]string{"foo-bar"}, "foo_bar"); err == nil || !strings.Contains(err.Error(), "must normalize") {
		t.Fatalf("MergeProjects error = %v, want separator variant rejection", err)
	}
	if _, err := s.MergeProjects([]string{"foo bar"}, "foo-bar"); err == nil || !strings.Contains(err.Error(), "must normalize") {
		t.Fatalf("MergeProjects error = %v, want ASCII-space variant rejection", err)
	}
}

func TestMergeProjectsRejectsMixedSourcesWithoutMutation(t *testing.T) {
	s := newTestStore(t)
	for _, statement := range []string{
		`INSERT INTO sessions (id, project, directory) VALUES ('legacy-session', 'Engram', '/work/engram')`,
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES ('legacy-obs', 'legacy-session', 'decision', 'legacy', 'content', 'Engram', 'project', 'legacy-hash')`,
		`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES ('legacy-prompt', 'legacy-session', 'prompt', 'Engram')`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			t.Fatalf("seed legacy record: %v", err)
		}
	}

	var beforeMutations int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&beforeMutations); err != nil {
		t.Fatalf("count sync mutations before merge: %v", err)
	}
	_, err := s.MergeProjects([]string{"Engram", "engram-memory"}, "engram")
	if err == nil || !strings.Contains(err.Error(), "must normalize") {
		t.Fatalf("MergeProjects error = %v, want normalization rejection", err)
	}

	for _, table := range []string{"sessions", "observations", "user_prompts"} {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE project = 'Engram'`).Scan(&count); err != nil {
			t.Fatalf("count %s legacy records: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("%s legacy records = %d, want 1", table, count)
		}
	}
	var afterMutations int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&afterMutations); err != nil {
		t.Fatalf("count sync mutations after merge: %v", err)
	}
	if afterMutations != beforeMutations {
		t.Fatalf("sync mutations = %d, want %d", afterMutations, beforeMutations)
	}
}

func TestProjectMergeSourceVariantsStayNormalizationEquivalent(t *testing.T) {
	tests := []struct {
		name             string
		rawSource        string
		normalizedSource string
		canonical        string
		want             []string
	}{
		{name: "legacy case spelling", rawSource: "Engram", normalizedSource: "engram", canonical: "engram", want: []string{"Engram"}},
		{name: "whitespace input uses trimmed SQL target", rawSource: " ENGRAM ", normalizedSource: "engram", canonical: "engram", want: []string{"ENGRAM"}},
		{name: "canonical is excluded", rawSource: "engram", normalizedSource: "engram", canonical: "engram", want: nil},
		{name: "non-equivalent source is excluded", rawSource: "foo-bar", normalizedSource: "foo-bar", canonical: "foo_bar", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := projectMergeSourceVariants(tt.rawSource, tt.normalizedSource, tt.canonical)
			if len(got) != len(tt.want) {
				t.Fatalf("variant count = %d, want %d; variants = %v", len(got), len(tt.want), got)
			}
			for i, want := range tt.want {
				if got[i] != want {
					t.Fatalf("variant[%d] = %q, want %q", i, got[i], want)
				}
			}
		})
	}
}

func seedLegacyMergeRecords(t *testing.T, s *Store, project string) {
	t.Helper()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, []any{"legacy-session", project, "/work/engram"}},
		{`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, []any{"legacy-obs", "legacy-session", "decision", "legacy", "content", project, "project", "legacy-hash"}},
	} {
		if _, err := s.db.Exec(statement.query, statement.args...); err != nil {
			t.Fatalf("seed legacy record: %v", err)
		}
	}
}

func seedPendingLegacyMutations(t *testing.T, s *Store, project string) {
	t.Helper()
	sessionPayload := fmt.Sprintf(`{"id":"legacy-session","project":%q,"directory":"/work/engram"}`, project)
	obsPayload := fmt.Sprintf(`{"sync_id":"legacy-obs","session_id":"legacy-session","type":"decision","title":"legacy","content":"content","project":%q,"scope":"project"}`, project)
	for _, row := range []struct {
		entity, entityKey, payload string
	}{
		{SyncEntitySession, "legacy-session", sessionPayload},
		{SyncEntityObservation, "legacy-obs", obsPayload},
	} {
		if _, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey, row.entity, row.entityKey, SyncOpUpsert, row.payload, SyncSourceLocal, project,
		); err != nil {
			t.Fatalf("seed pending legacy mutation: %v", err)
		}
	}
}

func pendingMutationsByEntityKey(t *testing.T, s *Store) map[string]SyncMutation {
	t.Helper()
	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 100)
	if err != nil {
		t.Fatalf("list pending sync mutations: %v", err)
	}
	byKey := make(map[string]SyncMutation, len(mutations))
	for _, mutation := range mutations {
		byKey[mutation.EntityKey] = mutation
	}
	return byKey
}

func payloadProject(t *testing.T, payload string) string {
	t.Helper()
	var decoded struct {
		Project string `json:"project"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode mutation payload %q: %v", payload, err)
	}
	return decoded.Project
}

func TestMergeProjectsMigratesPendingSyncMutationsToCanonicalIdentity(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "Engram")
	seedPendingLegacyMutations(t, s, "Engram")
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll canonical: %v", err)
	}

	if _, err := s.MergeProjects([]string{"Engram"}, "engram"); err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	var legacyPending int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = 'Engram' AND acked_at IS NULL`).Scan(&legacyPending); err != nil {
		t.Fatalf("count legacy pending mutations: %v", err)
	}
	if legacyPending != 0 {
		t.Fatalf("legacy pending mutations = %d, want 0", legacyPending)
	}

	pending := pendingMutationsByEntityKey(t, s)
	for _, entityKey := range []string{"legacy-session", "legacy-obs"} {
		mutation, ok := pending[entityKey]
		if !ok {
			t.Fatalf("pending mutation for %q not deliverable after merge; got %v", entityKey, pending)
		}
		if mutation.Project != "engram" {
			t.Fatalf("mutation %q project = %q, want %q", entityKey, mutation.Project, "engram")
		}
		if got := payloadProject(t, mutation.Payload); got != "engram" {
			t.Fatalf("mutation %q payload project = %q, want %q", entityKey, got, "engram")
		}
	}

	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("SkipAckNonEnrolledMutations: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("skip-acked mutations = %d, want 0 — merged mutations must not vanish from sync", skipped)
	}
}

func TestMergeProjectsDoesNotLetLegacyMutationsSuppressCanonicalBackfill(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "Engram")
	seedPendingLegacyMutations(t, s, "Engram")
	// A second legacy record with no journal coverage at all.
	if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "legacy-session-2", "Engram", "/work/engram"); err != nil {
		t.Fatalf("seed uncovered legacy session: %v", err)
	}
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll canonical: %v", err)
	}

	if _, err := s.MergeProjects([]string{"Engram"}, "engram"); err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	pending := pendingMutationsByEntityKey(t, s)
	for _, entityKey := range []string{"legacy-session", "legacy-obs", "legacy-session-2"} {
		mutation, ok := pending[entityKey]
		if !ok {
			t.Fatalf("no deliverable canonical mutation for %q after merge", entityKey)
		}
		if mutation.Project != "engram" {
			t.Fatalf("mutation %q project = %q, want %q", entityKey, mutation.Project, "engram")
		}
	}

	needs, err := s.projectNeedsBackfill("engram")
	if err != nil {
		t.Fatalf("projectNeedsBackfill: %v", err)
	}
	if needs {
		t.Fatal("canonical project still needs backfill after merge")
	}
}

func TestMergeProjectsCarriesLegacyEnrollmentToCanonical(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "Engram")
	// Legacy enrollment row under the raw spelling, before normalization existed.
	if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES ('Engram')`); err != nil {
		t.Fatalf("seed legacy enrollment: %v", err)
	}

	if _, err := s.MergeProjects([]string{"Engram"}, "engram"); err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	enrolled, err := s.IsProjectEnrolled("engram")
	if err != nil {
		t.Fatalf("IsProjectEnrolled: %v", err)
	}
	if !enrolled {
		t.Fatal("canonical project not enrolled after merge carried legacy enrollment")
	}
	var legacyEnrollment int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_enrolled_projects WHERE project = 'Engram'`).Scan(&legacyEnrollment); err != nil {
		t.Fatalf("count legacy enrollment: %v", err)
	}
	if legacyEnrollment != 0 {
		t.Fatalf("legacy enrollment rows = %d, want 0", legacyEnrollment)
	}
}

func TestMergeProjectsSupersedesLegacyEnrollmentWhenCanonicalEnrolled(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "Engram")
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll canonical: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES ('Engram')`); err != nil {
		t.Fatalf("seed legacy enrollment: %v", err)
	}

	if _, err := s.MergeProjects([]string{"Engram"}, "engram"); err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_enrolled_projects`).Scan(&rows); err != nil {
		t.Fatalf("count enrollment rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("enrollment rows = %d, want 1 (canonical only)", rows)
	}
	enrolled, err := s.IsProjectEnrolled("engram")
	if err != nil {
		t.Fatalf("IsProjectEnrolled: %v", err)
	}
	if !enrolled {
		t.Fatal("canonical project must stay enrolled after merge")
	}
}

func TestMergeProjectsLeavesUnrelatedEnrollmentAndMutationsUntouched(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "Engram")
	if err := s.EnrollProject("other-project"); err != nil {
		t.Fatalf("enroll unrelated project: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		DefaultSyncTargetKey, SyncEntitySession, "other-session", SyncOpUpsert, `{"id":"other-session","project":"other-project"}`, SyncSourceLocal, "other-project",
	); err != nil {
		t.Fatalf("seed unrelated mutation: %v", err)
	}

	if _, err := s.MergeProjects([]string{"Engram"}, "engram"); err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}

	var project, payload string
	if err := s.db.QueryRow(`SELECT project, payload FROM sync_mutations WHERE entity_key = 'other-session'`).Scan(&project, &payload); err != nil {
		t.Fatalf("read unrelated mutation: %v", err)
	}
	if project != "other-project" || payloadProject(t, payload) != "other-project" {
		t.Fatalf("unrelated mutation rewritten: project=%q payload=%q", project, payload)
	}
	enrolled, err := s.IsProjectEnrolled("other-project")
	if err != nil {
		t.Fatalf("IsProjectEnrolled: %v", err)
	}
	if !enrolled {
		t.Fatal("unrelated enrollment must survive the merge")
	}
}

func TestMigrateProjectMigratesSyncIdentityForRename(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if err := s.CreateSession("rename-session", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "rename-session",
		Type:      "decision",
		Title:     "Renamed identity",
		Content:   "Rename must keep sync identity.",
		Project:   "engram",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	result, err := s.MigrateProject("engram", "engram-v2")
	if err != nil {
		t.Fatalf("MigrateProject: %v", err)
	}
	if !result.Migrated {
		t.Fatal("expected migration to happen")
	}

	var stalePending int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = 'engram' AND acked_at IS NULL`).Scan(&stalePending); err != nil {
		t.Fatalf("count stale pending mutations: %v", err)
	}
	if stalePending != 0 {
		t.Fatalf("stale pending mutations under old name = %d, want 0", stalePending)
	}

	pending := pendingMutationsByEntityKey(t, s)
	mutation, ok := pending["rename-session"]
	if !ok {
		t.Fatalf("session mutation not deliverable after rename; got %v", pending)
	}
	if mutation.Project != "engram-v2" {
		t.Fatalf("session mutation project = %q, want %q", mutation.Project, "engram-v2")
	}
	if got := payloadProject(t, mutation.Payload); got != "engram-v2" {
		t.Fatalf("session mutation payload project = %q, want %q", got, "engram-v2")
	}

	oldEnrolled, err := s.IsProjectEnrolled("engram")
	if err != nil {
		t.Fatalf("IsProjectEnrolled old: %v", err)
	}
	newEnrolled, err := s.IsProjectEnrolled("engram-v2")
	if err != nil {
		t.Fatalf("IsProjectEnrolled new: %v", err)
	}
	if oldEnrolled || !newEnrolled {
		t.Fatalf("enrollment after rename: old=%v new=%v, want old=false new=true", oldEnrolled, newEnrolled)
	}

	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("SkipAckNonEnrolledMutations: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("skip-acked mutations = %d, want 0 after rename", skipped)
	}
}

func TestMigrateProjectLeavesCoexistingNormalizedProjectUntouched(t *testing.T) {
	s := newTestStore(t)
	// A legacy row can carry a non-normalized spelling that no current write
	// path produces. Renaming it moves only its own records, so it must not
	// seize the sync identity of the live project stored under the normalized
	// spelling either.
	if err := s.CreateSession("live-session", "engram", "/work/live"); err != nil {
		t.Fatalf("create live session: %v", err)
	}
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll live: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory, started_at) VALUES (?, ?, ?, datetime('now'))`,
		"legacy-session", "Engram", "/work/legacy",
	); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_enrolled_projects (project) VALUES (?)`, "Engram",
	); err != nil {
		t.Fatalf("seed legacy enrollment: %v", err)
	}

	if _, err := s.MigrateProject("Engram", "engram-v2"); err != nil {
		t.Fatalf("MigrateProject: %v", err)
	}

	pending := pendingMutationsByEntityKey(t, s)
	live, ok := pending["live-session"]
	if !ok {
		t.Fatalf("coexisting project mutation missing after rename; got %v", pending)
	}
	if live.Project != "engram" {
		t.Fatalf("coexisting mutation project = %q, want %q", live.Project, "engram")
	}
	if got := payloadProject(t, live.Payload); got != "engram" {
		t.Fatalf("coexisting mutation payload project = %q, want %q", got, "engram")
	}

	stillEnrolled, err := s.IsProjectEnrolled("engram")
	if err != nil {
		t.Fatalf("IsProjectEnrolled coexisting: %v", err)
	}
	if !stillEnrolled {
		t.Fatal("coexisting project lost its enrollment to the rename")
	}

	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("SkipAckNonEnrolledMutations: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("skip-acked mutations = %d, want 0", skipped)
	}
}

func TestMigrateProjectNormalizesNewName(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "old-name", "/tmp/old"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	result, err := s.MigrateProject("old-name", " New--Name ")
	if err != nil {
		t.Fatalf("MigrateProject: %v", err)
	}
	if !result.Migrated || result.SessionsUpdated != 1 {
		t.Fatalf("unexpected migrate result: %+v", result)
	}

	var project string
	if err := s.db.QueryRow(`SELECT project FROM sessions WHERE id = 's1'`).Scan(&project); err != nil {
		t.Fatalf("read migrated session: %v", err)
	}
	if project != "new-name" {
		t.Fatalf("migrated project = %q, want normalized %q", project, "new-name")
	}
}

func TestMergeThenRenameKeepsSyncLifecycle(t *testing.T) {
	s := newTestStore(t)
	seedLegacyMergeRecords(t, s, "Engram")
	seedPendingLegacyMutations(t, s, "Engram")
	if err := s.EnrollProject("engram"); err != nil {
		t.Fatalf("enroll canonical: %v", err)
	}

	if _, err := s.MergeProjects([]string{"Engram"}, "engram"); err != nil {
		t.Fatalf("MergeProjects: %v", err)
	}
	if _, err := s.MigrateProject("engram", "engram-core"); err != nil {
		t.Fatalf("MigrateProject after merge: %v", err)
	}

	pending := pendingMutationsByEntityKey(t, s)
	for _, entityKey := range []string{"legacy-session", "legacy-obs"} {
		mutation, ok := pending[entityKey]
		if !ok {
			t.Fatalf("no deliverable mutation for %q after merge+rename; got %v", entityKey, pending)
		}
		if mutation.Project != "engram-core" {
			t.Fatalf("mutation %q project = %q, want %q", entityKey, mutation.Project, "engram-core")
		}
		if got := payloadProject(t, mutation.Payload); got != "engram-core" {
			t.Fatalf("mutation %q payload project = %q, want %q", entityKey, got, "engram-core")
		}
	}

	enrolled, err := s.IsProjectEnrolled("engram-core")
	if err != nil {
		t.Fatalf("IsProjectEnrolled: %v", err)
	}
	if !enrolled {
		t.Fatal("renamed project must be enrolled after merge+rename")
	}
	skipped, err := s.SkipAckNonEnrolledMutations(DefaultSyncTargetKey)
	if err != nil {
		t.Fatalf("SkipAckNonEnrolledMutations: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("skip-acked mutations = %d, want 0 after merge+rename", skipped)
	}
}

func TestNewLimitsSQLiteConnectionPoolToSingleOpenConnection(t *testing.T) {
	s := newTestStore(t)
	stats := s.db.Stats()
	if stats.MaxOpenConnections != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1", stats.MaxOpenConnections)
	}
}

func TestCountObservationsForProject(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s1", "alpha", "/work/alpha"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// No observations yet — count should be 0
	count, err := s.CountObservationsForProject("alpha")
	if err != nil {
		t.Fatalf("CountObservationsForProject: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0, got %d", count)
	}

	// Add two observations
	for i := 0; i < 2; i++ {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s1",
			Type:      "decision",
			Title:     "obs " + string(rune('A'+i)),
			Content:   "unique content that is definitely unique " + string(rune('A'+i)),
			Project:   "alpha",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
	}

	count, err = s.CountObservationsForProject("alpha")
	if err != nil {
		t.Fatalf("CountObservationsForProject: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2, got %d", count)
	}

	// Different project should return 0
	count, err = s.CountObservationsForProject("beta")
	if err != nil {
		t.Fatalf("CountObservationsForProject for beta: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 for beta, got %d", count)
	}
}

func TestPruneProjectPreservesSoftDeletedObservationSession(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("referenced", "empty-project", "/work"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	observationID, err := s.AddObservation(AddObservationParams{SessionID: "referenced", Type: "note", Title: "deleted", Content: "deleted content", Project: "empty-project", Scope: "project"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if err := s.DeleteObservation(observationID, false); err != nil {
		t.Fatalf("DeleteObservation: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{SessionID: "referenced", Content: "remove me", Project: "empty-project"}); err != nil {
		t.Fatalf("AddPrompt: %v", err)
	}

	result, err := s.PruneProject("empty-project")
	if err != nil {
		t.Fatalf("PruneProject: %v", err)
	}
	if result.PromptsDeleted != 1 || result.SessionsDeleted != 0 {
		t.Fatalf("PruneResult = %+v, want one prompt and no sessions", result)
	}
	var sessions, observations, prompts int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = 'referenced'`).Scan(&sessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ? AND deleted_at IS NOT NULL`, observationID).Scan(&observations); err != nil {
		t.Fatalf("count observations: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE project = 'empty-project'`).Scan(&prompts); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if sessions != 1 || observations != 1 || prompts != 0 {
		t.Fatalf("rows after prune: sessions=%d observations=%d prompts=%d", sessions, observations, prompts)
	}
}

func TestPruneProjectDeletesOnlyUnreferencedSessions(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("referenced", "empty-project", "/work"); err != nil {
		t.Fatalf("CreateSession referenced: %v", err)
	}
	if err := s.CreateSession("unreferenced", "empty-project", "/work"); err != nil {
		t.Fatalf("CreateSession unreferenced: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "referenced", Type: "note", Title: "deleted", Content: "deleted content", Project: "empty-project", Scope: "project"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if err := s.DeleteObservation(id, false); err != nil {
		t.Fatalf("DeleteObservation: %v", err)
	}

	result, err := s.PruneProject("empty-project")
	if err != nil {
		t.Fatalf("PruneProject: %v", err)
	}
	if result.SessionsDeleted != 1 || result.PromptsDeleted != 0 {
		t.Fatalf("PruneResult = %+v, want one session and no prompts", result)
	}
	var referenced, unreferenced int
	_ = s.DB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = 'referenced'`).Scan(&referenced)
	_ = s.DB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = 'unreferenced'`).Scan(&unreferenced)
	if referenced != 1 || unreferenced != 0 {
		t.Fatalf("sessions after prune: referenced=%d unreferenced=%d", referenced, unreferenced)
	}
}

// ─── DeleteSession tests ─────────────────────────────────────────────────────

func TestRecentObservationsOrderByCreatedAtBeforeID(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-recent-created", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	rows := []struct {
		id        int64
		title     string
		createdAt string
	}{
		{id: 100, title: "older-high-id", createdAt: "2025-01-01 00:00:00"},
		{id: 50, title: "newer-low-id", createdAt: "2025-01-02 00:00:00"},
	}
	for _, row := range rows {
		if _, err := s.db.Exec(`INSERT INTO observations (id, sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at)
			VALUES (?, ?, 's-recent-created', 'note', ?, ?, 'proj', 'project', ?, 1, 1, ?, ?)`, row.id, fmt.Sprintf("obs-%d", row.id), row.title, row.title, row.title, row.createdAt, row.createdAt); err != nil {
			t.Fatalf("insert observation %d: %v", row.id, err)
		}
	}

	obs, err := s.RecentObservations("proj", "project", 10)
	if err != nil {
		t.Fatalf("RecentObservations: %v", err)
	}
	if len(obs) < 2 || obs[0].Title != "newer-low-id" || obs[1].Title != "older-high-id" {
		t.Fatalf("expected created_at desc before id desc, got %+v", obs)
	}
}

func TestRecentObservationsSameTimestampTiesByIDDesc(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-recent-tie", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	for _, id := range []int64{10, 20} {
		if _, err := s.db.Exec(`INSERT INTO observations (id, sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at)
			VALUES (?, ?, 's-recent-tie', 'note', ?, ?, 'proj', 'project', ?, 1, 1, '2025-01-01 00:00:00', '2025-01-01 00:00:00')`, id, fmt.Sprintf("obs-tie-%d", id), fmt.Sprintf("tie-%d", id), fmt.Sprintf("tie-%d", id), fmt.Sprintf("hash-%d", id)); err != nil {
			t.Fatalf("insert observation %d: %v", id, err)
		}
	}

	obs, err := s.RecentObservations("proj", "project", 10)
	if err != nil {
		t.Fatalf("RecentObservations: %v", err)
	}
	if len(obs) < 2 || obs[0].ID != 20 || obs[1].ID != 10 {
		t.Fatalf("expected id desc tie-breaker, got %+v", obs)
	}
}

func TestRecentSessionsOrderByLatestCreatedAtDeterministically(t *testing.T) {
	s := newTestStore(t)
	for _, sess := range []struct {
		id        string
		startedAt string
	}{
		{id: "sess-a", startedAt: "2025-01-01 00:00:00"},
		{id: "sess-b", startedAt: "2025-01-01 00:00:00"},
		{id: "sess-c", startedAt: "2025-01-01 00:00:00"},
	} {
		if err := s.CreateSession(sess.id, "proj", "/tmp"); err != nil {
			t.Fatalf("create session %s: %v", sess.id, err)
		}
		if _, err := s.db.Exec(`UPDATE sessions SET started_at = ? WHERE id = ?`, sess.startedAt, sess.id); err != nil {
			t.Fatalf("update session %s: %v", sess.id, err)
		}
	}
	for _, row := range []struct {
		id        int64
		sessionID string
		createdAt string
	}{
		{id: 1, sessionID: "sess-a", createdAt: "2025-01-03 00:00:00"},
		{id: 2, sessionID: "sess-b", createdAt: "2025-01-02 00:00:00"},
		{id: 3, sessionID: "sess-c", createdAt: "2025-01-03 00:00:00"},
	} {
		if _, err := s.db.Exec(`INSERT INTO observations (id, sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at)
			VALUES (?, ?, ?, 'note', ?, ?, 'proj', 'project', ?, 1, 1, ?, ?)`, row.id, fmt.Sprintf("obs-session-%d", row.id), row.sessionID, row.sessionID, row.sessionID, fmt.Sprintf("hash-session-%d", row.id), row.createdAt, row.createdAt); err != nil {
			t.Fatalf("insert observation %d: %v", row.id, err)
		}
	}

	sessions, err := s.RecentSessions("proj", 10)
	if err != nil {
		t.Fatalf("RecentSessions: %v", err)
	}
	if len(sessions) < 3 || sessions[0].ID != "sess-c" || sessions[1].ID != "sess-a" || sessions[2].ID != "sess-b" {
		t.Fatalf("expected latest created_at desc with session id desc tie-breaker, got %+v", sessions)
	}
}

func TestDeleteSession_EmptySession(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-empty", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if err := s.DeleteSession("sess-empty"); err != nil {
		t.Fatalf("expected no error deleting empty session, got: %v", err)
	}

	// Session should be gone.
	sessions, err := s.RecentSessions("proj", 10)
	if err != nil {
		t.Fatalf("recent sessions: %v", err)
	}
	for _, ss := range sessions {
		if ss.ID == "sess-empty" {
			t.Fatal("expected session to be deleted but it still exists")
		}
	}
}

func TestDeleteSession_EnrolledProjectEnqueuesSyncDeleteMutation(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-enrolled", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "sess-enrolled",
		Content:   "prompt should remain",
		Project:   "proj",
	}); err != nil {
		t.Fatalf("add prompt: %v", err)
	}
	if err := s.EnrollProject("proj"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	if err := s.DeleteSession("sess-enrolled"); err != nil {
		t.Fatalf("delete session: %v", err)
	}

	sessions, err := s.RecentSessions("proj", 10)
	if err != nil {
		t.Fatalf("recent sessions: %v", err)
	}
	found := false
	for _, ss := range sessions {
		if ss.ID == "sess-enrolled" {
			found = true
			break
		}
	}
	if found {
		t.Fatal("expected enrolled session to be deleted")
	}

	prompts, err := s.RecentPrompts("proj", 10)
	if err != nil {
		t.Fatalf("recent prompts: %v", err)
	}
	if len(prompts) != 0 {
		t.Fatalf("expected prompt rows to be removed with enrolled delete, got %d", len(prompts))
	}

	mutations, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("list pending mutations: %v", err)
	}
	if len(mutations) == 0 {
		t.Fatal("expected session delete mutation to be enqueued")
	}
	last := mutations[len(mutations)-1]
	if last.Entity != SyncEntitySession || last.EntityKey != "sess-enrolled" || last.Op != SyncOpDelete {
		t.Fatalf("expected final mutation session/delete for sess-enrolled, got %+v", last)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(last.Payload), &payload); err != nil {
		t.Fatalf("decode session delete payload: %v", err)
	}
	if payload["id"] != "sess-enrolled" {
		t.Fatalf("expected delete payload id sess-enrolled, got %#v", payload["id"])
	}
	if payload["project"] != "proj" {
		t.Fatalf("expected delete payload project proj, got %#v", payload["project"])
	}
	if _, ok := payload["deleted_at"]; !ok {
		t.Fatalf("expected delete payload to include deleted_at, got %#v", payload)
	}
}

func TestSupersedeUnenrolledLegacyMutationsPreservesTargetKey(t *testing.T) {
	s := newTestStore(t)
	const project, key, target = "target_project", "target-prompt", "archive"
	for _, targetKey := range []string{DefaultSyncTargetKey, target, syncTargetKeyForProject(project)} {
		if _, err := s.GetSyncState(targetKey); err != nil {
			t.Fatalf("initialize %q state: %v", targetKey, err)
		}
	}
	if _, err := s.DB().Exec(`INSERT INTO prompt_tombstones (sync_id, session_id, project) VALUES (?, ?, ?)`, key, "target-session", project); err != nil {
		t.Fatalf("seed tombstone: %v", err)
	}
	for _, targetKey := range []string{DefaultSyncTargetKey, target} {
		if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, targetKey, SyncEntityPrompt, key, SyncOpUpsert, `{"sync_id":"target-prompt","session_id":"target-session","content":"obsolete","project":"target_project"}`, SyncSourceLocal, project); err != nil {
			t.Fatalf("seed %q mutation: %v", targetKey, err)
		}
	}
	report, err := s.SupersedeUnenrolledLegacyMutations(target, project, true)
	if err != nil || len(report.Actions) != 1 {
		t.Fatalf("supersede report=%+v err=%v", report, err)
	}
	for targetKey, want := range map[string]string{target: SyncMutationDispositionSuperseded, DefaultSyncTargetKey: SyncMutationDispositionPending} {
		var disposition string
		if err := s.DB().QueryRow(`SELECT disposition FROM sync_mutations WHERE target_key = ? AND entity_key = ?`, targetKey, key).Scan(&disposition); err != nil || disposition != want {
			t.Fatalf("target %q disposition=%q err=%v, want %q", targetKey, disposition, err, want)
		}
	}
}

func TestSupersedeUnenrolledLegacyMutationsContract(t *testing.T) {
	s := newTestStore(t)
	const project, key = "contract_project", "contract-prompt"
	for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject(project)} {
		if _, err := s.GetSyncState(targetKey); err != nil {
			t.Fatalf("initialize %q state: %v", targetKey, err)
		}
	}
	if _, err := s.DB().Exec(`INSERT INTO prompt_tombstones (sync_id, session_id, project) VALUES (?, ?, ?)`, key, "contract-session", project); err != nil {
		t.Fatalf("seed tombstone: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntityPrompt, key, SyncOpUpsert, `{"sync_id":"contract-prompt","session_id":"contract-session","content":"obsolete","project":"contract_project"}`, SyncSourceLocal, project); err != nil {
		t.Fatalf("seed mutation: %v", err)
	}
	dryRun, err := s.SupersedeUnenrolledLegacyMutations(DefaultSyncTargetKey, project, false)
	if err != nil || len(dryRun.Actions) != 1 {
		t.Fatalf("dry-run=%+v err=%v", dryRun, err)
	}
	if _, err := s.DB().Exec(`DELETE FROM prompt_tombstones WHERE sync_id = ?`, key); err != nil {
		t.Fatalf("remove delete evidence: %v", err)
	}
	report, err := s.SupersedeUnenrolledLegacyMutations(DefaultSyncTargetKey, project, true)
	if err != nil || len(report.Actions) != 0 {
		t.Fatalf("missing-evidence report=%+v err=%v", report, err)
	}
	var disposition string
	if err := s.DB().QueryRow(`SELECT disposition FROM sync_mutations WHERE entity_key = ?`, key).Scan(&disposition); err != nil || disposition != SyncMutationDispositionPending {
		t.Fatalf("disposition=%q err=%v", disposition, err)
	}
}

func TestCloudUpgradeBlankProjectSessionRepair(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-blank", "project-a", "/tmp/legacy-blank"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, '')`, DefaultSyncTargetKey, SyncEntitySession, "legacy-blank", SyncOpUpsert, `{"id":"legacy-blank","project":"","directory":""}`, SyncSourceLocal); err != nil {
		t.Fatal(err)
	}
	report, err := s.DiagnoseCloudUpgradeLegacyMutations("project-a")
	if err != nil || report.RepairableCount != 1 {
		t.Fatalf("diagnosis=%+v err=%v", report, err)
	}
	if err := s.applyCloudUpgradeLegacyMutationRepairs("project-a"); err != nil {
		t.Fatal(err)
	}
	var project, payload string
	if err := s.db.QueryRow(`SELECT project, payload FROM sync_mutations WHERE entity_key = 'legacy-blank'`).Scan(&project, &payload); err != nil {
		t.Fatal(err)
	}
	var body syncSessionPayload
	if err := decodeSyncPayload([]byte(payload), &body); err != nil {
		t.Fatal(err)
	}
	if project != "project-a" || body.Project != "project-a" || body.Directory != "/tmp/legacy-blank" {
		t.Fatalf("project=%q payload=%+v", project, body)
	}
}

func TestRepairPendingSessionBlankProjectDirectory(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("blank-directory", "project-a", "/tmp/blank-directory"); err != nil {
		t.Fatal(err)
	}
	result, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, '')`, DefaultSyncTargetKey, SyncEntitySession, "blank-directory", SyncOpUpsert, `{"id":"blank-directory"}`, SyncSourceLocal)
	if err != nil {
		t.Fatal(err)
	}
	seq, _ := result.LastInsertId()
	actions, err := s.RepairPendingSessionDirectories("project-a", false)
	if err != nil || len(actions) != 1 || actions[0].Seq != seq {
		t.Fatalf("dry-run=%+v err=%v", actions, err)
	}
	actions, err = s.RepairPendingSessionDirectories("project-a", true)
	if err != nil || len(actions) != 1 {
		t.Fatalf("apply=%+v err=%v", actions, err)
	}
	var project, payload string
	if err := s.db.QueryRow(`SELECT project, payload FROM sync_mutations WHERE seq = ?`, seq).Scan(&project, &payload); err != nil {
		t.Fatal(err)
	}
	var body syncSessionPayload
	if err := decodeSyncPayload([]byte(payload), &body); err != nil {
		t.Fatal(err)
	}
	if project != "project-a" || body.Project != project || body.Directory != "/tmp/blank-directory" {
		t.Fatalf("project=%q body=%+v", project, body)
	}
}

func TestCloudUpgradeBlankProjectSessionOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, key, payload string
		blocked            bool
	}{
		{"other project", "other", `{"id":"other","project":"project-b"}`, false},
		{"conflicting payload", "owned", `{"id":"owned","project":"project-b"}`, true},
		{"missing local session", "missing", `{"id":"missing","project":"project-a"}`, true},
		{"wrong payload id", "owned", `{"id":"different","project":"project-a"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			for _, session := range []struct{ id, project string }{{"owned", "project-a"}, {"other", "project-b"}} {
				if err := s.CreateSession(session.id, session.project, "/tmp/"+session.id); err != nil {
					t.Fatal(err)
				}
			}
			result, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, '')`, DefaultSyncTargetKey, SyncEntitySession, tc.key, SyncOpUpsert, tc.payload, SyncSourceLocal)
			if err != nil {
				t.Fatal(err)
			}
			seq, _ := result.LastInsertId()
			report, err := s.DiagnoseCloudUpgradeLegacyMutations("project-a")
			if err != nil {
				t.Fatal(err)
			}
			expected := 0
			if tc.blocked {
				expected = 1
			}
			if report.BlockedCount != expected {
				t.Fatalf("report=%+v", report)
			}
			if tc.blocked && (len(report.Findings) != 1 || report.Findings[0].Seq != seq || report.Findings[0].EntityKey != tc.key) {
				t.Fatalf("finding=%+v", report.Findings)
			}
			if err := s.applyCloudUpgradeLegacyMutationRepairs("project-a"); err != nil {
				t.Fatal(err)
			}
			var project string
			if err := s.db.QueryRow(`SELECT project FROM sync_mutations WHERE seq = ?`, seq).Scan(&project); err != nil || project != "" {
				t.Fatalf("project=%q err=%v", project, err)
			}
		})
	}
}

func TestQuarantineIrreparableSyncMutationsPreservesJournalAndUnblocksTransport(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("repairable", "project", "/tmp/repairable"); err != nil {
		t.Fatalf("create repairable session: %v", err)
	}
	for _, mutation := range []struct {
		entity, key, op, payload, project string
	}{
		{SyncEntitySession, "poison", SyncOpUpsert, `{"id":"poison"}`, ""},
		{SyncEntitySession, "later", SyncOpDelete, `{"id":"later"}`, ""},
		{SyncEntitySession, "repairable", SyncOpUpsert, `{"id":"repairable"}`, "project"},
	} {
		if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, mutation.entity, mutation.key, mutation.op, mutation.payload, SyncSourceLocal, mutation.project); err != nil {
			t.Fatalf("seed mutation %s: %v", mutation.key, err)
		}
	}
	dryRun, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "", false)
	if err != nil || len(dryRun.Actions) != 2 {
		t.Fatalf("dry-run report=%+v err=%v", dryRun, err)
	}
	var disposition string
	if err := s.db.QueryRow(`SELECT disposition FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&disposition); err != nil || disposition != SyncMutationDispositionPending {
		t.Fatalf("dry-run disposition=%q err=%v", disposition, err)
	}

	report, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "", true)
	if err != nil || len(report.Actions) != 2 {
		t.Fatalf("apply report=%+v err=%v", report, err)
	}
	var payload, reason, evidence string
	var ackedAt, dispositionAt sql.NullString
	if err := s.db.QueryRow(`SELECT payload, disposition, disposition_reason, disposition_evidence, disposition_at, acked_at FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&payload, &disposition, &reason, &evidence, &dispositionAt, &ackedAt); err != nil {
		t.Fatalf("read quarantined mutation: %v", err)
	}
	if payload != `{"id":"poison"}` || disposition != SyncMutationDispositionQuarantined || reason == "" || evidence == "" || !dispositionAt.Valid || ackedAt.Valid {
		t.Fatalf("quarantine did not preserve audit state: payload=%q disposition=%q reason=%q evidence=%q at=%v acked=%v", payload, disposition, reason, evidence, dispositionAt, ackedAt)
	}
	pending, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("transport pending=%+v err=%v", pending, err)
	}
	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastAckedSeq != 0 {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	again, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "", true)
	if err != nil || len(again.Actions) != 0 {
		t.Fatalf("repeat report=%+v err=%v", again, err)
	}
	var repeatedEvidence string
	if err := s.db.QueryRow(`SELECT disposition_evidence FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&repeatedEvidence); err != nil || repeatedEvidence != evidence {
		t.Fatalf("repeat changed evidence=%q err=%v", repeatedEvidence, err)
	}
}

func TestQuarantineIrreparableSyncMutationsQuarantinesEmptyProject(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`
		INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
		VALUES ('cloud', 'session', 'legacy-empty-project', 'upsert', '{"id":"legacy-empty-project","directory":"/tmp/legacy"}', 'local', '')
	`); err != nil {
		t.Fatalf("seed empty-project mutation: %v", err)
	}

	report, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "", true)
	if err != nil || len(report.Actions) != 1 {
		t.Fatalf("quarantine report=%+v err=%v", report, err)
	}
	if !strings.Contains(report.Actions[0].Message, "project must be non-empty and canonical for cloud transport") {
		t.Fatalf("expected actionable project reason, got %+v", report.Actions[0])
	}
	var disposition string
	if err := s.db.QueryRow(`SELECT disposition FROM sync_mutations WHERE entity_key = 'legacy-empty-project'`).Scan(&disposition); err != nil {
		t.Fatalf("read empty-project disposition: %v", err)
	}
	if disposition != SyncMutationDispositionQuarantined {
		t.Fatalf("expected empty-project mutation to be quarantined, got %q", disposition)
	}
}

func TestQuarantineIrreparableSyncMutationsRefreshesAffectedLifecycles(t *testing.T) {
	t.Run("clears stale default and project lifecycle", func(t *testing.T) {
		s := newTestStore(t)
		const payload = `{"id":"poison"}`
		if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES ('cloud', 'session', 'poison', 'upsert', ?, 'local', 'project-a')`, payload); err != nil {
			t.Fatalf("seed poison mutation: %v", err)
		}
		var seq int64
		if err := s.db.QueryRow(`SELECT seq FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&seq); err != nil {
			t.Fatalf("read poison sequence: %v", err)
		}
		if err := s.MarkSyncPending(DefaultSyncTargetKey); err != nil {
			t.Fatalf("mark default pending: %v", err)
		}
		if err := s.MarkSyncPending(syncTargetKeyForProject("project-a")); err != nil {
			t.Fatalf("mark project pending: %v", err)
		}

		report, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true)
		if err != nil || len(report.Actions) != 1 {
			t.Fatalf("apply report=%+v err=%v", report, err)
		}
		var gotSeq int64
		var gotPayload, evidence string
		var ackedAt sql.NullString
		if err := s.db.QueryRow(`SELECT seq, payload, disposition_evidence, acked_at FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&gotSeq, &gotPayload, &evidence, &ackedAt); err != nil {
			t.Fatalf("read quarantined mutation: %v", err)
		}
		if gotSeq != seq || gotPayload != payload || evidence == "" || ackedAt.Valid {
			t.Fatalf("quarantine changed mutation audit data: seq=%d payload=%q evidence=%q acked=%v", gotSeq, gotPayload, evidence, ackedAt)
		}
		for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject("project-a")} {
			state, err := s.GetSyncState(targetKey)
			if err != nil || state.Lifecycle != SyncLifecycleHealthy || state.LastAckedSeq != 0 {
				t.Fatalf("state for %q = %+v, err=%v", targetKey, state, err)
			}
		}

		again, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true)
		if err != nil || len(again.Actions) != 0 {
			t.Fatalf("repeat report=%+v err=%v", again, err)
		}
		var repeatedEvidence string
		if err := s.db.QueryRow(`SELECT disposition_evidence FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&repeatedEvidence); err != nil || repeatedEvidence != evidence {
			t.Fatalf("repeat changed evidence=%q err=%v", repeatedEvidence, err)
		}
	})

	t.Run("preserves pending lifecycle and refreshes only quarantined project", func(t *testing.T) {
		s := newTestStore(t)
		for _, mutation := range []struct{ key, project, payload string }{
			{key: "poison", project: "project-a", payload: `{"id":"poison"}`},
			{key: "pending", project: "project-b", payload: `{"id":"pending","project":"project-b"}`},
		} {
			if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES ('cloud', 'session', ?, 'upsert', ?, 'local', ?)`, mutation.key, mutation.payload, mutation.project); err != nil {
				t.Fatalf("seed %s mutation: %v", mutation.key, err)
			}
		}
		for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject("project-a"), syncTargetKeyForProject("project-b")} {
			if err := s.MarkSyncPending(targetKey); err != nil {
				t.Fatalf("mark %q pending: %v", targetKey, err)
			}
		}

		if _, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true); err != nil {
			t.Fatalf("quarantine project-a: %v", err)
		}
		for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject("project-b")} {
			state, err := s.GetSyncState(targetKey)
			if err != nil || state.Lifecycle != SyncLifecyclePending {
				t.Fatalf("state for %q = %+v, err=%v", targetKey, state, err)
			}
		}
		state, err := s.GetSyncState(syncTargetKeyForProject("project-a"))
		if err != nil || state.Lifecycle != SyncLifecycleHealthy {
			t.Fatalf("affected project state=%+v err=%v", state, err)
		}
	})
}

func TestQuarantineIrreparableSyncMutationsKeepsProjectPendingWhenWorkRemains(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("keep", "project-a", "/work/project-a"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	for _, mutation := range []struct{ key, payload string }{
		{key: "poison", payload: `{"id":"poison"}`},
		{key: "keep", payload: `{"id":"keep","directory":"/work/project-a"}`},
	} {
		if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, 'session', ?, 'upsert', ?, 'local', 'project-a')`, DefaultSyncTargetKey, mutation.key, mutation.payload); err != nil {
			t.Fatalf("seed %s mutation: %v", mutation.key, err)
		}
	}
	for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject("project-a")} {
		if err := s.MarkSyncPending(targetKey); err != nil {
			t.Fatalf("mark %q pending: %v", targetKey, err)
		}
	}

	report, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true)
	if err != nil || len(report.Actions) != 1 || report.Actions[0].EntityKey != "poison" {
		t.Fatalf("apply report=%+v err=%v", report, err)
	}

	// The local journal writes every row under the default `cloud` target key and
	// carries the project in its own column, so the per-project lifecycle refresh
	// must count that key instead of the `cloud:<project>` bookkeeping key.
	for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject("project-a")} {
		state, err := s.GetSyncState(targetKey)
		if err != nil {
			t.Fatalf("state for %q: %v", targetKey, err)
		}
		if state.Lifecycle != SyncLifecyclePending {
			t.Fatalf("quarantine masked pending work for %q: lifecycle=%q", targetKey, state.Lifecycle)
		}
	}
	pendingForProject, err := s.HasPendingSyncMutationsForProject("project-a")
	if err != nil || !pendingForProject {
		t.Fatalf("HasPendingSyncMutationsForProject=%v err=%v", pendingForProject, err)
	}

	// Once the transportable work is acked, quarantining a newly poisoned row must
	// clear the project lifecycle through that same key.
	if _, err := s.db.Exec(`UPDATE sync_mutations SET acked_at = datetime('now') WHERE entity_key = 'keep'`); err != nil {
		t.Fatalf("ack keep mutation: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, 'session', 'poison-2', 'upsert', '{"id":"poison-2"}', 'local', 'project-a')`, DefaultSyncTargetKey); err != nil {
		t.Fatalf("seed second poison mutation: %v", err)
	}
	second, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true)
	if err != nil || len(second.Actions) != 1 || second.Actions[0].EntityKey != "poison-2" {
		t.Fatalf("second quarantine report=%+v err=%v", second, err)
	}
	state, err := s.GetSyncState(syncTargetKeyForProject("project-a"))
	if err != nil || state.Lifecycle != SyncLifecycleHealthy {
		t.Fatalf("project lifecycle should clear once no transportable work remains: %+v err=%v", state, err)
	}
}

func TestQuarantineIrreparableSyncMutationsClearsCloudUpgradeBlockers(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, 'session', 'poison', 'upsert', '{"id":"poison"}', 'local', 'project-a')`, DefaultSyncTargetKey); err != nil {
		t.Fatalf("seed poison mutation: %v", err)
	}

	before, err := s.DiagnoseCloudUpgradeLegacyMutations("project-a")
	if err != nil || before.BlockedCount != 1 {
		t.Fatalf("legacy report before quarantine=%+v err=%v", before, err)
	}

	if _, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true); err != nil {
		t.Fatalf("quarantine: %v", err)
	}

	after, err := s.DiagnoseCloudUpgradeLegacyMutations("project-a")
	if err != nil {
		t.Fatalf("legacy report after quarantine: %v", err)
	}
	if after.BlockedCount != 0 || after.RepairableCount != 0 || len(after.Findings) != 0 {
		t.Fatalf("quarantined mutation still blocks the cloud upgrade: %+v", after)
	}

	// A genuinely irreparable row enqueued afterwards must still block.
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, 'session', 'poison-2', 'upsert', '{"id":"poison-2"}', 'local', 'project-a')`, DefaultSyncTargetKey); err != nil {
		t.Fatalf("seed second poison mutation: %v", err)
	}
	residual, err := s.DiagnoseCloudUpgradeLegacyMutations("project-a")
	if err != nil || residual.BlockedCount != 1 || len(residual.Findings) != 1 || residual.Findings[0].EntityKey != "poison-2" {
		t.Fatalf("new irreparable work must still block: %+v err=%v", residual, err)
	}
}

func TestQuarantineIrreparableSyncMutationsFailsClosed(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES ('cloud', 'session', 'poison', 'upsert', '{"id":"poison"}', 'local', '')`); err != nil {
		t.Fatalf("seed mutation: %v", err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_quarantine BEFORE UPDATE OF disposition ON sync_mutations BEGIN SELECT RAISE(ABORT, 'quarantine blocked'); END`); err != nil {
		t.Fatalf("create reject trigger: %v", err)
	}
	if _, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "", true); err == nil {
		t.Fatal("expected quarantine persistence error")
	}
	var disposition string
	if err := s.db.QueryRow(`SELECT disposition FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&disposition); err != nil || disposition != SyncMutationDispositionPending {
		t.Fatalf("failed quarantine disposition=%q err=%v", disposition, err)
	}
	pending, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil || len(pending) != 1 || pending[0].EntityKey != "poison" {
		t.Fatalf("failed quarantine transport pending=%+v err=%v", pending, err)
	}
}

func TestQuarantineIrreparableSyncMutationsRollsBackWhenLifecycleRefreshFails(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES ('cloud', 'session', 'poison', 'upsert', '{"id":"poison"}', 'local', 'project-a')`); err != nil {
		t.Fatalf("seed mutation: %v", err)
	}
	if err := s.MarkSyncPending(DefaultSyncTargetKey); err != nil {
		t.Fatalf("mark default pending: %v", err)
	}
	if err := s.MarkSyncPending(syncTargetKeyForProject("project-a")); err != nil {
		t.Fatalf("mark project pending: %v", err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_lifecycle_refresh BEFORE UPDATE OF lifecycle ON sync_state BEGIN SELECT RAISE(ABORT, 'lifecycle refresh blocked'); END`); err != nil {
		t.Fatalf("create lifecycle refresh trigger: %v", err)
	}

	if _, err := s.QuarantineIrreparableSyncMutations(DefaultSyncTargetKey, "project-a", true); err == nil {
		t.Fatal("expected lifecycle refresh error")
	}
	var disposition string
	var evidence sql.NullString
	if err := s.db.QueryRow(`SELECT disposition, disposition_evidence FROM sync_mutations WHERE entity_key = 'poison'`).Scan(&disposition, &evidence); err != nil {
		t.Fatalf("read mutation after rollback: %v", err)
	}
	if disposition != SyncMutationDispositionPending || evidence.Valid {
		t.Fatalf("refresh failure did not roll back quarantine: disposition=%q evidence=%v", disposition, evidence)
	}
}

func TestRepairObservationMutationTitles(t *testing.T) {
	seed := func(t *testing.T, content string, mutate func(map[string]json.RawMessage)) (*Store, Observation, SyncMutation, string) {
		t.Helper()
		s := newTestStore(t)
		enrollTestProject(t, s, "project-a")
		if err := s.CreateSession("title-repair", "project-a", "/work/project-a"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		id, err := s.AddObservation(AddObservationParams{SessionID: "title-repair", Type: "bugfix", Title: "original", Content: "original", Project: "project-a", Scope: "project"})
		if err != nil {
			t.Fatalf("add observation: %v", err)
		}
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatalf("get observation: %v", err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET title = '', content = ? WHERE id = ?`, content, id); err != nil {
			t.Fatalf("seed titleless source: %v", err)
		}
		var mutation SyncMutation
		if err := s.db.QueryRow(`SELECT seq, target_key, entity, entity_key, op, payload, source, project, occurred_at, acked_at FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, obs.SyncID).Scan(&mutation.Seq, &mutation.TargetKey, &mutation.Entity, &mutation.EntityKey, &mutation.Op, &mutation.Payload, &mutation.Source, &mutation.Project, &mutation.OccurredAt, &mutation.AckedAt); err != nil {
			t.Fatalf("read mutation: %v", err)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(mutation.Payload), &payload); err != nil {
			t.Fatalf("decode mutation: %v", err)
		}
		payload["title"] = json.RawMessage(`"  "`)
		payload["unknown"] = json.RawMessage(`{"kept":true}`)
		mutate(payload)
		body, _ := json.Marshal(payload)
		if _, err := s.db.Exec(`UPDATE sync_mutations SET payload = ? WHERE seq = ?`, string(body), mutation.Seq); err != nil {
			t.Fatalf("seed frozen payload: %v", err)
		}
		mutation.Payload = string(body)
		return s, *obs, mutation, string(body)
	}

	t.Run("plans and applies an in-place repair", func(t *testing.T) {
		s, obs, mutation, originalPayload := seed(t, "<private>secret</private> First sentence. Second sentence.", func(map[string]json.RawMessage) {})
		var mutationCountBefore int
		if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationCountBefore); err != nil {
			t.Fatalf("count mutations before repair: %v", err)
		}
		plan, err := s.RepairObservationMutationTitles("project-a", false)
		if err != nil || len(plan.Actions) != 1 || plan.Actions[0].Title != "[REDACTED] First sentence." {
			t.Fatalf("plan=%+v err=%v", plan, err)
		}
		var title, payload, disposition string
		var seq int64
		var ackedAt sql.NullString
		if err := s.db.QueryRow(`SELECT title FROM observations WHERE id = ?`, obs.ID).Scan(&title); err != nil || title != "" {
			t.Fatalf("plan changed source title=%q err=%v", title, err)
		}
		if err := s.db.QueryRow(`SELECT seq, payload, acked_at, disposition FROM sync_mutations WHERE seq = ?`, mutation.Seq).Scan(&seq, &payload, &ackedAt, &disposition); err != nil || seq != mutation.Seq || payload != originalPayload || ackedAt.Valid || disposition != SyncMutationDispositionPending {
			t.Fatalf("plan changed mutation seq=%d payload=%q acked=%v disposition=%q err=%v", seq, payload, ackedAt, disposition, err)
		}

		applied, err := s.RepairObservationMutationTitles("project-a", true)
		if err != nil || len(applied.Actions) != 1 {
			t.Fatalf("apply=%+v err=%v", applied, err)
		}
		if err := s.db.QueryRow(`SELECT title FROM observations WHERE id = ?`, obs.ID).Scan(&title); err != nil || title != applied.Actions[0].Title {
			t.Fatalf("source title=%q err=%v", title, err)
		}
		if err := s.db.QueryRow(`SELECT payload, acked_at, disposition FROM sync_mutations WHERE seq = ?`, mutation.Seq).Scan(&payload, &ackedAt, &disposition); err != nil || ackedAt.Valid || disposition != SyncMutationDispositionPending {
			t.Fatalf("mutation state payload=%q acked=%v disposition=%q err=%v", payload, ackedAt, disposition, err)
		}
		var mutationCountAfter int
		if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&mutationCountAfter); err != nil || mutationCountAfter != mutationCountBefore {
			t.Fatalf("mutation count after repair=%d before=%d err=%v", mutationCountAfter, mutationCountBefore, err)
		}
		var repaired map[string]json.RawMessage
		_ = json.Unmarshal([]byte(payload), &repaired)
		if string(repaired["unknown"]) != `{"kept":true}` || ValidateSyncMutationPayload(mutation.Entity, mutation.Op, payload, mutation.EntityKey).ReasonCode != "" {
			t.Fatalf("repaired payload=%s", payload)
		}
		var ftsCount int
		if err := s.db.QueryRow(`SELECT count(*) FROM observations_fts WHERE observations_fts MATCH 'REDACTED'`).Scan(&ftsCount); err != nil || ftsCount != 1 {
			t.Fatalf("fts count=%d err=%v", ftsCount, err)
		}
		if again, err := s.RepairObservationMutationTitles("project-a", true); err != nil || len(again.Actions) != 0 {
			t.Fatalf("repeat=%+v err=%v", again, err)
		}
	})

	for _, tc := range []struct {
		name, content string
		mutate        func(map[string]json.RawMessage)
		want          int
	}{
		{"additional missing field", "content", func(p map[string]json.RawMessage) { p["scope"] = json.RawMessage(`""`) }, 0},
		{"empty content", "", func(map[string]json.RawMessage) {}, 0},
		{"unicode sentence", "  日本語の文章です。 Second sentence.", func(map[string]json.RawMessage) {}, 1},
		{"rune safe truncation", strings.Repeat("界", 301), func(map[string]json.RawMessage) {}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := seed(t, tc.content, tc.mutate)
			report, err := s.RepairObservationMutationTitles("project-a", false)
			if err != nil || len(report.Actions) != tc.want {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			if tc.name == "unicode sentence" && report.Actions[0].Title != "日本語の文章です。" {
				t.Fatalf("unicode title=%q", report.Actions[0].Title)
			}
			if tc.name == "rune safe truncation" && utf8.RuneCountInString(report.Actions[0].Title) != 303 {
				t.Fatalf("truncated title=%q", report.Actions[0].Title)
			}
		})
	}

	t.Run("skips ineligible observations without mutation", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(t *testing.T, s *Store, obs Observation, mutation SyncMutation)
		}{
			{
				name: "missing payload sync ID",
				mutate: func(t *testing.T, s *Store, _ Observation, mutation SyncMutation) {
					t.Helper()
					var payload map[string]json.RawMessage
					if err := json.Unmarshal([]byte(mutation.Payload), &payload); err != nil {
						t.Fatalf("decode payload: %v", err)
					}
					delete(payload, "sync_id")
					body, err := json.Marshal(payload)
					if err != nil {
						t.Fatalf("encode payload: %v", err)
					}
					if _, err := s.db.Exec(`UPDATE sync_mutations SET payload = ? WHERE seq = ?`, string(body), mutation.Seq); err != nil {
						t.Fatalf("remove payload sync ID: %v", err)
					}
				},
			},
			{
				name: "mismatched payload sync ID",
				mutate: func(t *testing.T, s *Store, _ Observation, mutation SyncMutation) {
					t.Helper()
					if _, err := s.db.Exec(`UPDATE sync_mutations SET payload = json_set(payload, '$.sync_id', 'other-observation') WHERE seq = ?`, mutation.Seq); err != nil {
						t.Fatalf("mismatch payload sync ID: %v", err)
					}
				},
			},
			{
				name: "payload project mismatch",
				mutate: func(t *testing.T, s *Store, _ Observation, mutation SyncMutation) {
					t.Helper()
					if _, err := s.db.Exec(`UPDATE sync_mutations SET payload = json_set(payload, '$.project', 'project-b') WHERE seq = ?`, mutation.Seq); err != nil {
						t.Fatalf("mismatch payload project: %v", err)
					}
				},
			},
			{
				name: "mutation project mismatch",
				mutate: func(t *testing.T, s *Store, _ Observation, mutation SyncMutation) {
					t.Helper()
					if _, err := s.db.Exec(`UPDATE sync_mutations SET project = 'project-b' WHERE seq = ?`, mutation.Seq); err != nil {
						t.Fatalf("mismatch mutation project: %v", err)
					}
				},
			},
			{
				name: "soft-deleted observation",
				mutate: func(t *testing.T, s *Store, obs Observation, _ SyncMutation) {
					t.Helper()
					if _, err := s.db.Exec(`UPDATE observations SET deleted_at = datetime('now') WHERE id = ?`, obs.ID); err != nil {
						t.Fatalf("soft-delete observation: %v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, obs, mutation, _ := seed(t, "Recovered title. More detail.", func(map[string]json.RawMessage) {})
				tc.mutate(t, s, obs, mutation)

				var title, payload string
				var deletedAt sql.NullString
				if err := s.db.QueryRow(`SELECT title, deleted_at FROM observations WHERE id = ?`, obs.ID).Scan(&title, &deletedAt); err != nil {
					t.Fatalf("read source before repair: %v", err)
				}
				if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, mutation.Seq).Scan(&payload); err != nil {
					t.Fatalf("read mutation before repair: %v", err)
				}

				report, err := s.RepairObservationMutationTitles("project-a", true)
				if err != nil || len(report.Actions) != 0 {
					t.Fatalf("report=%+v err=%v", report, err)
				}

				var repairedTitle, repairedPayload string
				var repairedDeletedAt sql.NullString
				if err := s.db.QueryRow(`SELECT title, deleted_at FROM observations WHERE id = ?`, obs.ID).Scan(&repairedTitle, &repairedDeletedAt); err != nil {
					t.Fatalf("read source after repair: %v", err)
				}
				if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, mutation.Seq).Scan(&repairedPayload); err != nil {
					t.Fatalf("read mutation after repair: %v", err)
				}
				if repairedTitle != title || repairedPayload != payload || repairedDeletedAt != deletedAt {
					t.Fatalf("ineligible repair mutated source title=%q payload=%q deleted_at=%v; want title=%q payload=%q deleted_at=%v", repairedTitle, repairedPayload, repairedDeletedAt, title, payload, deletedAt)
				}
			})
		}
	})

	t.Run("planning does not commit", func(t *testing.T) {
		s, _, _, _ := seed(t, "Recovered title. More detail.", func(map[string]json.RawMessage) {})

		originalCommit := s.hooks.commit
		commitAttempts := 0
		s.hooks.commit = func(tx *sql.Tx) error {
			commitAttempts++
			return originalCommit(tx)
		}
		t.Cleanup(func() { s.hooks.commit = originalCommit })

		report, err := s.RepairObservationMutationTitles("project-a", false)
		if err != nil {
			t.Fatalf("plan repair: %v", err)
		}
		if commitAttempts != 0 || len(report.Actions) != 1 {
			t.Fatalf("commit attempts=%d report=%+v", commitAttempts, report)
		}
	})

	t.Run("reports only actions from the successful apply retry", func(t *testing.T) {
		s, _, _, _ := seed(t, "Recovered title. More detail.", func(map[string]json.RawMessage) {})
		oldBackoffs := sqliteWriteRetryBackoffs
		sqliteWriteRetryBackoffs = []time.Duration{0}
		t.Cleanup(func() { sqliteWriteRetryBackoffs = oldBackoffs })

		originalCommit := s.hooks.commit
		commitAttempts := 0
		s.hooks.commit = func(tx *sql.Tx) error {
			commitAttempts++
			if commitAttempts == 1 {
				return errors.New("database is locked")
			}
			return originalCommit(tx)
		}
		t.Cleanup(func() { s.hooks.commit = originalCommit })

		report, err := s.RepairObservationMutationTitles("project-a", true)
		if err != nil {
			t.Fatalf("apply after retry: %v", err)
		}
		if commitAttempts != 2 || len(report.Actions) != 1 {
			t.Fatalf("commit attempts=%d report=%+v", commitAttempts, report)
		}
	})

	t.Run("applies a Unicode blank source title", func(t *testing.T) {
		s, obs, _, _ := seed(t, "Recovered title. More detail.", func(map[string]json.RawMessage) {})
		if _, err := s.db.Exec(`UPDATE observations SET title = ? WHERE id = ?`, "\u2003", obs.ID); err != nil {
			t.Fatalf("seed Unicode blank title: %v", err)
		}
		report, err := s.RepairObservationMutationTitles("project-a", true)
		if err != nil || len(report.Actions) != 1 || report.Actions[0].Title != "Recovered title." {
			t.Fatalf("report=%+v err=%v", report, err)
		}
	})

	t.Run("repairs every pending upsert for one observation", func(t *testing.T) {
		s, obs, mutation, _ := seed(t, "Recovered title. More detail.", func(map[string]json.RawMessage) {})
		if err := s.EnrollProject("project-a"); err != nil {
			t.Fatalf("enroll project: %v", err)
		}
		result, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, mutation.TargetKey, mutation.Entity, mutation.EntityKey, mutation.Op, mutation.Payload, mutation.Source, mutation.Project)
		if err != nil {
			t.Fatalf("insert second frozen payload: %v", err)
		}
		secondSeq, err := result.LastInsertId()
		if err != nil {
			t.Fatalf("read second sequence: %v", err)
		}
		plan, err := s.RepairObservationMutationTitles("project-a", false)
		if err != nil || len(plan.Actions) != 2 || plan.Actions[0].Seq != mutation.Seq || plan.Actions[1].Seq != secondSeq {
			t.Fatalf("plan=%+v err=%v", plan, err)
		}
		applied, err := s.RepairObservationMutationTitles("project-a", true)
		if err != nil || !reflect.DeepEqual(applied.Actions, plan.Actions) {
			t.Fatalf("apply=%+v plan=%+v err=%v", applied, plan, err)
		}
		pending, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
		if err != nil {
			t.Fatalf("list pending mutations: %v", err)
		}
		var repaired []SyncMutation
		for _, pendingMutation := range pending {
			if pendingMutation.EntityKey == obs.SyncID {
				repaired = append(repaired, pendingMutation)
			}
		}
		if len(repaired) != 2 || repaired[0].Seq != mutation.Seq || repaired[1].Seq != secondSeq || ValidateSyncMutationPayload(repaired[0].Entity, repaired[0].Op, repaired[0].Payload, repaired[0].EntityKey).ReasonCode != "" || ValidateSyncMutationPayload(repaired[1].Entity, repaired[1].Op, repaired[1].Payload, repaired[1].EntityKey).ReasonCode != "" {
			t.Fatalf("repaired pending mutations=%+v", repaired)
		}
	})

	t.Run("rolls back both writes", func(t *testing.T) {
		s, obs, mutation, _ := seed(t, "Repair me.", func(map[string]json.RawMessage) {})
		if _, err := s.db.Exec(`CREATE TRIGGER reject_title_repair BEFORE UPDATE OF payload ON sync_mutations BEGIN SELECT RAISE(ABORT, 'payload blocked'); END`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		if _, err := s.RepairObservationMutationTitles("project-a", true); err == nil {
			t.Fatal("expected repair failure")
		}
		var title, payload string
		if err := s.db.QueryRow(`SELECT title FROM observations WHERE id = ?`, obs.ID).Scan(&title); err != nil || title != "" {
			t.Fatalf("source rollback title=%q err=%v", title, err)
		}
		if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, mutation.Seq).Scan(&payload); err != nil || !strings.Contains(payload, `"title":"  "`) {
			t.Fatalf("mutation rollback payload=%q err=%v", payload, err)
		}
	})
}

// seedCurrentTitleRepair keeps a valid local projection but freezes a stale journal title.
func seedCurrentTitleRepair(t *testing.T, s *Store, n int) (Observation, int64) {
	t.Helper()
	title := fmt.Sprintf("  Current title %d \t", n)
	id, err := s.AddObservation(AddObservationParams{SessionID: "current-title", Type: "bugfix", Title: title, Content: fmt.Sprintf("Different content %d.", n), Project: "project-a", Scope: "project"})
	if err != nil {
		t.Fatal(err)
	}
	// Capture trims titles; seed a padded legacy projection explicitly.
	if _, err := s.db.Exec(`UPDATE observations SET title = ? WHERE id = ?`, title, id); err != nil {
		t.Fatal(err)
	}
	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err := s.db.QueryRow(`SELECT seq FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, obs.SyncID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, seq).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		t.Fatal(err)
	}
	switch n % 3 {
	case 0:
		delete(fields, "title")
	case 1:
		fields["title"] = json.RawMessage(`""`)
	case 2:
		fields["title"] = json.RawMessage(`" \t\u2003"`)
	}
	fields["unknown"] = json.RawMessage(`{"nested":[9007199254740993,{"keep":true}]}`)
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sync_mutations SET payload = ? WHERE seq = ?`, string(body), seq); err != nil {
		t.Fatal(err)
	}
	return *obs, seq
}

func currentTitleRepairStore(t *testing.T) *Store {
	t.Helper()
	s := newTestStore(t)
	enrollTestProject(t, s, "project-a")
	// Sessions may be shared by observations owned by a different project.
	if err := s.CreateSession("current-title", "session-project", "/work/shared"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRepairObservationMutationTitlesCurrentLocalBatch(t *testing.T) {
	s := currentTitleRepairStore(t)
	observations := make([]Observation, 13)
	sequences := make([]int64, 13)
	payloads := make([]string, 13)
	for i := range observations {
		observations[i], sequences[i] = seedCurrentTitleRepair(t, s, i)
		if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, sequences[i]).Scan(&payloads[i]); err != nil {
			t.Fatal(err)
		}
	}
	var countBefore int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&countBefore); err != nil {
		t.Fatal(err)
	}
	// Even an UPDATE that writes the same title is forbidden for a valid source.
	if _, err := s.db.Exec(`CREATE TRIGGER forbid_source_update BEFORE UPDATE ON observations BEGIN SELECT RAISE(ABORT, 'valid source must not be updated'); END`); err != nil {
		t.Fatal(err)
	}
	plan, err := s.RepairObservationMutationTitles("project-a", false)
	if err != nil || len(plan.Actions) != 13 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	for i, obs := range observations {
		var payload string
		if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, sequences[i]).Scan(&payload); err != nil || payload != payloads[i] {
			t.Fatalf("preview changed payload: %q err=%v", payload, err)
		}
		if plan.Actions[i].Seq != sequences[i] || plan.Actions[i].Title != obs.Title {
			t.Fatalf("action=%+v source=%+v", plan.Actions[i], obs)
		}
	}
	applied, err := s.RepairObservationMutationTitles("project-a", true)
	if err != nil || !reflect.DeepEqual(applied.Actions, plan.Actions) {
		t.Fatalf("apply=%+v err=%v", applied, err)
	}
	for i, obs := range observations {
		after, err := s.GetObservation(obs.ID)
		if err != nil || !reflect.DeepEqual(*after, obs) {
			t.Fatalf("source changed: before=%+v after=%+v err=%v", obs, after, err)
		}
		var payload, source, disposition string
		var seq int64
		var ack sql.NullString
		if err := s.db.QueryRow(`SELECT seq, payload, source, disposition, acked_at FROM sync_mutations WHERE seq = ?`, sequences[i]).Scan(&seq, &payload, &source, &disposition, &ack); err != nil {
			t.Fatal(err)
		}
		if seq != sequences[i] || source != SyncSourceLocal || disposition != SyncMutationDispositionPending || ack.Valid {
			t.Fatalf("delivery changed: seq=%d source=%q disposition=%q ack=%v", seq, source, disposition, ack)
		}
		var beforeFields, afterFields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payloads[i]), &beforeFields); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(payload), &afterFields); err != nil {
			t.Fatal(err)
		}
		var title string
		if err := json.Unmarshal(afterFields["title"], &title); err != nil || title != obs.Title {
			t.Fatalf("title=%q err=%v", title, err)
		}
		delete(beforeFields, "title")
		delete(afterFields, "title")
		if !reflect.DeepEqual(beforeFields, afterFields) {
			t.Fatalf("non-title fields changed: before=%s after=%s", payloads[i], payload)
		}
		if validation := ValidateSyncMutationPayload(SyncEntityObservation, SyncOpUpsert, payload, obs.SyncID); validation.ReasonCode != "" {
			t.Fatalf("still invalid: %+v", validation)
		}
	}
	var countAfter int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations`).Scan(&countAfter); err != nil || countAfter != countBefore {
		t.Fatalf("count=%d want=%d err=%v", countAfter, countBefore, err)
	}
	if again, err := s.RepairObservationMutationTitles("project-a", true); err != nil || len(again.Actions) != 0 {
		t.Fatalf("repeat=%+v err=%v", again, err)
	}
}

func TestRepairObservationMutationTitlesCurrentLocalEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, sql, project string
		want               int
	}{
		{"local", "", "project-a", 1},
		{"legacy payload project", `UPDATE sync_mutations SET payload = json_set(payload, '$.project', '') WHERE seq = ?`, "project-a", 1},
		{"legacy outer project unscoped", `UPDATE sync_mutations SET project = '', payload = json_set(payload, '$.project', '') WHERE seq = ?`, "", 1},
		{"legacy outer not discovered by scoped query", `UPDATE sync_mutations SET project = '' WHERE seq = ?`, "project-a", 0},
		{"remote", `UPDATE sync_mutations SET source = 'remote' WHERE seq = ?`, "project-a", 0},
		{"import", `UPDATE sync_mutations SET source = 'import' WHERE seq = ?`, "project-a", 0},
		{"wrong target", `UPDATE sync_mutations SET target_key = 'other' WHERE seq = ?`, "project-a", 0},
		{"acked", `UPDATE sync_mutations SET acked_at = datetime('now') WHERE seq = ?`, "project-a", 0},
		{"nonpending", `UPDATE sync_mutations SET disposition = 'quarantined' WHERE seq = ?`, "project-a", 0},
		{"delete", `UPDATE sync_mutations SET op = 'delete' WHERE seq = ?`, "project-a", 0},
		{"valid payload title", `UPDATE sync_mutations SET payload = json_set(payload, '$.title', 'already valid') WHERE seq = ?`, "project-a", 0},
		{"malformed", `UPDATE sync_mutations SET payload = '{' WHERE seq = ?`, "project-a", 0},
		{"missing content", `UPDATE sync_mutations SET payload = json_remove(payload, '$.content') WHERE seq = ?`, "project-a", 0},
		{"missing sync ID", `UPDATE sync_mutations SET payload = json_remove(payload, '$.sync_id') WHERE seq = ?`, "project-a", 0},
		{"wrong sync ID", `UPDATE sync_mutations SET payload = json_set(payload, '$.sync_id', 'other') WHERE seq = ?`, "project-a", 0},
		{"missing row", `UPDATE sync_mutations SET entity_key = 'absent', payload = json_set(payload, '$.sync_id', 'absent') WHERE seq = ?`, "project-a", 0},
		{"wrong session", `UPDATE sync_mutations SET payload = json_set(payload, '$.session_id', 'other') WHERE seq = ?`, "project-a", 0},
		{"wrong scope", `UPDATE sync_mutations SET payload = json_set(payload, '$.scope', 'personal') WHERE seq = ?`, "project-a", 0},
		{"wrong payload project", `UPDATE sync_mutations SET payload = json_set(payload, '$.project', 'other') WHERE seq = ?`, "project-a", 0},
		{"wrong outer project", `UPDATE sync_mutations SET project = 'other' WHERE seq = ?`, "", 0},
		{"unattributed row", `UPDATE observations SET project = '' WHERE sync_id = (SELECT entity_key FROM sync_mutations WHERE seq = ?)`, "project-a", 0},
		{"deleted row", `UPDATE observations SET deleted_at = datetime('now') WHERE sync_id = (SELECT entity_key FROM sync_mutations WHERE seq = ?)`, "project-a", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := currentTitleRepairStore(t)
			obs, seq := seedCurrentTitleRepair(t, s, 0)
			if tc.name == "wrong target" {
				if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state(target_key) VALUES ('other')`); err != nil {
					t.Fatal(err)
				}
			}
			if tc.sql != "" {
				if _, err := s.db.Exec(tc.sql, seq); err != nil {
					t.Fatal(err)
				}
			}
			before, err := s.GetObservation(obs.ID)
			if err != nil && tc.name != "deleted row" {
				t.Fatal(err)
			}
			var payload string
			if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, seq).Scan(&payload); err != nil {
				t.Fatal(err)
			}
			report, err := s.RepairObservationMutationTitles(tc.project, true)
			if err != nil || len(report.Actions) != tc.want {
				t.Fatalf("report=%+v want=%d err=%v", report, tc.want, err)
			}
			after, err := s.GetObservation(obs.ID)
			if err != nil && tc.name != "deleted row" {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("source changed: before=%+v after=%+v", before, after)
			}
			if tc.want == 0 {
				var afterPayload string
				if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, seq).Scan(&afterPayload); err != nil || afterPayload != payload {
					t.Fatalf("excluded payload changed: %q err=%v", afterPayload, err)
				}
			}
		})
	}
}

func TestRepairObservationMutationTitlesCurrentLocalFreshAndRollback(t *testing.T) {
	s := currentTitleRepairStore(t)
	obs, seq := seedCurrentTitleRepair(t, s, 0)
	plan, err := s.RepairObservationMutationTitles("project-a", false)
	if err != nil || len(plan.Actions) != 1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	fresh := "  New current title \t"
	if _, err := s.db.Exec(`UPDATE observations SET title = ? WHERE id = ?`, fresh, obs.ID); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, seq).Scan(&original); err != nil {
		t.Fatal(err)
	}
	commit := s.hooks.commit
	s.hooks.commit = func(*sql.Tx) error { return errors.New("forced commit failure") }
	if _, err := s.RepairObservationMutationTitles("project-a", true); err == nil {
		t.Fatal("expected rollback")
	}
	s.hooks.commit = commit
	var rolledBack string
	if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE seq = ?`, seq).Scan(&rolledBack); err != nil || rolledBack != original {
		t.Fatalf("rollback payload=%q err=%v", rolledBack, err)
	}
	report, err := s.RepairObservationMutationTitles("project-a", true)
	if err != nil || len(report.Actions) != 1 || report.Actions[0].Title != fresh {
		t.Fatalf("fresh apply=%+v err=%v", report, err)
	}
}

func TestDeleteSession_NotFound(t *testing.T) {
	s := newTestStore(t)

	err := s.DeleteSession("does-not-exist")
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got: %v", err)
	}
}

func TestDeleteSession_HasActiveObservations(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-has-obs", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-has-obs",
		Type:      "decision",
		Title:     "some decision",
		Content:   "content",
		Project:   "proj",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	err := s.DeleteSession("sess-has-obs")
	if !errors.Is(err, ErrSessionHasObservations) {
		t.Fatalf("expected ErrSessionHasObservations, got: %v", err)
	}
}

func TestDeleteSession_HasSoftDeletedObservations(t *testing.T) {
	// Even soft-deleted observations must block the session delete
	// to avoid FK constraint violations.
	s := newTestStore(t)

	if err := s.CreateSession("sess-soft", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-soft",
		Type:      "decision",
		Title:     "soft deleted obs",
		Content:   "content",
		Project:   "proj",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	if err := s.DeleteObservation(obsID, false); err != nil {
		t.Fatalf("soft delete observation: %v", err)
	}

	err = s.DeleteSession("sess-soft")
	if !errors.Is(err, ErrSessionHasObservations) {
		t.Fatalf("expected ErrSessionHasObservations for soft-deleted obs, got: %v", err)
	}
}

func TestDeleteSession_DeletesPromptsAlso(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-with-prompts", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "sess-with-prompts",
		Content:   "a prompt",
		Project:   "proj",
	}); err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	if err := s.DeleteSession("sess-with-prompts"); err != nil {
		t.Fatalf("delete session: %v", err)
	}

	prompts, err := s.RecentPrompts("proj", 10)
	if err != nil {
		t.Fatalf("recent prompts: %v", err)
	}
	if len(prompts) != 0 {
		t.Fatalf("expected prompts to be deleted with session, got %d", len(prompts))
	}
}

func TestDeleteSession_FKConstraintFallback(t *testing.T) {
	// Verify that a SQLite FK constraint error on the DELETE FROM sessions
	// statement is translated into ErrSessionHasObservations.
	//
	// SQLite is a single-writer database, so it is not possible to inject an
	// observation from a concurrent connection while the transaction already
	// holds the write lock. Instead we simulate the race by:
	//   1. Pre-inserting an observation directly (bypassing store logic).
	//   2. Mocking the queryIt hook so the COUNT query returns 0 (as if the
	//      observation arrived after the count).
	//   3. Letting DeleteSession proceed; the DELETE FROM sessions then fails
	//      with a real SQLite FK constraint error (SQLITE_CONSTRAINT_FOREIGNKEY).
	s := newTestStore(t)

	if err := s.CreateSession("sess-race", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Insert the observation directly, bypassing the store COUNT guard.
	if _, err := s.db.Exec(`
		INSERT INTO observations
			(session_id, type, title, content, project, scope, created_at, updated_at, sync_id, duplicate_count, revision_count)
		VALUES
			('sess-race', 'decision', 'race obs', 'content', 'proj', 'project',
			 datetime('now'), datetime('now'), 'sync-race-1', 1, 1)`); err != nil {
		t.Fatalf("pre-insert observation: %v", err)
	}

	// Mock queryIt so the COUNT returns 0, simulating the race window where the
	// observation did not exist when the count ran.
	origQueryIt := s.hooks.queryIt
	faked := false
	s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
		if !faked && strings.Contains(query, "COUNT(*)") && strings.Contains(query, "observations WHERE session_id") {
			faked = true
			// Return a scanner that always yields count = 0.
			return &fakeCountScanner{}, nil
		}
		return origQueryIt(db, query, args...)
	}
	defer func() { s.hooks = defaultStoreHooks() }()

	err := s.DeleteSession("sess-race")
	if !errors.Is(err, ErrSessionHasObservations) {
		t.Fatalf("expected ErrSessionHasObservations from FK constraint, got: %v", err)
	}
}

// fakeCountScanner is a rowScanner that yields a single row with value 0,
// used to simulate a COUNT(*) result of zero.
type fakeCountScanner struct {
	done bool
}

func (f *fakeCountScanner) Next() bool {
	if f.done {
		return false
	}
	f.done = true
	return true
}
func (f *fakeCountScanner) Scan(dest ...any) error {
	if len(dest) > 0 {
		if p, ok := dest[0].(*int); ok {
			*p = 0
		}
	}
	return nil
}
func (f *fakeCountScanner) Err() error   { return nil }
func (f *fakeCountScanner) Close() error { return nil }

// ─── DeletePrompt tests ──────────────────────────────────────────────────────

func TestDeletePrompt_Success(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("sess-p", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddPrompt(AddPromptParams{
		SessionID: "sess-p",
		Content:   "delete me",
		Project:   "proj",
	})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	if err := s.DeletePrompt(id); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	prompts, err := s.RecentPrompts("proj", 10)
	if err != nil {
		t.Fatalf("recent prompts: %v", err)
	}
	if len(prompts) != 0 {
		t.Fatalf("expected prompt to be deleted, got %d", len(prompts))
	}
}

func TestDeletePrompt_NotFound(t *testing.T) {
	s := newTestStore(t)

	err := s.DeletePrompt(999999)
	if !errors.Is(err, ErrPromptNotFound) {
		t.Fatalf("expected ErrPromptNotFound, got: %v", err)
	}
}

// ─── ProjectExists tests (Batch 2 — REQ-315) ─────────────────────────────────

func TestProjectExists_EmptyStore(t *testing.T) {
	s := newTestStore(t)

	exists, err := s.ProjectExists("any-project")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Error("expected false on empty store")
	}
}

func TestProjectExists_Known(t *testing.T) {
	s := newTestStore(t)

	// Insert an observation for the target project.
	if err := s.CreateSession("sess-1", "my-project", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-1",
		Type:      "manual",
		Title:     "test",
		Content:   "test content",
		Project:   "my-project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	exists, err := s.ProjectExists("my-project")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Error("expected true for known project with observation")
	}
}

func TestProjectExists_KnownViaSession(t *testing.T) {
	s := newTestStore(t)

	// Only a session, no observations.
	if err := s.CreateSession("sess-only", "session-only-project", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	exists, err := s.ProjectExists("session-only-project")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Error("expected true for project with a session only")
	}
}

func TestProjectExists_KnownViaPrompt(t *testing.T) {
	s := newTestStore(t)

	// Only a prompt, no session or observation.
	if err := s.CreateSession("sess-prompt", "prompt-only-project", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_, err := s.AddPrompt(AddPromptParams{
		SessionID: "sess-prompt",
		Content:   "what is this?",
		Project:   "prompt-only-project",
	})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	exists, err := s.ProjectExists("prompt-only-project")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Error("expected true for project with a prompt only")
	}
}

func TestProjectExists_Unknown(t *testing.T) {
	s := newTestStore(t)

	// Populate with a different project.
	if err := s.CreateSession("sess-other", "other-project", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-other",
		Type:      "manual",
		Title:     "other",
		Content:   "other content",
		Project:   "other-project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	exists, err := s.ProjectExists("does-not-exist")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Error("expected false for unknown project in populated store")
	}
}

// TestProjectExists_KnownViaEnrollmentOnly: a project enrolled via EnrollProject()
// with no observations/sessions/prompts must still be found by ProjectExists (JC1).
func TestProjectExists_KnownViaEnrollmentOnly(t *testing.T) {
	s := newTestStore(t)

	// Enroll a project — no observations, sessions, or prompts.
	if err := s.EnrollProject("enrolled-only-project"); err != nil {
		t.Fatalf("EnrollProject: %v", err)
	}

	exists, err := s.ProjectExists("enrolled-only-project")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Error("enrolled-only-project must be found via sync_enrolled_projects UNION ALL branch")
	}
}

// ─── Doctor diagnostic helpers ───────────────────────────────────────────────

func TestListDiagnosticSessionsScopesByProject(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("manual-save-engram", "engram", "/work/engram"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := s.CreateSession("manual-save-other", "other", "/work/other"); err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}
	sessions, err := s.ListDiagnosticSessions("engram")
	if err != nil {
		t.Fatalf("ListDiagnosticSessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ID != "manual-save-engram" || sessions[0].Name != "manual-save-engram" {
		t.Fatalf("sessions=%+v", sessions)
	}
}

func TestListPendingProjectMutationsAndPayloadValidation(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project) VALUES (?, ?, ?, ?, ?, ?, ?)`, DefaultSyncTargetKey, SyncEntityObservation, "obs-1", SyncOpUpsert, `{"sync_id":"obs-1"}`, SyncSourceLocal, "engram"); err != nil {
		t.Fatalf("insert pending mutation: %v", err)
	}
	mutations, err := s.ListPendingProjectMutations("engram")
	if err != nil {
		t.Fatalf("ListPendingProjectMutations: %v", err)
	}
	if len(mutations) != 1 {
		t.Fatalf("mutations=%+v", mutations)
	}
	validation := ValidateSyncMutationPayload(mutations[0].Entity, mutations[0].Op, mutations[0].Payload, mutations[0].EntityKey)
	if validation.ReasonCode != "sync_mutation_payload_missing_required_fields" {
		t.Fatalf("validation=%+v", validation)
	}
	if strings.Join(validation.MissingFields, ",") != "session_id,type,title,content,scope" {
		t.Fatalf("missing fields=%v", validation.MissingFields)
	}
}

func TestListDiagnosticObservationRequiredFieldsHandlesLegacyNulls(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE observations (id INTEGER PRIMARY KEY, sync_id TEXT, project TEXT, type TEXT, title TEXT, content TEXT, deleted_at TEXT)`); err != nil {
		t.Fatalf("create legacy observations: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO observations (id, sync_id, project, type, title, content) VALUES (1, NULL, 'Project-A', NULL, NULL, NULL)`); err != nil {
		t.Fatalf("insert legacy observation: %v", err)
	}

	findings, err := (&Store{db: db}).ListDiagnosticObservationRequiredFields("")
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings=%+v err=%v", findings, err)
	}
	if got := findings[0]; got.ID != 1 || got.SyncID != "" || got.Project != "project-a" || strings.Join(got.MissingFields, ",") != "type,title,content" {
		t.Fatalf("finding=%+v", got)
	}
}

func TestDiagnosticObservationRequiredFieldsAndTitleRepair(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "project-a")
	if err := s.CreateSession("observation-diagnostic", "project-a", "/work/project-a"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	add := func(t *testing.T, title, content, observationType string) Observation {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{SessionID: "observation-diagnostic", Type: observationType, Title: title, Content: content, Project: "project-a", Scope: "project"})
		if err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
		observation, err := s.GetObservation(id)
		if err != nil {
			t.Fatalf("GetObservation: %v", err)
		}
		return *observation
	}
	titleMissing := add(t, "valid title", "First line. Additional detail.\nSecond line must not become the title.", "decision")
	contentMissing := add(t, "content title", "valid content", "decision")
	typeMissing := add(t, "type title", "valid content", "decision")
	if _, err := s.db.Exec(`UPDATE observations SET title = ? WHERE id = ?`, "\u2003", titleMissing.ID); err != nil {
		t.Fatalf("blank title: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET content = ? WHERE id = ?`, " \t\n", contentMissing.ID); err != nil {
		t.Fatalf("blank content: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET type = ? WHERE id = ?`, "\u2003", typeMissing.ID); err != nil {
		t.Fatalf("blank type: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, titleMissing.SyncID); err != nil {
		t.Fatalf("remove title mutation: %v", err)
	}

	findings, err := s.ListDiagnosticObservationRequiredFields("PROJECT-A")
	if err != nil {
		t.Fatalf("ListDiagnosticObservationRequiredFields: %v", err)
	}
	if len(findings) != 3 {
		t.Fatalf("findings=%+v", findings)
	}
	for i, want := range []struct {
		id      int64
		syncID  string
		missing string
	}{
		{titleMissing.ID, titleMissing.SyncID, "title"},
		{contentMissing.ID, contentMissing.SyncID, "content"},
		{typeMissing.ID, typeMissing.SyncID, "type"},
	} {
		got := findings[i]
		if got.ID != want.id || got.SyncID != want.syncID || got.Project != "project-a" || strings.Join(got.MissingFields, ",") != want.missing {
			t.Fatalf("finding[%d]=%+v, want id=%d sync_id=%q project=project-a missing=%q", i, got, want.id, want.syncID, want.missing)
		}
	}

	dryRun, err := s.RepairObservationSourceTitles("project-a", false)
	if err != nil || len(dryRun.Actions) != 1 || dryRun.Actions[0].ID != titleMissing.ID || dryRun.Actions[0].Title != "First line." {
		t.Fatalf("dry-run=%+v err=%v", dryRun, err)
	}
	var title sql.NullString
	if err := s.db.QueryRow(`SELECT title FROM observations WHERE id = ?`, titleMissing.ID).Scan(&title); err != nil || !title.Valid || title.String != "\u2003" {
		t.Fatalf("dry-run changed title=%v err=%v", title, err)
	}

	applied, err := s.RepairObservationSourceTitles("project-a", true)
	if err != nil || !applied.Applied || applied.BackupPath == "" || !reflect.DeepEqual(applied.Actions, dryRun.Actions) {
		t.Fatalf("apply=%+v dry-run=%+v err=%v", applied, dryRun, err)
	}
	if err := s.db.QueryRow(`SELECT title FROM observations WHERE id = ?`, titleMissing.ID).Scan(&title); err != nil || !title.Valid || title.String != "First line." {
		t.Fatalf("repaired title=%v err=%v", title, err)
	}
	var mutationCount int
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND acked_at IS NULL AND disposition = 'pending'`, SyncEntityObservation, titleMissing.SyncID).Scan(&mutationCount); err != nil || mutationCount != 1 {
		t.Fatalf("canonical mutation count=%d err=%v", mutationCount, err)
	}
	if again, err := s.RepairObservationSourceTitles("project-a", true); err != nil || len(again.Actions) != 0 {
		t.Fatalf("repeat=%+v err=%v", again, err)
	}

	if _, err := s.db.Exec(`UPDATE observations SET title = '' WHERE id = ?`, typeMissing.ID); err != nil {
		t.Fatalf("blank type-missing title: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, typeMissing.SyncID); err != nil {
		t.Fatalf("remove type-missing mutation: %v", err)
	}
	typeOnlyRepair, err := s.RepairObservationSourceTitles("project-a", true)
	if err != nil || len(typeOnlyRepair.Actions) != 1 || typeOnlyRepair.Actions[0].ID != typeMissing.ID {
		t.Fatalf("type-only repair=%+v err=%v", typeOnlyRepair, err)
	}
	var observationType string
	if err := s.db.QueryRow(`SELECT type FROM observations WHERE id = ?`, typeMissing.ID).Scan(&observationType); err != nil || observationType != "\u2003" {
		t.Fatalf("type was fabricated as %q err=%v", observationType, err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND acked_at IS NULL AND disposition = 'pending'`, SyncEntityObservation, typeMissing.SyncID).Scan(&mutationCount); err != nil || mutationCount != 0 {
		t.Fatalf("invalid source emitted mutation count=%d err=%v", mutationCount, err)
	}
}

func TestRepairObservationSourceTitlesRollsBackWhenCanonicalMutationFails(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "project-a")
	if err := s.CreateSession("source-title-rollback", "project-a", "/work/project-a"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "source-title-rollback", Type: "decision", Title: "valid", Content: "Recoverable source title.", Project: "project-a", Scope: "project"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	observation, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET title = '' WHERE id = ?`, id); err != nil {
		t.Fatalf("blank title: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, observation.SyncID); err != nil {
		t.Fatalf("remove mutation: %v", err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_source_repair_mutation BEFORE INSERT ON sync_mutations WHEN NEW.entity = 'observation' BEGIN SELECT RAISE(ABORT, 'mutation blocked'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := s.RepairObservationSourceTitles("project-a", true); err == nil {
		t.Fatal("expected repair failure")
	}
	var title string
	if err := s.db.QueryRow(`SELECT title FROM observations WHERE id = ?`, id).Scan(&title); err != nil || title != "" {
		t.Fatalf("repair was not rolled back title=%q err=%v", title, err)
	}
}

func TestRepairObservationSourceTitlesReconcilesPendingMutations(t *testing.T) {
	for _, tc := range []struct {
		name         string
		pendingOp    string
		wantMutation int
		wantTitle    string
	}{
		{name: "refreshes stale pending upsert", pendingOp: SyncOpUpsert, wantMutation: 1, wantTitle: "Recovered title."},
		{name: "preserves pending delete", pendingOp: SyncOpDelete, wantMutation: 1, wantTitle: "old title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			enrollTestProject(t, s, "project-a")
			if err := s.CreateSession("source-title-pending", "project-a", "/work/project-a"); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			id, err := s.AddObservation(AddObservationParams{SessionID: "source-title-pending", Type: "decision", Title: "old title", Content: "Recovered title.\nDetails.", Project: "project-a", Scope: "project"})
			if err != nil {
				t.Fatalf("AddObservation: %v", err)
			}
			observation, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("GetObservation: %v", err)
			}
			if _, err := s.db.Exec(`UPDATE observations SET title = '' WHERE id = ?`, id); err != nil {
				t.Fatalf("blank title: %v", err)
			}
			if _, err := s.db.Exec(`UPDATE sync_mutations SET op = ? WHERE entity = ? AND entity_key = ?`, tc.pendingOp, SyncEntityObservation, observation.SyncID); err != nil {
				t.Fatalf("set pending mutation op: %v", err)
			}

			if _, err := s.RepairObservationSourceTitles("project-a", true); err != nil {
				t.Fatalf("RepairObservationSourceTitles: %v", err)
			}

			if got := scalarInt(t, s, `SELECT count(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND acked_at IS NULL AND disposition = ?`, SyncEntityObservation, observation.SyncID, SyncMutationDispositionPending); got != tc.wantMutation {
				t.Fatalf("pending mutation count=%d, want %d", got, tc.wantMutation)
			}
			var op, payload string
			if err := s.db.QueryRow(`SELECT op, payload FROM sync_mutations WHERE entity = ? AND entity_key = ? AND acked_at IS NULL AND disposition = ?`, SyncEntityObservation, observation.SyncID, SyncMutationDispositionPending).Scan(&op, &payload); err != nil {
				t.Fatalf("read pending mutation: %v", err)
			}
			if op != tc.pendingOp {
				t.Fatalf("pending op=%q, want %q", op, tc.pendingOp)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(payload), &body); err != nil {
				t.Fatalf("decode pending payload: %v", err)
			}
			if body["title"] != tc.wantTitle {
				t.Fatalf("pending payload title=%q, want %q", body["title"], tc.wantTitle)
			}
		})
	}
}

func TestValidateSyncMutationPayloadRelationRequiresServerFields(t *testing.T) {
	payload := `{"sync_id":"rel-1","source_id":"obs-a","target_id":"obs-b","relation":"conflicts_with","judgment_status":"judged","project":"engram"}`
	validation := ValidateSyncMutationPayload(SyncEntityRelation, SyncOpUpsert, payload, "rel-1")
	if validation.ReasonCode != "sync_mutation_payload_missing_required_fields" {
		t.Fatalf("validation=%+v", validation)
	}
	if strings.Join(validation.MissingFields, ",") != "marked_by_actor,marked_by_kind" {
		t.Fatalf("missing fields=%v", validation.MissingFields)
	}
}

func TestValidateSyncMutationPayloadSessionIdentity(t *testing.T) {
	tests := []struct {
		name        string
		payload     string
		entityKey   string
		wantReason  string
		wantMissing string
	}{
		{name: "blank payload ID", payload: `{"id":" \t","directory":"/tmp"}`, entityKey: "session", wantReason: "sync_mutation_payload_missing_required_fields", wantMissing: "id"},
		{name: "blank entity key", payload: `{"id":"session","directory":"/tmp"}`, entityKey: " \t", wantReason: "sync_mutation_payload_missing_required_fields", wantMissing: "entity_key"},
		{name: "opaque mismatch", payload: `{"id":" session ","directory":"/tmp"}`, entityKey: "session", wantReason: "sync_session_mutation_identity_mismatch"},
		{name: "opaque exact match", payload: `{"id":" session ","directory":"/tmp"}`, entityKey: " session "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			validation := ValidateSyncMutationPayload(SyncEntitySession, SyncOpUpsert, tc.payload, tc.entityKey)
			if validation.ReasonCode != tc.wantReason || strings.Join(validation.MissingFields, ",") != tc.wantMissing {
				t.Fatalf("validation=%+v want reason=%q missing=%q", validation, tc.wantReason, tc.wantMissing)
			}
		})
	}
}

func TestValidateSyncMutationPayloadTreatsWhitespaceEntityKeysAsMissing(t *testing.T) {
	for _, entity := range []string{SyncEntityObservation, SyncEntityPrompt} {
		t.Run(entity, func(t *testing.T) {
			validation := ValidateSyncMutationPayload(entity, SyncOpUpsert, `{"sync_id":"","session_id":"s","type":"decision","title":"title","content":"content","scope":"project"}`, " \t")
			if strings.Join(validation.MissingFields, ",") != "sync_id" || validation.EntityKey != " \t" {
				t.Fatalf("validation=%+v", validation)
			}
			valid := ValidateSyncMutationPayload(entity, SyncOpUpsert, `{"sync_id":"","session_id":"s","type":"decision","title":"title","content":"content","scope":"project"}`, " opaque ")
			if len(valid.MissingFields) != 0 {
				t.Fatalf("opaque key validation=%+v", valid)
			}
		})
	}
}

func TestReadSQLiteLockSnapshotDoesNotMutateApplicationRows(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "engram", "/work/engram"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	var before int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&before); err != nil {
		t.Fatalf("count before: %v", err)
	}
	snapshot, err := s.ReadSQLiteLockSnapshot(context.Background())
	if err != nil {
		t.Fatalf("ReadSQLiteLockSnapshot: %v", err)
	}
	var after int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&after); err != nil {
		t.Fatalf("count after: %v", err)
	}
	if before != after {
		t.Fatalf("session count changed: before=%d after=%d", before, after)
	}
	if snapshot.JournalMode == "" || snapshot.BusyTimeoutMS <= 0 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

// newTestStoreRaw creates a store that runs migrations but skips the startup repair,
// allowing tests to seed data and call repairEnrolledProjectSyncMutations themselves.
func newTestStoreRaw(t *testing.T) *Store {
	t.Helper()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour

	s, err := newWithoutRepair(cfg)
	if err != nil {
		t.Fatalf("new raw store: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}

func TestEnsureEnrolledProjectSyncMutationsRetriesAfterFailure(t *testing.T) {
	s := newTestStore(t)

	calls := 0
	s.repairOperation = func() error {
		calls++
		if calls == 1 {
			return errors.New("repair failed")
		}
		return nil
	}

	if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err == nil || !strings.Contains(err.Error(), "repair failed") {
		t.Fatalf("first ensure error = %v, want repair failure", err)
	}
	if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if err := s.EnsureEnrolledProjectSyncMutations(context.Background()); err != nil {
		t.Fatalf("memoized ensure: %v", err)
	}
	if calls != 2 {
		t.Fatalf("repair calls = %d, want 2 (failed attempt plus successful retry)", calls)
	}
}

func TestEnsureEnrolledProjectSyncMutationsCanceledLeaderSkipsRepair(t *testing.T) {
	s := newTestStore(t)

	calls := 0
	s.repairOperation = func() error {
		calls++
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := s.EnsureEnrolledProjectSyncMutations(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled leader error = %v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("repair calls = %d, want 0", calls)
	}
}

func TestEnsureEnrolledProjectSyncMutationsSharesConcurrentFirstRepair(t *testing.T) {
	s := newTestStore(t)

	started := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	s.repairOperation = func() error {
		calls++
		close(started)
		<-release
		return nil
	}

	const callers = 8
	start := make(chan struct{})
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- s.EnsureEnrolledProjectSyncMutations(context.Background())
		}()
	}
	close(start)
	<-started
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ensure: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("repair calls = %d, want exactly one", calls)
	}
}

func TestEnsureEnrolledProjectSyncMutationsWaiterReceivesSuccessfulInFlightResult(t *testing.T) {
	s := newTestStore(t)
	inFlight := &enrolledProjectRepair{done: make(chan struct{})}

	s.repairMu.Lock()
	s.repairInFlight = inFlight
	s.repairMu.Unlock()

	result := make(chan error, 1)
	go func() { result <- s.EnsureEnrolledProjectSyncMutations(context.Background()) }()

	s.repairMu.Lock()
	close(inFlight.done)
	s.repairMu.Unlock()
	if err := <-result; err != nil {
		t.Fatalf("successful waiter error = %v, want nil", err)
	}
}

func TestEnsureEnrolledProjectSyncMutationsWaiterCanCancel(t *testing.T) {
	s := newTestStore(t)

	started := make(chan struct{})
	release := make(chan struct{})
	s.repairOperation = func() error {
		close(started)
		<-release
		return nil
	}
	leaderDone := make(chan error, 1)
	go func() { leaderDone <- s.EnsureEnrolledProjectSyncMutations(context.Background()) }()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.EnsureEnrolledProjectSyncMutations(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter error = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-leaderDone; err != nil {
		t.Fatalf("leader ensure: %v", err)
	}
}

// countSyncMutations returns the total number of rows in sync_mutations for a project.
func countSyncMutations(t *testing.T, s *Store, project string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE project = ? AND source = ?`,
		project, SyncSourceLocal,
	).Scan(&n); err != nil {
		t.Fatalf("count sync_mutations: %v", err)
	}
	return n
}

// TestRepairIsIdempotentOnAlreadyRepairedStore verifies that calling
// repairEnrolledProjectSyncMutations on a store where all sessions/observations/prompts
// already have corresponding sync_mutations is a no-op (no new mutations added).
func TestRepairIsIdempotentOnAlreadyRepairedStore(t *testing.T) {
	s := newTestStoreRaw(t)

	// Enroll so repair considers this project.
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_enrolled_projects (project) VALUES (?)`, "engram"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	// Create a session and observation via the normal API (which also enqueues mutations).
	if err := s.CreateSession("s-repair-1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-repair-1",
		Type:      "decision",
		Title:     "Title",
		Content:   "Content",
		Project:   "engram",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "s-repair-1",
		Content:   "a prompt",
		Project:   "engram",
	}); err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	// At this point mutations exist for session + observation + prompt.
	before := countSyncMutations(t, s, "engram")
	if before == 0 {
		t.Fatalf("expected mutations to exist before repair; got 0")
	}

	// Run repair — must be idempotent.
	start := time.Now()
	if err := s.repairEnrolledProjectSyncMutations(); err != nil {
		t.Fatalf("repair: %v", err)
	}
	elapsed := time.Since(start)

	after := countSyncMutations(t, s, "engram")
	if after != before {
		t.Fatalf("repair added mutations on an already-repaired store: before=%d after=%d", before, after)
	}
	// Must complete quickly — no busy loop.
	if elapsed > 2*time.Second {
		t.Fatalf("repair took too long (%v); possible busy loop", elapsed)
	}
}

// TestRepairBackfillsMissingMutations verifies that sessions/observations/prompts
// that exist without corresponding sync_mutations are backfilled by repair.
func TestRepairBackfillsMissingMutations(t *testing.T) {
	s := newTestStoreRaw(t)

	// Enroll project.
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_enrolled_projects (project) VALUES (?)`, "engram"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	// Insert a session directly (bypasses mutation enqueue).
	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory, started_at) VALUES (?, ?, ?, datetime('now'))`,
		"s-missing", "engram", "/tmp/engram",
	); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	// Insert an observation directly (bypasses mutation enqueue).
	obsSync := "obs-sync-uuid-001"
	if _, err := s.db.Exec(`
		INSERT INTO observations (session_id, type, title, content, project, scope, normalized_hash,
		                          revision_count, duplicate_count, last_seen_at, updated_at, sync_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, 1, datetime('now'), datetime('now'), ?)`,
		"s-missing", "decision", "T", "C", "engram", "project", hashNormalized("C"), obsSync,
	); err != nil {
		t.Fatalf("insert observation: %v", err)
	}

	// Insert a prompt directly (bypasses mutation enqueue).
	promptSync := "prompt-sync-uuid-001"
	if _, err := s.db.Exec(`
		INSERT INTO user_prompts (session_id, content, project, created_at, sync_id)
		VALUES (?, ?, ?, datetime('now'), ?)`,
		"s-missing", "hello", "engram", promptSync,
	); err != nil {
		t.Fatalf("insert prompt: %v", err)
	}

	// Confirm no mutations exist yet.
	before := countSyncMutations(t, s, "engram")
	if before != 0 {
		t.Fatalf("expected 0 mutations before repair, got %d", before)
	}

	// Run repair.
	if err := s.repairEnrolledProjectSyncMutations(); err != nil {
		t.Fatalf("repair: %v", err)
	}

	// Mutations must now exist for session, observation, and prompt.
	after := countSyncMutations(t, s, "engram")
	if after == 0 {
		t.Fatalf("repair did not backfill any mutations; expected >=3, got 0")
	}

	// Session mutation must exist.
	var sessionMutCount int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND source = ?`,
		SyncEntitySession, "s-missing", SyncSourceLocal,
	).Scan(&sessionMutCount); err != nil {
		t.Fatalf("count session mutations: %v", err)
	}
	if sessionMutCount == 0 {
		t.Fatalf("expected session mutation to be backfilled, got 0")
	}

	// Observation mutation must exist.
	var obsMutCount int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND source = ?`,
		SyncEntityObservation, obsSync, SyncSourceLocal,
	).Scan(&obsMutCount); err != nil {
		t.Fatalf("count observation mutations: %v", err)
	}
	if obsMutCount == 0 {
		t.Fatalf("expected observation mutation to be backfilled, got 0")
	}

	// Prompt mutation must exist.
	var promptMutCount int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND source = ?`,
		SyncEntityPrompt, promptSync, SyncSourceLocal,
	).Scan(&promptMutCount); err != nil {
		t.Fatalf("count prompt mutations: %v", err)
	}
	if promptMutCount == 0 {
		t.Fatalf("expected prompt mutation to be backfilled, got 0")
	}

	t.Run("superseded legacy mutation does not satisfy current source state", func(t *testing.T) {
		const project = "stale_row"
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle) VALUES (?, ?)`, DefaultSyncTargetKey, SyncLifecycleIdle); err != nil {
			t.Fatalf("seed sync state: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, "stale-session", project, "/tmp/stale"); err != nil {
			t.Fatalf("seed stale source: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, disposition) VALUES (?, ?, ?, ?, ?, ?, ?, 'superseded')`, DefaultSyncTargetKey, SyncEntitySession, "stale-session", SyncOpUpsert, `{"id":"stale-session","project":"stale_row","directory":"/tmp/stale"}`, SyncSourceLocal, project); err != nil {
			t.Fatalf("seed superseded legacy mutation: %v", err)
		}
		if err := s.EnrollProject(project); err != nil {
			t.Fatalf("re-enroll stale source: %v", err)
		}
		var pending int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ? AND entity = ? AND entity_key = ? AND op = ? AND disposition = 'pending'`, project, SyncEntitySession, "stale-session", SyncOpUpsert).Scan(&pending); err != nil {
			t.Fatalf("count reconstructed mutation: %v", err)
		}
		if pending != 1 {
			t.Fatalf("pending reconstructed mutations = %d, want 1", pending)
		}
		var superseded int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ? AND entity = ? AND entity_key = ? AND op = ? AND disposition = 'superseded'`, project, SyncEntitySession, "stale-session", SyncOpUpsert).Scan(&superseded); err != nil {
			t.Fatalf("count retained terminal evidence: %v", err)
		}
		if superseded != 1 {
			t.Fatalf("retained superseded mutations = %d, want 1", superseded)
		}
	})

	t.Run("superseded prompt mutation does not suppress startup backfill", func(t *testing.T) {
		const project = "stale_prompt"
		const sessionID = "stale-prompt-session"
		const promptSyncID = "stale-prompt"
		if _, err := s.db.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, sessionID, project, "/tmp/stale-prompt"); err != nil {
			t.Fatalf("seed prompt session: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, promptSyncID, sessionID, "current local prompt", project); err != nil {
			t.Fatalf("seed prompt source: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, disposition) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending')`, DefaultSyncTargetKey, SyncEntitySession, sessionID, SyncOpUpsert, `{"id":"stale-prompt-session","project":"stale_prompt","directory":"/tmp/stale-prompt"}`, SyncSourceLocal, project); err != nil {
			t.Fatalf("seed current session mutation: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, disposition) VALUES (?, ?, ?, ?, ?, ?, ?, 'superseded')`, DefaultSyncTargetKey, SyncEntityPrompt, promptSyncID, SyncOpUpsert, `{"sync_id":"stale-prompt","session_id":"stale-prompt-session","content":"obsolete","project":"stale_prompt"}`, SyncSourceLocal, project); err != nil {
			t.Fatalf("seed superseded prompt mutation: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO sync_enrolled_projects (project) VALUES (?)`, project); err != nil {
			t.Fatalf("seed prompt enrollment: %v", err)
		}
		if err := s.repairEnrolledProjectSyncMutations(); err != nil {
			t.Fatalf("startup repair prompt: %v", err)
		}
		var pending int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE project = ? AND entity = ? AND entity_key = ? AND op = ? AND disposition = 'pending'`, project, SyncEntityPrompt, promptSyncID, SyncOpUpsert).Scan(&pending); err != nil {
			t.Fatalf("count startup-backfilled prompt mutation: %v", err)
		}
		if pending != 1 {
			t.Fatalf("pending startup-backfilled prompt mutations = %d, want 1", pending)
		}
	})
}

func TestRepairBackfillKeepsAcknowledgedCoverage(t *testing.T) {
	s := newTestStore(t)
	const project, sessionID = "acknowledged_project", "acknowledged-session"
	if err := s.EnrollProject(project); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession(sessionID, project, "/tmp/acknowledged"); err != nil {
		t.Fatal(err)
	}
	observationID, err := s.AddObservation(AddObservationParams{SessionID: sessionID, Type: "decision", Title: "acknowledged", Content: "local source", Project: project, Scope: "project"})
	if err != nil {
		t.Fatal(err)
	}
	observation, err := s.GetObservation(observationID)
	if err != nil {
		t.Fatal(err)
	}
	var seq, before int64
	if err := s.DB().QueryRow(`SELECT seq FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, observation.SyncID).Scan(&seq); err != nil {
		t.Fatalf("read observation mutation: %v", err)
	}
	if err := s.AckSyncMutationSeqs(DefaultSyncTargetKey, []int64{seq}); err != nil {
		t.Fatalf("ack observation mutation: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&before); err != nil {
		t.Fatalf("count acknowledged journal: %v", err)
	}
	for range 2 {
		if err := s.repairEnrolledProjectSyncMutations(); err != nil {
			t.Fatalf("repair acknowledged coverage: %v", err)
		}
	}
	var after, pending int64
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&after); err != nil {
		t.Fatalf("count repaired journal: %v", err)
	}
	if err := s.DB().QueryRow(`SELECT SUM(CASE WHEN acked_at IS NULL AND disposition = 'pending' THEN 1 ELSE 0 END) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, observation.SyncID).Scan(&pending); err != nil {
		t.Fatalf("read repaired mutation: %v", err)
	}
	if after != before || pending != 0 {
		t.Fatalf("journal before=%d after=%d pending=%d, want no new mutation", before, after, pending)
	}
}

func TestRepairBackfillDoesNotRecreateQuarantinedMutation(t *testing.T) {
	s := newTestStoreRaw(t)
	const project, sessionID, syncID = "quarantine_project", "quarantine-session", "quarantine-observation"
	for _, targetKey := range []string{DefaultSyncTargetKey, syncTargetKeyForProject(project)} {
		if _, err := s.GetSyncState(targetKey); err != nil {
			t.Fatalf("initialize %q state: %v", targetKey, err)
		}
	}
	if _, err := s.DB().Exec(`INSERT INTO sync_enrolled_projects (project) VALUES (?)`, project); err != nil {
		t.Fatalf("seed enrollment: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`, sessionID, project, "/tmp/quarantine"); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, syncID, sessionID, "decision", "", "corrupt source", project, "project", hashNormalized("corrupt source")); err != nil {
		t.Fatalf("seed corrupt source: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, disposition) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending')`, DefaultSyncTargetKey, SyncEntitySession, sessionID, SyncOpUpsert, `{"id":"quarantine-session","project":"quarantine_project","directory":"/tmp/quarantine"}`, SyncSourceLocal, project); err != nil {
		t.Fatalf("seed session coverage: %v", err)
	}
	if _, err := s.DB().Exec(`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project, disposition) VALUES (?, ?, ?, ?, ?, ?, ?, 'quarantined')`, DefaultSyncTargetKey, SyncEntityObservation, syncID, SyncOpUpsert, `{"sync_id":"quarantine-observation","session_id":"quarantine-session","type":"decision","title":"","content":"corrupt source","project":"quarantine_project","scope":"project"}`, SyncSourceLocal, project); err != nil {
		t.Fatalf("seed quarantined coverage: %v", err)
	}
	if err := s.repairEnrolledProjectSyncMutations(); err != nil {
		t.Fatalf("repair: %v", err)
	}
	var pending int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND disposition = 'pending'`, SyncEntityObservation, syncID).Scan(&pending); err != nil {
		t.Fatalf("count recreated mutations: %v", err)
	}
	if pending != 0 {
		t.Fatalf("recreated pending mutations = %d, want 0", pending)
	}
}

func TestHardDeleteTombstonesNotRejournaledAfterAcknowledgement(t *testing.T) {
	s := newTestStore(t)
	const project = "rejournal-ack-test"
	if err := s.EnrollProject(project); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	sessionID := "session-ack-tombstone"
	if err := s.CreateSession(sessionID, project, "/tmp/rejournal"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: sessionID,
		Project:   project,
		Type:      "fact",
		Title:     "title",
		Content:   "content",
	})
	if err != nil {
		t.Fatalf("save observation: %v", err)
	}

	// Hard delete observation and session.
	if err := s.DeleteObservation(obsID, true); err != nil {
		t.Fatalf("delete observation: %v", err)
	}
	if err := s.DeleteSession(sessionID); err != nil {
		t.Fatalf("delete session: %v", err)
	}

	// Read pending mutations and acknowledge all of them.
	var maxSeq int64
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM sync_mutations WHERE target_key = ?`, DefaultSyncTargetKey).Scan(&maxSeq); err != nil {
		t.Fatalf("read max seq: %v", err)
	}
	if maxSeq == 0 {
		t.Fatalf("expected pending mutations, got maxSeq = 0")
	}
	if err := s.AckSyncMutations(DefaultSyncTargetKey, maxSeq); err != nil {
		t.Fatalf("ack mutations: %v", err)
	}

	// Verify all mutations are acknowledged.
	var pendingCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE target_key = ? AND acked_at IS NULL`, DefaultSyncTargetKey).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	if pendingCount != 0 {
		t.Fatalf("pending before repair = %d, want 0", pendingCount)
	}

	mutationCountBefore := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE target_key = ?`, DefaultSyncTargetKey)

	// Run repair multiple times (simulating subsequent sync runs).
	for i := 0; i < 3; i++ {
		if err := s.repairEnrolledProjectSyncMutations(); err != nil {
			t.Fatalf("repair run %d: %v", i, err)
		}
	}

	// Verify no new mutations were generated.
	mutationCountAfter := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE target_key = ?`, DefaultSyncTargetKey)
	if mutationCountAfter != mutationCountBefore {
		t.Fatalf("mutations after repair = %d, want %d (re-journaling occurred)", mutationCountAfter, mutationCountBefore)
	}

	// Verify backfill required reports false.
	needed, err := s.projectSyncBackfillRequired(project)
	if err != nil {
		t.Fatalf("check backfill required: %v", err)
	}
	if needed {
		t.Fatalf("projectSyncBackfillRequired = true, want false")
	}
}

// TestRepairDoesNotDeadlockWithCursorAndInsert verifies that repair handles
// 100 sessions without mutations correctly — no deadlock, cursor-insert interference,
// or busy loop.
func TestRepairDoesNotDeadlockWithCursorAndInsert(t *testing.T) {
	s := newTestStoreRaw(t)

	// Enroll project.
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_enrolled_projects (project) VALUES (?)`, "engram"); err != nil {
		t.Fatalf("enroll project: %v", err)
	}

	// Insert 100 sessions directly (no mutations).
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("session-%03d", i)
		if _, err := s.db.Exec(
			`INSERT INTO sessions (id, project, directory, started_at) VALUES (?, ?, ?, datetime('now'))`,
			id, "engram", "/tmp/engram",
		); err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
	}

	before := countSyncMutations(t, s, "engram")
	if before != 0 {
		t.Fatalf("expected 0 mutations before repair, got %d", before)
	}

	start := time.Now()
	if err := s.repairEnrolledProjectSyncMutations(); err != nil {
		t.Fatalf("repair: %v", err)
	}
	elapsed := time.Since(start)

	after := countSyncMutations(t, s, "engram")
	if after != 100 {
		t.Fatalf("expected 100 session mutations after repair, got %d", after)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("repair took too long (%v) for 100 sessions; possible deadlock or busy loop", elapsed)
	}
}

// TestRepairHandlesMixedState verifies that repair only backfills what is missing:
// project A is fully repaired, project B is partially repaired, project C has nothing.
func TestRepairHandlesMixedState(t *testing.T) {
	s := newTestStoreRaw(t)

	// Enroll 3 projects.
	for _, p := range []string{"proj-a", "proj-b", "proj-c"} {
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_enrolled_projects (project) VALUES (?)`, p); err != nil {
			t.Fatalf("enroll %s: %v", p, err)
		}
	}

	// proj-a: 2 sessions inserted directly, then manually enqueue mutations (fully repaired).
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("a-sess-%d", i)
		if _, err := s.db.Exec(
			`INSERT INTO sessions (id, project, directory, started_at) VALUES (?, ?, ?, datetime('now'))`,
			id, "proj-a", "/tmp/a",
		); err != nil {
			t.Fatalf("insert proj-a session: %v", err)
		}
	}
	// For proj-a: simulate already-repaired by creating sync_state + mutations directly.
	if _, err := s.db.Exec(
		`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, updated_at) VALUES (?, ?, datetime('now'))`,
		DefaultSyncTargetKey, SyncLifecycleIdle,
	); err != nil {
		t.Fatalf("insert sync_state: %v", err)
	}
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("a-sess-%d", i)
		if _, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			DefaultSyncTargetKey, SyncEntitySession, id, SyncOpUpsert, `{}`, SyncSourceLocal, "proj-a",
		); err != nil {
			t.Fatalf("insert proj-a mutation: %v", err)
		}
	}

	// proj-b: 3 sessions, only 1 has a mutation (partial).
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("b-sess-%d", i)
		if _, err := s.db.Exec(
			`INSERT INTO sessions (id, project, directory, started_at) VALUES (?, ?, ?, datetime('now'))`,
			id, "proj-b", "/tmp/b",
		); err != nil {
			t.Fatalf("insert proj-b session: %v", err)
		}
	}
	// Only b-sess-0 has a mutation.
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, source, project)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		DefaultSyncTargetKey, SyncEntitySession, "b-sess-0", SyncOpUpsert, `{}`, SyncSourceLocal, "proj-b",
	); err != nil {
		t.Fatalf("insert proj-b partial mutation: %v", err)
	}

	// proj-c: 2 sessions, no mutations.
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("c-sess-%d", i)
		if _, err := s.db.Exec(
			`INSERT INTO sessions (id, project, directory, started_at) VALUES (?, ?, ?, datetime('now'))`,
			id, "proj-c", "/tmp/c",
		); err != nil {
			t.Fatalf("insert proj-c session: %v", err)
		}
	}

	// Snapshot counts before repair.
	beforeA := countSyncMutations(t, s, "proj-a")
	beforeB := countSyncMutations(t, s, "proj-b")
	beforeC := countSyncMutations(t, s, "proj-c")

	if beforeA != 2 {
		t.Fatalf("proj-a: expected 2 mutations before repair, got %d", beforeA)
	}
	if beforeB != 1 {
		t.Fatalf("proj-b: expected 1 mutation before repair, got %d", beforeB)
	}
	if beforeC != 0 {
		t.Fatalf("proj-c: expected 0 mutations before repair, got %d", beforeC)
	}

	// Run repair.
	if err := s.repairEnrolledProjectSyncMutations(); err != nil {
		t.Fatalf("repair: %v", err)
	}

	afterA := countSyncMutations(t, s, "proj-a")
	afterB := countSyncMutations(t, s, "proj-b")
	afterC := countSyncMutations(t, s, "proj-c")

	// proj-a: fully repaired — count must not change.
	if afterA != beforeA {
		t.Fatalf("proj-a: repair must not add mutations to fully repaired project: before=%d after=%d", beforeA, afterA)
	}
	// proj-b: was missing 2 sessions — must now have 3 total.
	if afterB != 3 {
		t.Fatalf("proj-b: expected 3 mutations after repair (1 existing + 2 backfilled), got %d", afterB)
	}
	// proj-c: was missing all 2 sessions — must now have 2.
	if afterC != 2 {
		t.Fatalf("proj-c: expected 2 mutations after repair, got %d", afterC)
	}
}

// ---------------------------------------------------------------------------
// Phase F — Decay defaults wiring (REQ-006)
// ---------------------------------------------------------------------------

// queryReviewAfter returns the review_after and expires_at for a given observation ID.
// Returns ("", false) for review_after if NULL, ("", false) for expires_at if NULL.
func queryDecayFields(t *testing.T, s *Store, obsID int64) (reviewAfter string, reviewAfterNull bool, expiresAt string, expiresAtNull bool) {
	t.Helper()
	var ra, ea sql.NullString
	if err := s.db.QueryRow(
		`SELECT review_after, expires_at FROM observations WHERE id = ?`, obsID,
	).Scan(&ra, &ea); err != nil {
		t.Fatalf("queryDecayFields: %v", err)
	}
	return ra.String, !ra.Valid, ea.String, !ea.Valid
}

// withinDays asserts that parsed is within ±days of expected.
func withinDays(t *testing.T, label, value string, expected time.Time, days int) {
	t.Helper()
	parsed, err := time.Parse("2006-01-02 15:04:05", value)
	if err != nil {
		// try RFC3339 as fallback
		parsed, err = time.Parse(time.RFC3339, value)
		if err != nil {
			t.Fatalf("withinDays: %s: cannot parse %q: %v", label, value, err)
		}
	}
	delta := parsed.Sub(expected)
	if delta < 0 {
		delta = -delta
	}
	maxDelta := time.Duration(days) * 24 * time.Hour
	if delta > maxDelta {
		t.Fatalf("withinDays: %s: got %s, want ~%s (±%dd), delta=%s",
			label, parsed.Format(time.RFC3339), expected.Format(time.RFC3339), days, delta)
	}
}

// TestAddObservation_DecayDefaults verifies that AddObservation populates
// review_after for configured knowledge types and leaves it
// NULL for unknown/unlisted types. expires_at is NULL for all types Phase 1.
func TestAddObservation_DecayDefaults(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("decay-sess", "decay-proj", "/tmp/decay"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	now := time.Now().UTC()

	cases := []struct {
		obsType          string
		wantReviewNull   bool
		wantMonthsOffset int
	}{
		{"decision", false, 6},
		{"policy", false, 12},
		{"preference", false, 3},
		{"observation", true, 0},
		{"manual", true, 0},
		{"bugfix", false, 12},
		{"architecture", false, 12},
		{"", true, 0},
	}

	for _, tc := range cases {
		tc := tc
		t.Run("type="+tc.obsType, func(t *testing.T) {
			obsType := tc.obsType
			if obsType == "" {
				obsType = "manual" // AddObservation requires non-empty type; test blank separately
			}
			title := "Decay test — " + tc.obsType + " — " + time.Now().Format(time.RFC3339Nano)
			id, err := s.AddObservation(AddObservationParams{
				SessionID: "decay-sess",
				Type:      obsType,
				Title:     title,
				Content:   "decay defaults test content",
				Project:   "decay-proj",
				Scope:     "project",
			})
			if err != nil {
				t.Fatalf("AddObservation: %v", err)
			}

			ra, raNull, _, eaNull := queryDecayFields(t, s, id)

			// expires_at MUST always be NULL (Phase 1)
			if !eaNull {
				t.Errorf("type=%s: expected expires_at=NULL, got non-NULL", tc.obsType)
			}

			if tc.wantReviewNull {
				if !raNull {
					t.Errorf("type=%s: expected review_after=NULL, got %q", tc.obsType, ra)
				}
				return
			}

			// For types with a decay offset, review_after must be ~N months from now.
			if raNull {
				t.Fatalf("type=%s: expected review_after to be set, got NULL", tc.obsType)
			}
			expected := now.AddDate(0, tc.wantMonthsOffset, 0)
			withinDays(t, "review_after type="+tc.obsType, ra, expected, 2)
		})
	}
}

// TestAddObservation_DecayNotAppliedToExistingRows verifies that topic_key
// revisions and deduplication do NOT overwrite review_after on existing rows.
func TestAddObservation_DecayNotAppliedToExistingRows(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("decay-rev-sess", "decay-rev-proj", "/tmp/decay-rev"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Insert a decision observation via topic_key so revision path is exercised.
	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "decay-rev-sess",
		Type:      "decision",
		Title:     "Architecture: use SQLite",
		Content:   "We chose SQLite as the primary store.",
		Project:   "decay-rev-proj",
		Scope:     "project",
		TopicKey:  "arch/db-choice",
	})
	if err != nil {
		t.Fatalf("AddObservation first: %v", err)
	}

	ra1, ra1Null, _, _ := queryDecayFields(t, s, firstID)
	if ra1Null {
		t.Fatalf("first insert: expected review_after to be populated for 'decision', got NULL")
	}

	// Revise via same topic_key — this hits the UPDATE path, NOT a new insert.
	secondID, err := s.AddObservation(AddObservationParams{
		SessionID: "decay-rev-sess",
		Type:      "decision",
		Title:     "Architecture: use SQLite (revised)",
		Content:   "Confirmed: SQLite is the right choice.",
		Project:   "decay-rev-proj",
		Scope:     "project",
		TopicKey:  "arch/db-choice",
	})
	if err != nil {
		t.Fatalf("AddObservation revision: %v", err)
	}

	// Topic_key revision should return same row ID.
	if firstID != secondID {
		t.Fatalf("expected topic_key revision to return same ID, got %d vs %d", firstID, secondID)
	}

	ra2, _, _, _ := queryDecayFields(t, s, firstID)

	// review_after MUST NOT have been updated by the revision (original value preserved).
	if ra1 != ra2 {
		t.Errorf("revision must not overwrite review_after: was %q, now %q", ra1, ra2)
	}
}

func TestObservationState(t *testing.T) {
	future := time.Now().UTC().Add(time.Hour).Format("2006-01-02 15:04:05")
	past := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")

	if got := (Observation{}).State(); got != ObservationStateActive {
		t.Fatalf("nil review_after state = %q, want active", got)
	}
	if got := (Observation{ReviewAfter: &future}).State(); got != ObservationStateActive {
		t.Fatalf("future review_after state = %q, want active", got)
	}
	if got := (Observation{ReviewAfter: &past}).State(); got != ObservationStateNeedsReview {
		t.Fatalf("past review_after state = %q, want needs_review", got)
	}
}

func TestObservationsNeedingReview(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("review-sess", "review-proj", "/tmp/review"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := s.CreateSession("other-review-sess", "other-proj", "/tmp/other"); err != nil {
		t.Fatalf("CreateSession other project: %v", err)
	}

	staleID, err := s.AddObservation(AddObservationParams{SessionID: "review-sess", Type: "decision", Title: "stale", Content: "stale content", Project: "review-proj"})
	if err != nil {
		t.Fatalf("add stale: %v", err)
	}
	futureID, err := s.AddObservation(AddObservationParams{SessionID: "review-sess", Type: "decision", Title: "future", Content: "future content", Project: "review-proj"})
	if err != nil {
		t.Fatalf("add future: %v", err)
	}
	otherID, err := s.AddObservation(AddObservationParams{SessionID: "other-review-sess", Type: "decision", Title: "other", Content: "other content", Project: "other-proj"})
	if err != nil {
		t.Fatalf("add other: %v", err)
	}

	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observations SET review_after = ? WHERE id IN (?, ?)`, past, staleID, otherID); err != nil {
		t.Fatalf("backdate review_after: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET review_after = ? WHERE id = ?`, future, futureID); err != nil {
		t.Fatalf("future review_after: %v", err)
	}

	got, err := s.ObservationsNeedingReview("review-proj", 10)
	if err != nil {
		t.Fatalf("ObservationsNeedingReview(project): %v", err)
	}
	if len(got) != 1 || got[0].ID != staleID || got[0].State() != ObservationStateNeedsReview {
		t.Fatalf("project review list = %#v, want only staleID", got)
	}

	all, err := s.ObservationsNeedingReview("", 10)
	if err != nil {
		t.Fatalf("ObservationsNeedingReview(all): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all review list len = %d, want 2: %#v", len(all), all)
	}
}

func TestObservationsNeedingReviewExcludesDeletedObservations(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("review-deleted-sess", "review-deleted-proj", "/tmp/review"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	activeID, err := s.AddObservation(AddObservationParams{SessionID: "review-deleted-sess", Type: "decision", Title: "active", Content: "active content", Project: "review-deleted-proj"})
	if err != nil {
		t.Fatalf("add active: %v", err)
	}
	deletedID, err := s.AddObservation(AddObservationParams{SessionID: "review-deleted-sess", Type: "decision", Title: "deleted", Content: "deleted content", Project: "review-deleted-proj"})
	if err != nil {
		t.Fatalf("add deleted: %v", err)
	}
	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observations SET review_after = ? WHERE id IN (?, ?)`, past, activeID, deletedID); err != nil {
		t.Fatalf("backdate review_after: %v", err)
	}
	if err := s.DeleteObservation(deletedID, false); err != nil {
		t.Fatalf("delete observation: %v", err)
	}

	got, err := s.ObservationsNeedingReview("review-deleted-proj", 10)
	if err != nil {
		t.Fatalf("ObservationsNeedingReview(project): %v", err)
	}
	if len(got) != 1 || got[0].ID != activeID {
		t.Fatalf("review list = %#v, want only activeID", got)
	}
}

func TestMarkReviewedResetsReviewAfter(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("mark-reviewed-sess", "mark-reviewed-proj", "/tmp/review"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	decisionID, err := s.AddObservation(AddObservationParams{SessionID: "mark-reviewed-sess", Type: "decision", Title: "decision", Content: "decision content", Project: "mark-reviewed-proj"})
	if err != nil {
		t.Fatalf("add decision: %v", err)
	}
	manualID, err := s.AddObservation(AddObservationParams{SessionID: "mark-reviewed-sess", Type: "manual", Title: "manual", Content: "manual content", Project: "mark-reviewed-proj"})
	if err != nil {
		t.Fatalf("add manual: %v", err)
	}
	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observations SET review_after = ? WHERE id IN (?, ?)`, past, decisionID, manualID); err != nil {
		t.Fatalf("backdate review_after: %v", err)
	}

	start := time.Now().UTC()
	if err := s.MarkReviewed(decisionID); err != nil {
		t.Fatalf("MarkReviewed decision: %v", err)
	}
	reviewAfter, reviewNull, _, _ := queryDecayFields(t, s, decisionID)
	if reviewNull {
		t.Fatal("decision review_after should be reset, got NULL")
	}
	withinDays(t, "mark reviewed decision", reviewAfter, start.AddDate(0, decayDecisionMonths, 0), 2)
	obs, err := s.GetObservation(decisionID)
	if err != nil {
		t.Fatalf("GetObservation decision: %v", err)
	}
	if obs.State() != ObservationStateActive {
		t.Fatalf("reviewed decision state = %q, want active", obs.State())
	}

	if err := s.MarkReviewed(manualID); err != nil {
		t.Fatalf("MarkReviewed manual: %v", err)
	}
	_, manualReviewNull, _, _ := queryDecayFields(t, s, manualID)
	if !manualReviewNull {
		t.Fatal("manual review_after should be NULL after mark reviewed")
	}
}

func TestMarkReviewedForProjectEnforcesCanonicalOwnership(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("review-scope-alpha", "alpha", "/tmp/alpha"); err != nil {
		t.Fatalf("CreateSession alpha: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "review-scope-alpha", Type: "decision", Title: "scoped", Content: "scoped content", Project: "alpha"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.DB().Exec(`UPDATE observations SET review_after = ? WHERE id = ?`, past, id); err != nil {
		t.Fatalf("backdate review_after: %v", err)
	}

	if err := s.MarkReviewedForProject(id, "beta"); !errors.Is(err, ErrObservationNotFound) {
		t.Fatalf("MarkReviewedForProject mismatched project error = %v, want ErrObservationNotFound", err)
	}
	unchanged, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation after mismatch: %v", err)
	}
	if unchanged.State() != ObservationStateNeedsReview {
		t.Fatalf("mismatched mutation changed review state to %q", unchanged.State())
	}

	if err := s.MarkReviewedForProject(id, " ALPHA "); err != nil {
		t.Fatalf("MarkReviewedForProject matching canonical project: %v", err)
	}
	updated, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation after matching mutation: %v", err)
	}
	if updated.State() != ObservationStateActive {
		t.Fatalf("matching mutation review state = %q, want active", updated.State())
	}
}

func TestMarkReviewedForProjectMatchesLegacyMixedCaseProject(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-review-sess", "legacy-project", "/tmp/legacy-review"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "legacy-review-sess", Type: "decision", Title: "legacy", Content: "legacy content", Project: "legacy-project"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.DB().Exec(`UPDATE observations SET project = ?, review_after = ? WHERE id = ?`, "Legacy-Project", past, id); err != nil {
		t.Fatalf("store legacy project: %v", err)
	}

	observations, err := s.ObservationsNeedingReview("legacy-project", 10)
	if err != nil {
		t.Fatalf("ObservationsNeedingReview: %v", err)
	}
	if len(observations) != 1 || observations[0].ID != id {
		t.Fatalf("review list = %#v, want legacy observation %d", observations, id)
	}

	if err := s.MarkReviewedForProject(id, "legacy-project"); err != nil {
		t.Fatalf("MarkReviewedForProject: %v", err)
	}
	updated, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}
	if updated.State() != ObservationStateActive {
		t.Fatalf("reviewed legacy observation state = %q, want active", updated.State())
	}
}

func TestMarkReviewedEnqueuesSyncMutation(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("mark-reviewed-sync-proj"); err != nil {
		t.Fatalf("EnrollProject: %v", err)
	}
	if err := s.CreateSession("mark-reviewed-sync-sess", "mark-reviewed-sync-proj", "/tmp/review-sync"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{SessionID: "mark-reviewed-sync-sess", Type: "decision", Title: "decision", Content: "decision content", Project: "mark-reviewed-sync-proj"})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observations SET review_after = ? WHERE id = ?`, past, obsID); err != nil {
		t.Fatalf("backdate review_after: %v", err)
	}

	before, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("ListPendingSyncMutations before: %v", err)
	}
	if err := s.MarkReviewed(obsID); err != nil {
		t.Fatalf("MarkReviewed: %v", err)
	}
	after, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 10)
	if err != nil {
		t.Fatalf("ListPendingSyncMutations after: %v", err)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("MarkReviewed mutation count: before=%d after=%d", len(before), len(after))
	}
	obs, err := s.GetObservation(obsID)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(after[len(after)-1].Payload), &payload); err != nil {
		t.Fatal(err)
	}
	if obs.ReviewAfter == nil || payload["review_after"] != *obs.ReviewAfter {
		t.Fatalf("review mutation = %#v", payload)
	}
}

// ─── C.2 [RED] — ListDeferred / GetDeferred ──────────────────────────────────

// seedDeferredRow is a test helper that inserts a row into sync_apply_deferred.
// Uses a different name from the existing insertDeferredRow in sync_apply_test.go
// which has parameter order (syncID, entity, payload, retryCount, applyStatus).
func seedDeferredRow(t *testing.T, s *Store, syncID, entity, payload string, retryCount int, applyStatus string) {
	t.Helper()
	if _, err := s.db.Exec(`
		INSERT INTO sync_apply_deferred
			(sync_id, entity, payload, apply_status, retry_count, first_seen_at)
		VALUES (?, ?, ?, ?, ?, datetime('now'))
	`, syncID, entity, payload, applyStatus, retryCount); err != nil {
		t.Fatalf("seedDeferredRow %q: %v", syncID, err)
	}
}

// TestListDeferred_HappyPath verifies pagination and status filter.
func TestListDeferred_HappyPath(t *testing.T) {
	s := newTestStore(t)

	validPayload := `{"relation_type":"conflicts_with","source_id":"obs-aaa","target_id":"obs-bbb"}`
	seedDeferredRow(t, s, "def-001", "relation", validPayload, 0, "deferred")
	seedDeferredRow(t, s, "def-002", "relation", validPayload, 1, "deferred")
	seedDeferredRow(t, s, "def-003", "relation", validPayload, 5, "dead")

	// List all.
	all, err := s.ListDeferred(ListDeferredOptions{Limit: 50})
	if err != nil {
		t.Fatalf("ListDeferred all: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("expected 3 rows; got %d", len(all))
	}

	// List only deferred status.
	deferred, err := s.ListDeferred(ListDeferredOptions{Status: "deferred", Limit: 50})
	if err != nil {
		t.Fatalf("ListDeferred deferred: %v", err)
	}
	if len(deferred) != 2 {
		t.Errorf("expected 2 deferred rows; got %d", len(deferred))
	}

	// Pagination: limit=1.
	page, err := s.ListDeferred(ListDeferredOptions{Limit: 1})
	if err != nil {
		t.Fatalf("ListDeferred limit=1: %v", err)
	}
	if len(page) != 1 {
		t.Errorf("expected 1 row with limit=1; got %d", len(page))
	}
}

// TestListDeferred_DecodedPayload verifies that DeferredRow.Payload is decoded
// and PayloadValid=true for well-formed JSON.
func TestListDeferred_DecodedPayload(t *testing.T) {
	s := newTestStore(t)

	validPayload := `{"relation_type":"conflicts_with","source_id":"obs-src","target_id":"obs-tgt","extra":42}`
	seedDeferredRow(t, s, "def-valid", "relation", validPayload, 0, "deferred")

	rows, err := s.ListDeferred(ListDeferredOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListDeferred: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row; got %d", len(rows))
	}
	row := rows[0]
	if !row.PayloadValid {
		t.Errorf("expected PayloadValid=true for well-formed JSON; got false. PayloadRaw=%q", row.PayloadRaw)
	}
	if row.Payload == nil {
		t.Fatal("expected decoded Payload map; got nil")
	}
	if row.Payload["relation_type"] != "conflicts_with" {
		t.Errorf("decoded Payload[relation_type]: want conflicts_with; got %v", row.Payload["relation_type"])
	}
}

// TestListDeferred_MalformedPayload verifies that a malformed JSON payload sets
// PayloadValid=false and preserves PayloadRaw.
func TestListDeferred_MalformedPayload(t *testing.T) {
	s := newTestStore(t)

	seedDeferredRow(t, s, "def-bad", "relation", "not valid json", 5, "dead")

	rows, err := s.ListDeferred(ListDeferredOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListDeferred malformed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row; got %d", len(rows))
	}
	row := rows[0]
	if row.PayloadValid {
		t.Errorf("expected PayloadValid=false for malformed JSON; got true")
	}
	if row.PayloadRaw != "not valid json" {
		t.Errorf("expected PayloadRaw preserved; got %q", row.PayloadRaw)
	}
}

// TestGetDeferred_HappyPath verifies GetDeferred returns the correct row.
func TestGetDeferred_HappyPath(t *testing.T) {
	s := newTestStore(t)

	validPayload := `{"relation_type":"related","source_id":"obs-xyz","target_id":"obs-abc"}`
	seedDeferredRow(t, s, "def-xyz", "relation", validPayload, 2, "deferred")

	row, err := s.GetDeferred("def-xyz")
	if err != nil {
		t.Fatalf("GetDeferred: %v", err)
	}
	if row.SyncID != "def-xyz" {
		t.Errorf("expected SyncID=def-xyz; got %q", row.SyncID)
	}
	if row.ApplyStatus != "deferred" {
		t.Errorf("expected ApplyStatus=deferred; got %q", row.ApplyStatus)
	}
	if row.RetryCount != 2 {
		t.Errorf("expected RetryCount=2; got %d", row.RetryCount)
	}
	if !row.PayloadValid {
		t.Errorf("expected PayloadValid=true for valid JSON; got false")
	}
	if row.Payload["relation_type"] != "related" {
		t.Errorf("decoded Payload[relation_type]: want related; got %v", row.Payload["relation_type"])
	}
}

// TestGetDeferred_NotFound verifies GetDeferred returns an error wrapping "not found".
func TestGetDeferred_NotFound(t *testing.T) {
	s := newTestStore(t)

	_, err := s.GetDeferred("def-missing")
	if err == nil {
		t.Fatal("expected error for missing sync_id; got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected error to contain 'not found'; got %q", err.Error())
	}
}

func TestNormalizeScopeHandlesGlobal(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"global", "global"},
		{"Global", "global"},
		{"GLOBAL", "global"},
		{"  global  ", "global"},
		{"personal", "personal"},
		{"Personal", "personal"},
		{"project", "project"},
		{"Project", "project"},
		{"", "project"},
		{"unknown", "project"},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := normalizeScope(tc.input)
			if got != tc.want {
				t.Errorf("normalizeScope(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestSearchLegacyMixedCaseProject reproduces issue #146:
// observations stored with a mixed-case project name (legacy data pre-normalization)
// must be found when searched with a normalized (lowercase) project name.
//
// Previously, Search and ProjectExists used case-sensitive "project = ?" which
// caused all MCP tool calls to return empty results for such projects.
func TestSearchLegacyMixedCaseProject(t *testing.T) {
	s := newTestStore(t)

	// Insert a session and observation directly with mixed-case project name,
	// bypassing AddObservation normalization to simulate legacy data.
	legacyProject := "Ebook2Audio"
	_, err := s.db.Exec(
		`INSERT INTO sessions (id, project, directory) VALUES (?, ?, ?)`,
		"legacy-mixed-sess", legacyProject, "/tmp/ebook",
	)
	if err != nil {
		t.Fatalf("insert legacy session: %v", err)
	}

	_, err = s.db.Exec(`
		INSERT INTO observations (session_id, type, title, content, project, scope)
		VALUES (?, ?, ?, ?, ?, ?)`,
		"legacy-mixed-sess", "bugfix",
		"Fixed log routing in DisplayManager",
		"Corrected log routing so debug output goes to stderr not stdout",
		legacyProject, "project",
	)
	if err != nil {
		t.Fatalf("insert legacy observation: %v", err)
	}

	// Re-build FTS index so the new row is searchable.
	if _, err := s.db.Exec(`INSERT INTO observations_fts(observations_fts) VALUES('rebuild')`); err != nil {
		t.Fatalf("rebuild FTS: %v", err)
	}

	normalizedProject := "ebook2audio"

	// ProjectExists must find the legacy project via case-insensitive match.
	exists, err := s.ProjectExists(normalizedProject)
	if err != nil {
		t.Fatalf("ProjectExists error: %v", err)
	}
	if !exists {
		t.Error("ProjectExists returned false for mixed-case legacy project; want true")
	}

	// Search must return the observation when filtering by normalized project name.
	results, err := s.Search("log routing", SearchOptions{
		Project: normalizedProject,
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(results) == 0 {
		t.Error("Search returned 0 results for legacy mixed-case project; want >=1")
	}

	// RecentObservations (used by mem_context) must also find the data.
	obs, err := s.RecentObservations(normalizedProject, "", 10)
	if err != nil {
		t.Fatalf("RecentObservations error: %v", err)
	}
	if len(obs) == 0 {
		t.Error("RecentObservations returned 0 results for legacy mixed-case project; want >=1")
	}

	// RecentSessions (used by mem_context) must also find the session.
	sessions, err := s.RecentSessions(normalizedProject, 5)
	if err != nil {
		t.Fatalf("RecentSessions error: %v", err)
	}
	if len(sessions) == 0 {
		t.Error("RecentSessions returned 0 results for legacy mixed-case project; want >=1")
	}
}

// ─── DeleteProject tests ──────────────────────────────────────────────────────

func TestDeleteProjectCascadesAllEntities(t *testing.T) {
	s := newTestStore(t)

	// Seed: one session with two observations and one prompt.
	if err := s.CreateSession("s-del-proj-1", "alpha", "/tmp/alpha"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID1, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-proj-1",
		Type:      "decision",
		Title:     "obs-one",
		Content:   "content one",
		Project:   "alpha",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add obs 1: %v", err)
	}
	_, err = s.AddObservation(AddObservationParams{
		SessionID: "s-del-proj-1",
		Type:      "bugfix",
		Title:     "obs-two",
		Content:   "content two",
		Project:   "alpha",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add obs 2: %v", err)
	}
	_, err = s.AddPrompt(AddPromptParams{SessionID: "s-del-proj-1", Content: "prompt one", Project: "alpha"})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	result, err := s.DeleteProject("alpha", true)
	if err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	if result.Project != "alpha" {
		t.Errorf("result.Project = %q, want %q", result.Project, "alpha")
	}
	if result.ObservationsDeleted != 2 {
		t.Errorf("ObservationsDeleted = %d, want 2", result.ObservationsDeleted)
	}
	if result.PromptsDeleted != 1 {
		t.Errorf("PromptsDeleted = %d, want 1", result.PromptsDeleted)
	}
	if result.SessionsDeleted != 1 {
		t.Errorf("SessionsDeleted = %d, want 1", result.SessionsDeleted)
	}

	// Verify rows are gone.
	var obsCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE session_id = ?`, "s-del-proj-1").Scan(&obsCount); err != nil {
		t.Fatalf("count observations: %v", err)
	}
	if obsCount != 0 {
		t.Errorf("expected 0 observations after hard delete, got %d", obsCount)
	}

	var sessionCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE project = ?`, "alpha").Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessionCount != 0 {
		t.Errorf("expected 0 sessions after DeleteProject, got %d", sessionCount)
	}

	var promptCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE project = ?`, "alpha").Scan(&promptCount); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if promptCount != 0 {
		t.Errorf("expected 0 prompts after DeleteProject, got %d", promptCount)
	}

	// Hard-deleted obs must also be gone from the table itself.
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ?`, obsID1).Scan(&obsCount); err != nil {
		t.Fatalf("count obs by id: %v", err)
	}
	if obsCount != 0 {
		t.Errorf("expected obs #%d to be hard-deleted, got count %d", obsID1, obsCount)
	}
}

func TestDeleteProjectPreservesCrossProjectObservationSession(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-del-proj-cross-obs", "alpha", "/tmp/alpha"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-proj-cross-obs",
		Type:      "decision",
		Title:     "alpha observation",
		Content:   "alpha content",
		Project:   "alpha",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add alpha observation: %v", err)
	}
	seedForeignOwnedObservation(t, s, "s-del-proj-cross-obs", "beta", "beta observation")

	if _, err := s.DeleteProject("alpha", true); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE project = ?`, "beta").Scan(&count); err != nil {
		t.Fatalf("count cross-project observations: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected cross-project observation to survive, got %d rows", count)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, "s-del-proj-cross-obs").Scan(&count); err != nil {
		t.Fatalf("count shared session: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected shared session to survive, got %d rows", count)
	}
}

func TestDeleteProjectPreservesCrossProjectPromptSession(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-del-proj-cross-prompt", "alpha", "/tmp/alpha"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "s-del-proj-cross-prompt",
		Content:   "alpha prompt",
		Project:   "alpha",
	}); err != nil {
		t.Fatalf("add alpha prompt: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, ?)`, newSyncID("prompt"), "s-del-proj-cross-prompt", "beta prompt", "beta"); err != nil {
		t.Fatalf("seed beta prompt: %v", err)
	}

	if _, err := s.DeleteProject("alpha", true); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE project = ?`, "beta").Scan(&count); err != nil {
		t.Fatalf("count cross-project prompts: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected cross-project prompt to survive, got %d rows", count)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, "s-del-proj-cross-prompt").Scan(&count); err != nil {
		t.Fatalf("count shared session: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected shared session to survive, got %d rows", count)
	}
}

func TestDeleteProjectHardDeleteRemovesOrphanSession(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-del-proj-orphan", "alpha", "/tmp/alpha"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-proj-orphan",
		Type:      "decision",
		Title:     "orphaned session observation",
		Content:   "content",
		Project:   "alpha",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	result, err := s.DeleteProject("alpha", true)
	if err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if result.SessionsDeleted != 1 {
		t.Fatalf("SessionsDeleted = %d, want 1", result.SessionsDeleted)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, "s-del-proj-orphan").Scan(&count); err != nil {
		t.Fatalf("count orphan session: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected orphan session to be deleted, got %d rows", count)
	}
}

func TestDeleteProjectSoftDeleteObservations(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-del-proj-soft", "beta", "/tmp/beta"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_, err := s.AddPrompt(AddPromptParams{SessionID: "s-del-proj-soft", Content: "p", Project: "beta"})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-proj-soft",
		Type:      "decision",
		Title:     "soft-obs",
		Content:   "content",
		Project:   "beta",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add obs: %v", err)
	}

	result, err := s.DeleteProject("beta", false)
	if err != nil {
		t.Fatalf("DeleteProject soft: %v", err)
	}
	if result.ObservationsDeleted != 1 {
		t.Errorf("ObservationsDeleted = %d, want 1", result.ObservationsDeleted)
	}
	if result.PromptsDeleted != 1 {
		t.Errorf("PromptsDeleted = %d, want 1", result.PromptsDeleted)
	}

	// Observation row must still exist but have deleted_at set.
	var deletedAt *string
	if err := s.db.QueryRow(`SELECT deleted_at FROM observations WHERE id = ?`, obsID).Scan(&deletedAt); err != nil {
		t.Fatalf("scan deleted_at: %v", err)
	}
	if deletedAt == nil {
		t.Errorf("expected deleted_at to be set after soft-delete, got nil")
	}

	// Prompts must be removed.
	var promptCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE project = ?`, "beta").Scan(&promptCount); err != nil {
		t.Fatalf("count prompts: %v", err)
	}
	if promptCount != 0 {
		t.Errorf("expected 0 prompts after soft DeleteProject, got %d", promptCount)
	}

	// Sessions must NOT be removed in soft-delete mode (FK constraint from soft-deleted obs).
	var sessionCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE project = ?`, "beta").Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessionCount != 1 {
		t.Errorf("expected sessions to remain intact after soft DeleteProject, got count %d", sessionCount)
	}
	// SessionsDeleted must be 0 in soft mode.
	if result.SessionsDeleted != 0 {
		t.Errorf("expected SessionsDeleted = 0 in soft mode, got %d", result.SessionsDeleted)
	}
}

func TestDeleteProjectUnknownProjectReturnsError(t *testing.T) {
	s := newTestStore(t)
	_, err := s.DeleteProject("nonexistent-project-xyz", true)
	if err == nil {
		t.Fatal("expected error for unknown project, got nil")
	}
	if !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("expected ErrProjectNotFound, got %v", err)
	}
}

func TestDeleteProjectEmptyNameReturnsError(t *testing.T) {
	s := newTestStore(t)
	_, err := s.DeleteProject("", true)
	if err == nil {
		t.Fatal("expected error for empty project name, got nil")
	}
}

func TestDeleteProjectOrphansMemoryRelations(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-del-proj-rel", "gamma", "/tmp/gamma"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-del-proj-rel",
		Type:      "decision",
		Title:     "rel-obs",
		Content:   "content",
		Project:   "gamma",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add obs: %v", err)
	}

	// Get sync_id of the observation for the relation.
	var syncID string
	if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, obsID).Scan(&syncID); err != nil {
		t.Fatalf("get sync_id: %v", err)
	}

	// Insert a fake relation that references this observation.
	relSyncID := "rel-" + syncID
	if _, err := s.db.Exec(`
		INSERT INTO memory_relations (sync_id, source_id, target_id, relation, judgment_status, created_at, updated_at)
		VALUES (?, ?, 'other-obs', 'related', 'pending', datetime('now'), datetime('now'))
	`, relSyncID, syncID); err != nil {
		t.Fatalf("insert relation: %v", err)
	}

	if _, err := s.DeleteProject("gamma", true); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	// The relation must be orphaned, not deleted.
	var judgmentStatus string
	if err := s.db.QueryRow(`SELECT judgment_status FROM memory_relations WHERE sync_id = ?`, relSyncID).Scan(&judgmentStatus); err != nil {
		t.Fatalf("scan relation judgment_status: %v", err)
	}
	if judgmentStatus != "orphaned" {
		t.Errorf("expected relation judgment_status = orphaned after hard delete, got %q", judgmentStatus)
	}
}

func TestActiveRuntimeSessionsReturnsUnendedSession(t *testing.T) {
	s := newTestStore(t)

	// A hook-registered UUID session, never ended.
	if err := s.CreateSession("uuid-active-1", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("uuid-other-directory", "engram", "/work/other"); err != nil {
		t.Fatalf("create session in other directory: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 1 || ids[0] != "uuid-active-1" {
		t.Fatalf("expected active session uuid-active-1, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsSkipsEndedSessions(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("uuid-ended-1", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.EndSession("uuid-ended-1", "done"); err != nil {
		t.Fatalf("end session: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected no active sessions when the only session is ended, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsNoSessionsReturnsEmpty(t *testing.T) {
	s := newTestStore(t)

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected no sessions, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsReturnsAllMatchingActiveSessions(t *testing.T) {
	s := newTestStore(t)

	// Two un-ended UUID sessions for the same project and directory are ambiguous.
	if err := s.CreateSession("uuid-old", "engram", "/work/engram"); err != nil {
		t.Fatalf("create old session: %v", err)
	}
	if err := s.CreateSession("uuid-new", "engram", "/work/engram"); err != nil {
		t.Fatalf("create new session: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"uuid-new", "uuid-old"}) {
		t.Fatalf("expected both matching active sessions, got %#v", ids)
	}
}

// ageSession backdates a session's started_at so recency-bound behavior can be
// exercised without waiting. Observations are backdated the same way.
func ageSession(t *testing.T, s *Store, id, startedAt string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE sessions SET started_at = ? WHERE id = ?`, startedAt, id); err != nil {
		t.Fatalf("age session %s: %v", id, err)
	}
}

func ageObservation(t *testing.T, s *Store, obsID int64, createdAt string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE observations SET created_at = ? WHERE id = ?`, createdAt, obsID); err != nil {
		t.Fatalf("age observation %d: %v", obsID, err)
	}
}

func useActiveRuntimeSessionReferenceTime(t *testing.T, s *Store, referenceTime string) {
	t.Helper()
	original := s.hooks.query
	s.hooks.query = func(db queryer, query string, args ...any) (*sql.Rows, error) {
		query = strings.Replace(
			query,
			"datetime('now', '"+activeRuntimeSessionWindow+"')",
			"datetime('"+referenceTime+"', '"+activeRuntimeSessionWindow+"')",
			1,
		)
		return original(db, query, args...)
	}
	t.Cleanup(func() { s.hooks.query = original })
}

func TestActiveRuntimeSessionsAppliesSevenDayWindowToUnobservedSessions(t *testing.T) {
	const referenceTime = "2026-01-08 00:00:00"

	for _, tt := range []struct {
		name      string
		startedAt string
		want      []string
	}{
		{name: "includes six-day-old session", startedAt: "2026-01-02 00:00:00", want: []string{"uuid-boundary"}},
		{name: "includes exactly seven-day-old session", startedAt: "2026-01-01 00:00:00", want: []string{"uuid-boundary"}},
		{name: "excludes eight-day-old session", startedAt: "2025-12-31 00:00:00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("uuid-boundary", "engram", "/work/engram"); err != nil {
				t.Fatalf("create session: %v", err)
			}
			ageSession(t, s, "uuid-boundary", tt.startedAt)
			useActiveRuntimeSessionReferenceTime(t, s, referenceTime)

			ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
			if err != nil {
				t.Fatalf("ActiveRuntimeSessions: %v", err)
			}
			if !reflect.DeepEqual(ids, tt.want) {
				t.Fatalf("active session IDs = %#v, want %#v", ids, tt.want)
			}
		})
	}
}

func TestActiveRuntimeSessionsUsesLatestObservationActivity(t *testing.T) {
	s := newTestStore(t)

	// The oldest observation must not make a session stale when later work is
	// recorded. Only the latest observation is effective activity.
	if err := s.CreateSession("uuid-long-running", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	ageSession(t, s, "uuid-long-running", "2025-01-01 00:00:00")
	staleObservationID, err := s.AddObservation(AddObservationParams{
		SessionID: "uuid-long-running",
		Type:      "note",
		Title:     "stale work",
		Content:   "content",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("add stale observation: %v", err)
	}
	ageObservation(t, s, staleObservationID, "2025-12-01 00:00:00")
	currentObservationID, err := s.AddObservation(AddObservationParams{
		SessionID: "uuid-long-running",
		Type:      "note",
		Title:     "current work",
		Content:   "content",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("add current observation: %v", err)
	}
	ageObservation(t, s, currentObservationID, "2026-01-07 00:00:00")
	useActiveRuntimeSessionReferenceTime(t, s, "2026-01-08 00:00:00")

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 1 || ids[0] != "uuid-long-running" {
		t.Fatalf("expected latest observation to keep session active, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsExcludesSessionWhoseLastObservationIsStale(t *testing.T) {
	s := newTestStore(t)

	// Recorded activity, but not for months. Same verdict as a session that
	// never recorded anything.
	if err := s.CreateSession("uuid-abandoned", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	ageSession(t, s, "uuid-abandoned", "2025-01-01 00:00:00")
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "uuid-abandoned",
		Type:      "note",
		Title:     "old work",
		Content:   "content",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	ageObservation(t, s, obsID, "2025-01-02 00:00:00")

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected abandoned session to be excluded, got %#v", ids)
	}
}

// TestActiveRuntimeSessionsStillFailsClosedForConcurrentSessions guards the
// behavior deliberately kept by #925, #1031 and #1090: two genuinely live
// sessions for the same project and directory remain ambiguous. The recency
// bound narrows which rows qualify as candidates; it must never collapse a real
// ambiguity into a silent pick.
func TestActiveRuntimeSessionsStillFailsClosedForConcurrentSessions(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("uuid-live-a", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session a: %v", err)
	}
	if err := s.CreateSession("uuid-live-b", "engram", "/work/engram"); err != nil {
		t.Fatalf("create session b: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"uuid-live-a", "uuid-live-b"}) {
		t.Fatalf("expected both live sessions to stay ambiguous, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsStaleRowDoesNotBlockLiveSession(t *testing.T) {
	s := newTestStore(t)

	// The reported failure: one stranded legacy row plus the session actually in
	// use. Resolution must land on the live one instead of failing closed.
	if err := s.CreateSession("uuid-stranded", "engram", "/work/engram"); err != nil {
		t.Fatalf("create stranded session: %v", err)
	}
	ageSession(t, s, "uuid-stranded", "2025-01-01 00:00:00")
	if err := s.CreateSession("uuid-current", "engram", "/work/engram"); err != nil {
		t.Fatalf("create current session: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 1 || ids[0] != "uuid-current" {
		t.Fatalf("expected only the live session, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsPrefersLiveLeasesPerDirectory(t *testing.T) {
	s := newTestStore(t)
	for _, session := range []struct {
		id, directory string
		leased        bool
	}{
		{id: "legacy-suppressed", directory: "/work/leased"},
		{id: "live-lease", directory: "/work/leased", leased: true},
		{id: "legacy-fallback", directory: "/work/legacy"},
	} {
		var err error
		if session.leased {
			err = s.StartSession(session.id, "engram", session.directory)
		} else {
			err = s.CreateSession(session.id, "engram", session.directory)
		}
		if err != nil {
			t.Fatalf("create %s: %v", session.id, err)
		}
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET started_at = datetime('now', '-1 day') WHERE id = 'legacy-suppressed'`); err != nil {
		t.Fatalf("backdate suppressed legacy session: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/leased", "/work/legacy")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"legacy-fallback", "live-lease"}) {
		t.Fatalf("active IDs = %#v, want live lease plus other-directory legacy fallback", ids)
	}
	var endedAt *string
	if err := s.DB().QueryRow(`SELECT ended_at FROM sessions WHERE id = 'legacy-suppressed'`).Scan(&endedAt); err != nil {
		t.Fatalf("read suppressed legacy session: %v", err)
	}
	if endedAt != nil {
		t.Fatalf("selection must not end suppressed legacy session, ended_at = %q", *endedAt)
	}
}

func TestActiveRuntimeSessionsExcludesExpiredOrInvalidLeasesAndKeepsLiveLeaseAmbiguity(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"live-lease-a", "live-lease-b", "expired-lease", "invalid-lease"} {
		if err := s.StartSession(id, "engram", "/work/engram"); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET runtime_lease_expires_at = ? WHERE id = ?`, "2000-01-01 00:00:00", "expired-lease"); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET runtime_lease_expires_at = ? WHERE id = ?`, "not-a-timestamp", "invalid-lease"); err != nil {
		t.Fatalf("invalidate lease: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"live-lease-a", "live-lease-b"}) {
		t.Fatalf("active IDs = %#v, want only genuinely live leased owners", ids)
	}
}

func TestActiveRuntimeSessionsIgnoresManualSaveSessions(t *testing.T) {
	s := newTestStore(t)

	// The manual-save fallback session is also un-ended, but it must NOT be
	// resolved as "the active session" — otherwise resolution becomes circular.
	if err := s.CreateSession("manual-save-engram", "engram", "/work/engram"); err != nil {
		t.Fatalf("create manual-save session: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected manual-save session to be ignored, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsScopedByProjectAndDirectory(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("uuid-other-proj", "other", "/work/other"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected no active session for engram in the requested directory, got %#v", ids)
	}
}

func TestActiveRuntimeSessionsReturnsNoResultsForEmptyProject(t *testing.T) {
	s := newTestStore(t)

	ids, err := s.ActiveRuntimeSessions("", "/work/engram")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if ids != nil {
		t.Fatalf("empty project IDs = %#v, want nil", ids)
	}
}

func TestActiveRuntimeSessionsReturnsNoResultsForEmptyDirectory(t *testing.T) {
	s := newTestStore(t)

	ids, err := s.ActiveRuntimeSessions("engram", "")
	if err != nil {
		t.Fatalf("ActiveRuntimeSessions: %v", err)
	}
	if ids != nil {
		t.Fatalf("empty directory IDs = %#v, want nil", ids)
	}
}

func TestActiveRuntimeSessionsReturnsQueryError(t *testing.T) {
	s := newTestStore(t)
	wantErr := errors.New("query failed")
	s.hooks.query = func(queryer, string, ...any) (*sql.Rows, error) {
		return nil, wantErr
	}

	ids, err := s.ActiveRuntimeSessions("engram", "/work/engram")
	if !errors.Is(err, wantErr) {
		t.Fatalf("ActiveRuntimeSessions error = %v, want %v", err, wantErr)
	}
	if ids != nil {
		t.Fatalf("query error IDs = %#v, want nil", ids)
	}
}

// ─── match_mode tests (issue #352) ──────────────────────────────────────────

// seedMatchModeFixture creates a session and three observations with partial
// token overlap — no single observation contains all three query tokens.
//
//	obs1: title "Auth session middleware"       content "request routing layer"
//	obs2: title "Compliance audit notes"        content "session policy"
//	obs3: title "OAuth tokens"                  content "auth and compliance"
func seedMatchModeFixture(t *testing.T, s *Store) {
	t.Helper()
	if err := s.CreateSession("s-matchmode", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	obs := []AddObservationParams{
		{SessionID: "s-matchmode", Type: "decision", Title: "Auth session middleware", Content: "request routing layer", Project: "engram", Scope: "project"},
		{SessionID: "s-matchmode", Type: "decision", Title: "Compliance audit notes", Content: "session policy", Project: "engram", Scope: "project"},
		{SessionID: "s-matchmode", Type: "decision", Title: "OAuth tokens", Content: "auth and compliance", Project: "engram", Scope: "project"},
	}
	for _, p := range obs {
		if _, err := s.AddObservation(p); err != nil {
			t.Fatalf("seed observation %q: %v", p.Title, err)
		}
	}
}

// TestSearchMatchMode_DefaultIsAND verifies that the default (AND) behaviour
// returns 0 results when no single observation contains all query tokens.
func TestSearchMatchMode_DefaultIsAND(t *testing.T) {
	s := newTestStore(t)
	seedMatchModeFixture(t, s)

	results, err := s.Search("auth compliance session", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected 0 results for AND query, got %d", len(results))
	}
}

// TestSearchMatchMode_AllExplicit verifies that MatchMode "all" behaves
// identically to the default AND mode.
func TestSearchMatchMode_AllExplicit(t *testing.T) {
	s := newTestStore(t)
	seedMatchModeFixture(t, s)

	results, err := s.Search("auth compliance session", SearchOptions{Project: "engram", Limit: 10, MatchMode: "all"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected 0 results for explicit match_mode=all, got %d", len(results))
	}
}

// TestSearchMatchMode_Any verifies that MatchMode "any" returns all three
// observations because each contains at least one of the query tokens.
func TestSearchMatchMode_Any(t *testing.T) {
	s := newTestStore(t)
	seedMatchModeFixture(t, s)

	results, err := s.Search("auth compliance session", SearchOptions{Project: "engram", Limit: 10, MatchMode: "any"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 results for match_mode=any, got %d", len(results))
	}
}

func TestSearchMatchMode_AnyEscapesInteriorQuotes(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-matchmode-quotes", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-matchmode-quotes",
		Type:      "decision",
		Title:     `hello"world`,
		Content:   "quoted search target",
		Project:   "engram",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	for _, query := range []string{`hello"world`, `"hello""world"`} {
		t.Run(query, func(t *testing.T) {
			results, err := s.SearchContext(context.Background(), query, SearchOptions{Project: "engram", Limit: 10, MatchMode: "any"})
			if err != nil {
				t.Fatalf("SearchContext(%q): %v", query, err)
			}
			if len(results) != 1 {
				t.Fatalf("expected 1 result for %q, got %d", query, len(results))
			}
		})
	}
}

// TestSearchMatchMode_InvalidReturnsError verifies that an unrecognised
// match_mode value returns an explicit error regardless of query shape.
func TestSearchMatchMode_InvalidReturnsError(t *testing.T) {
	s := newTestStore(t)
	seedMatchModeFixture(t, s)

	_, err := s.Search("auth compliance session", SearchOptions{Project: "engram", Limit: 10, MatchMode: "or"})
	if err == nil {
		t.Fatalf("expected error for invalid match_mode, got nil")
	}
	if !strings.Contains(err.Error(), "invalid match_mode") {
		t.Fatalf("expected error to contain \"invalid match_mode\", got: %v", err)
	}
}

// TestSearchMatchMode_SingleToken verifies that a single-token query returns
// the same result regardless of match_mode (both modes are equivalent for one
// token because AND and OR over a single term are identical).
func TestSearchMatchMode_SingleToken(t *testing.T) {
	s := newTestStore(t)
	seedMatchModeFixture(t, s)

	defaultRes, err := s.Search("auth", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("default Search error: %v", err)
	}
	anyRes, err := s.Search("auth", SearchOptions{Project: "engram", Limit: 10, MatchMode: "any"})
	if err != nil {
		t.Fatalf("any Search error: %v", err)
	}
	if len(defaultRes) != len(anyRes) {
		t.Fatalf("single-token results differ: default=%d any=%d", len(defaultRes), len(anyRes))
	}
}

// TestSearchMatchMode_EmptyQueryAnyReturnsError pins that Search("", …{MatchMode:"any"})
// returns an error — the FTS5 engine rejects an empty match expression, and this
// behaviour is the same as the default AND mode with an empty query.
func TestSearchMatchMode_EmptyQueryAnyReturnsError(t *testing.T) {
	s := newTestStore(t)
	seedMatchModeFixture(t, s)

	_, err := s.Search("", SearchOptions{Project: "engram", Limit: 10, MatchMode: "any"})
	if err == nil {
		t.Fatal("expected error for empty query with match_mode=any, got nil")
	}
}

func TestSearchCompositeLexicalReranking(t *testing.T) {
	const (
		sessionID = "s-composite-rerank"
		project   = "engram"
		query     = "compositelexicalsignal"
	)

	seed := func(t *testing.T, s *Store, syncID, lastSeenAt string, pinned bool, revisions, duplicates int) int64 {
		t.Helper()
		result, err := s.db.Exec(`
			INSERT INTO observations (
				sync_id, session_id, type, title, content, project, scope,
				revision_count, duplicate_count, last_seen_at, pinned, created_at, updated_at
			) VALUES (?, ?, 'decision', ?, 'same lexical content', ?, 'project', ?, ?, ?, ?, ?, ?)
		`, syncID, sessionID, query, project, revisions, duplicates, lastSeenAt, pinned, lastSeenAt, lastSeenAt)
		if err != nil {
			t.Fatalf("seed observation %q: %v", syncID, err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatalf("read seeded observation ID: %v", err)
		}
		return id
	}
	newStore := func(t *testing.T) *Store {
		t.Helper()
		s := newTestStore(t)
		if err := s.CreateSession(sessionID, project, "/tmp/engram"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		return s
	}
	search := func(t *testing.T, s *Store) []SearchResult {
		t.Helper()
		results, err := s.SearchContext(context.Background(), query, SearchOptions{Project: project, Limit: 10})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		return results
	}

	t.Run("pinned outranks unpinned without changing raw rank", func(t *testing.T) {
		s := newStore(t)
		lastSeenAt := time.Now().UTC().Format("2006-01-02 15:04:05")
		unpinnedID := seed(t, s, "rerank-pin-a", lastSeenAt, false, 1, 1)
		pinnedID := seed(t, s, "rerank-pin-z", lastSeenAt, true, 1, 1)

		results := search(t, s)
		if len(results) != 2 || results[0].ID != pinnedID || results[1].ID != unpinnedID {
			t.Fatalf("pinned ordering = %+v, want pinned %d before unpinned %d", results, pinnedID, unpinnedID)
		}
		if results[0].Rank != results[1].Rank {
			t.Fatalf("rank projection changed by reranking: pinned=%v unpinned=%v", results[0].Rank, results[1].Rank)
		}
	})

	t.Run("fresh outranks stale", func(t *testing.T) {
		s := newStore(t)
		staleID := seed(t, s, "rerank-recency-a", "2000-01-01 00:00:00", false, 1, 1)
		freshID := seed(t, s, "rerank-recency-z", time.Now().UTC().Format("2006-01-02 15:04:05"), false, 1, 1)

		results := search(t, s)
		if len(results) != 2 || results[0].ID != freshID || results[1].ID != staleID {
			t.Fatalf("recency ordering = %+v, want fresh %d before stale %d", results, freshID, staleID)
		}
	})

	t.Run("stronger revision and duplicate stability outranks weaker stability", func(t *testing.T) {
		s := newStore(t)
		lastSeenAt := time.Now().UTC().Format("2006-01-02 15:04:05")
		weakID := seed(t, s, "rerank-stability-a", lastSeenAt, false, 1, 1)
		strongID := seed(t, s, "rerank-stability-z", lastSeenAt, false, 9, 9)

		results := search(t, s)
		if len(results) != 2 || results[0].ID != strongID || results[1].ID != weakID {
			t.Fatalf("stability ordering = %+v, want strong %d before weak %d", results, strongID, weakID)
		}
	})

	t.Run("shared preview path uses stable persisted identity tie-break", func(t *testing.T) {
		s := newStore(t)
		lastSeenAt := time.Now().UTC().Format("2006-01-02 15:04:05")
		seed(t, s, "rerank-tie-b", lastSeenAt, false, 1, 1)
		firstID := seed(t, s, "rerank-tie-a", lastSeenAt, false, 1, 1)

		first := search(t, s)
		second := search(t, s)
		if len(first) != 2 || len(second) != 2 || first[0].ID != firstID || second[0].ID != firstID || first[0].ID != second[0].ID || first[1].ID != second[1].ID {
			t.Fatalf("stable search ordering = first=%+v second=%+v, want sync_id tie-break order", first, second)
		}

		previews, err := s.SearchPreviewsContext(context.Background(), query, SearchOptions{Project: project, Limit: 10})
		if err != nil {
			t.Fatalf("search previews: %v", err)
		}
		if len(previews) != 2 || previews[0].ID != first[0].ID || previews[1].ID != first[1].ID {
			t.Fatalf("preview ordering = %+v, want search ordering %+v", previews, first)
		}
	})
}

func TestSearchReleasesTopicRowsAfterScanFailure(t *testing.T) {
	cfg := FallbackConfig(t.TempDir())
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "engram.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const session, project, topic = "topic-search", "fixture", "native/adapter"
	if err := s.CreateSession(session, project, ""); err != nil {
		t.Fatal(err)
	}
	legacyID, err := s.AddObservation(AddObservationParams{
		SessionID: session, Project: project, Type: "discovery", TopicKey: topic,
		Title: "Historical import", Content: "Retained metadata",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET pinned = 'unreadable' WHERE id = ?`, legacyID); err != nil {
		t.Fatal(err)
	}
	opts := SearchOptions{Project: project, Limit: 3}
	t.Run("full", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := s.SearchContext(ctx, topic, opts); err == nil || !strings.Contains(err.Error(), `name "pinned"`) {
			t.Fatalf("expected a row decoding error after topic scan failure, got %v", err)
		}
	})
	t.Run("preview", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := s.SearchPreviewsContext(ctx, topic, opts); err == nil || !strings.Contains(err.Error(), `name "pinned"`) {
			t.Fatalf("expected a row decoding error after topic scan failure, got %v", err)
		}
	})
}

func TestSearchPreviewsContextIncludesTopicKey(t *testing.T) {
	s := newTestStore(t)
	const (
		sessionID = "preview-topic-key-session"
		project   = "engram"
		topicKey  = "bugfix/preview-topic-key"
	)
	if err := s.CreateSession(sessionID, project, "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: sessionID,
		Type:      "bugfix",
		Title:     "Preview tk topic key",
		Content:   "Search previews must retain topic keys.",
		Project:   project,
		Scope:     "project",
		TopicKey:  topicKey,
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	for _, query := range []string{"preview topic", "tk", topicKey} {
		t.Run(query, func(t *testing.T) {
			results, err := s.SearchPreviewsContext(context.Background(), query, SearchOptions{Project: project, Limit: 10})
			if err != nil {
				t.Fatalf("search previews: %v", err)
			}
			if len(results) != 1 || results[0].TopicKey == nil || *results[0].TopicKey != topicKey {
				t.Fatalf("topic key = %#v, want %q; results=%+v", results, topicKey, results)
			}
		})
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: sessionID,
		Type:      "bugfix",
		Title:     "Preview without topic key",
		Content:   "Search previews retain nil topic keys.",
		Project:   project,
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add observation without topic key: %v", err)
	}
	results, err := s.SearchPreviewsContext(context.Background(), "without topic", SearchOptions{Project: project, Limit: 10})
	if err != nil {
		t.Fatalf("search previews without topic key: %v", err)
	}
	if len(results) != 1 || results[0].TopicKey != nil {
		t.Fatalf("topic key = %#v, want nil; results=%+v", results, results)
	}
}

func TestSearch_WeightedBM25Ranking(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateSession("s-bm25", "engram", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Observation A: query term in title (weight 5.0)
	idA, err := s.AddObservation(AddObservationParams{
		SessionID: "s-bm25",
		Type:      "decision",
		Title:     "banana apple grape",
		Content:   "nothing here",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation A: %v", err)
	}

	// Observation B: query term in content (weight 1.0)
	idB, err := s.AddObservation(AddObservationParams{
		SessionID: "s-bm25",
		Type:      "decision",
		Title:     "nothing here",
		Content:   "banana apple grape",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation B: %v", err)
	}

	results, err := s.Search("banana", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}

	if len(results) < 2 {
		t.Fatalf("expected at least 2 results, got %d", len(results))
	}

	// Since we order by rank, and rank is BM25, the title match (A) should be first (more relevant).
	if results[0].ID != idA {
		t.Errorf("expected observation A (title match) to rank higher than B (content match); got first: %d (title: %q, rank: %v), second: %d (title: %q, rank: %v)",
			results[0].ID, results[0].Title, results[0].Rank, results[1].ID, results[1].Title, results[1].Rank)
	}
	if results[1].ID != idB {
		t.Errorf("expected observation B (content match) to rank second; got second: %d (title: %q, rank: %v)",
			results[1].ID, results[1].Title, results[1].Rank)
	}
}

func TestSearchContext_AlreadyCanceled(t *testing.T) {
	s := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	results, err := s.SearchContext(ctx, "unreachable", SearchOptions{Project: "engram", Limit: 10})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got results=%v err=%v", results, err)
	}
	if results != nil {
		t.Fatalf("expected no results from canceled search, got %v", results)
	}
}

func TestFTSQueryLengthLimit(t *testing.T) {
	s := newTestStore(t)
	atLimit := strings.Repeat("abc", 21_845) + "a"
	if got := len(atLimit); got != 65_536 {
		t.Fatalf("at-limit query length = %d, want 65536", got)
	}
	tooLarge := atLimit + "a"
	if got := len(tooLarge); got != 65_537 {
		t.Fatalf("oversized query length = %d, want 65537", got)
	}
	runeTooLarge := strings.Repeat("é", 32_769)
	if got := utf8.RuneCountInString(runeTooLarge); got != 32_769 {
		t.Fatalf("rune-oversized query rune count = %d, want 32769", got)
	}
	if got := len(runeTooLarge); got != 65_538 {
		t.Fatalf("rune-oversized query byte length = %d, want 65538", got)
	}

	if err := validateFTSQueryLength(atLimit); err != nil {
		t.Fatalf("query at 65536 bytes: %v", err)
	}

	for _, tc := range []struct {
		name string
		run  func(context.Context, string) error
	}{
		{
			name: "search",
			run: func(_ context.Context, query string) error {
				_, err := s.Search(query, SearchOptions{Project: "engram", Limit: 10})
				return err
			},
		},
		{
			name: "search context",
			run: func(ctx context.Context, query string) error {
				_, err := s.SearchContext(ctx, query, SearchOptions{Project: "engram", Limit: 10})
				return err
			},
		},
		{
			name: "prompts",
			run: func(_ context.Context, query string) error {
				_, err := s.SearchPrompts(query, "engram", 10)
				return err
			},
		},
	} {
		t.Run(tc.name+"/65536 bytes", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := tc.run(ctx, atLimit); err != nil {
				t.Fatalf("query at 65536 bytes: %v", err)
			}
		})

		for _, query := range []struct {
			name string
			text string
			want string
		}{
			{
				name: "65537 bytes",
				text: tooLarge,
				want: "fts query too large: got 65537 bytes; maximum is 65536 bytes; shorten the query and retry",
			},
			{
				name: "32769 runes and 65538 bytes",
				text: runeTooLarge,
				want: "fts query too large: got 65538 bytes; maximum is 65536 bytes; shorten the query and retry",
			},
		} {
			t.Run(tc.name+"/"+query.name, func(t *testing.T) {
				if err := tc.run(context.Background(), query.text); err == nil {
					t.Fatalf("query at %s returned nil error", query.name)
				} else if !errors.Is(err, ErrFTSQueryTooLarge) {
					t.Fatalf("oversized query error = %v, want ErrFTSQueryTooLarge", err)
				} else if got := err.Error(); got != query.want {
					t.Fatalf("oversized query error = %q, want %q", got, query.want)
				}
			})
		}
	}
}

func TestShortTermFTSQueryTermLimit(t *testing.T) {
	s := newTestStore(t)
	queryWithTerms := func(count int) string {
		return strings.TrimSpace(strings.Repeat("x ", count))
	}

	atLimit := queryWithTerms(768)
	if got := len(atLimit); got >= maxFTSQueryBytes {
		t.Fatalf("at-limit short-term query length = %d, want below %d bytes", got, maxFTSQueryBytes)
	}
	tooManyTerms := queryWithTerms(769)
	longTerms := strings.TrimSpace(strings.Repeat("term ", 769))
	want := "fts query too large: got 769 terms; maximum is 768 terms for short-term search; shorten the query and retry"

	searches := []struct {
		name string
		run  func(string) error
	}{
		{
			name: "observations",
			run: func(query string) error {
				_, err := s.SearchContext(context.Background(), query, SearchOptions{Project: "engram", Limit: 10})
				return err
			},
		},
		{
			name: "prompts",
			run: func(query string) error {
				_, err := s.SearchPrompts(query, "engram", 10)
				return err
			},
		},
	}

	for _, tc := range searches {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(atLimit); err != nil {
				t.Fatalf("query at 768 short terms: %v", err)
			}
			if err := tc.run(longTerms); err != nil {
				t.Fatalf("query with 769 non-short FTS terms: %v", err)
			}
			if err := tc.run(tooManyTerms); err == nil {
				t.Fatal("query at 769 short terms returned nil error")
			} else if !errors.Is(err, ErrFTSQueryTooLarge) {
				t.Fatalf("over-term query error = %v, want ErrFTSQueryTooLarge", err)
			} else if got := err.Error(); got != want {
				t.Fatalf("over-term query error = %q, want %q", got, want)
			}
		})
	}

	t.Run("mixed short and long terms", func(t *testing.T) {
		mixedTerms := func(count int) string {
			return "x " + strings.TrimSpace(strings.Repeat("term ", count-1))
		}

		for _, tc := range searches {
			t.Run(tc.name, func(t *testing.T) {
				if err := tc.run(mixedTerms(768)); err != nil {
					t.Fatalf("query at 768 mixed terms: %v", err)
				}
				if err := tc.run(mixedTerms(769)); err == nil {
					t.Fatal("query at 769 mixed terms returned nil error")
				} else if !errors.Is(err, ErrFTSQueryTooLarge) {
					t.Fatalf("over-term query error = %v, want ErrFTSQueryTooLarge", err)
				}
			})
		}
	})
}

func TestFTSQueriesUseFTSFirstCrossJoin(t *testing.T) {
	searchQuery, _ := buildSearchFTSQuery(`"memory"`, SearchOptions{}, 10)
	for _, tc := range []struct {
		name      string
		query     string
		crossJoin string
	}{
		{"search", searchQuery, "CROSS JOIN observations o ON o.id = fts.rowid"},
		{"find candidates", findCandidatesFTSQuery, "CROSS JOIN observations o ON o.id = fts.rowid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.query, tc.crossJoin) {
				t.Fatalf("expected FTS-first CROSS JOIN, got query:\n%s", tc.query)
			}
		})
	}

	s := newTestStore(t)
	for _, session := range []struct {
		id      string
		project string
	}{
		{"fts-plan-alpha", "alpha"},
		{"fts-plan-beta", "beta"},
	} {
		if err := s.CreateSession(session.id, session.project, "/tmp/"+session.project); err != nil {
			t.Fatalf("create %s session: %v", session.project, err)
		}
	}
	for _, prompt := range []AddPromptParams{
		{SessionID: "fts-plan-alpha", Content: "orbit alpha first", Project: "alpha"},
		{SessionID: "fts-plan-alpha", Content: "orbit alpha second", Project: "alpha"},
		{SessionID: "fts-plan-beta", Content: "orbit beta", Project: "beta"},
	} {
		if _, err := s.AddPrompt(prompt); err != nil {
			t.Fatalf("add %s prompt: %v", prompt.Project, err)
		}
	}

	var executedSQL string
	var executedArgs []any
	originalQueryIt := s.hooks.queryIt
	s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
		executedSQL = query
		executedArgs = append([]any(nil), args...)
		rows, err := db.Query(query, args...)
		if err != nil {
			return nil, err
		}
		return sqlRowScanner{rows: rows}, nil
	}
	t.Cleanup(func() { s.hooks.queryIt = originalQueryIt })

	prompts, err := s.SearchPrompts("orbit", "alpha", 1)
	if err != nil {
		t.Fatalf("SearchPrompts: %v", err)
	}
	if len(prompts) != 1 || prompts[0].Project != "alpha" {
		t.Fatalf("SearchPrompts project/limit result = %+v, want one alpha prompt", prompts)
	}
	if !strings.Contains(executedSQL, "FROM prompts_fts fts") {
		t.Fatalf("SearchPrompts did not execute the prompts FTS query:\n%s", executedSQL)
	}
	if !strings.Contains(executedSQL, "CROSS JOIN user_prompts p ON p.id = fts.rowid") {
		t.Fatalf("SearchPrompts did not execute an FTS-first CROSS JOIN:\n%s", executedSQL)
	}
	if !reflect.DeepEqual(executedArgs, []any{`"orbit"`, "alpha", 1}) {
		t.Fatalf("SearchPrompts arguments = %#v, want %#v", executedArgs, []any{`"orbit"`, "alpha", 1})
	}

	rows, err := s.DB().Query("EXPLAIN QUERY PLAN "+executedSQL, executedArgs...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan plan row: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}

	ftsScan, rowIDLookup := -1, -1
	for i, detail := range plan {
		if strings.Contains(detail, "idx_prompts_project") {
			t.Fatalf("project index drives prompt FTS search: %v", plan)
		}
		if strings.Contains(detail, "fts VIRTUAL TABLE") {
			ftsScan = i
		}
		if strings.Contains(detail, "p USING INTEGER PRIMARY KEY") {
			rowIDLookup = i
		}
	}
	if ftsScan == -1 || rowIDLookup == -1 || ftsScan >= rowIDLookup {
		t.Fatalf("expected prompts_fts scan before user_prompts rowid lookup, got %v", plan)
	}
}

// TestSanitizeFTS verifies sanitizeFTS escapes interior double-quotes per FTS5
// string-literal rules, preventing "unterminated string" crashes on inputs like
// `hello"world`. See issue #574.
func TestSanitizeFTS(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"plain word", "foo", `"foo"`},
		{"multiple words", "fix auth bug", `"fix" "auth" "bug"`},
		{"interior double-quote (the bug)", `foo"bar`, `"foo""bar"`},
		{"already quoted", `"hello"`, `"hello"`},
		{"multiple interior quotes", `a"b"c`, `"a""b""c"`},
		{"just quotes", `""`, `""`},
		{"mixed quote and plain", `hello"world test`, `"hello""world" "test"`},
		{"empty input", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeFTS(tc.input)
			if got != tc.want {
				t.Errorf("sanitizeFTS(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestListQuarantinedPulledSessionEvidenceScopesByProject proves the doctor
// surface for skipped pull mutations is project-scoped and reports the remote
// coordinates an operator needs to locate the dropped data.
func TestListQuarantinedPulledSessionEvidenceScopesByProject(t *testing.T) {
	s := newTestStore(t)
	mutations := []SyncMutation{
		{Seq: 1, Entity: SyncEntitySession, EntityKey: "\t", Op: SyncOpUpsert, Payload: `{"id":"","project":"engram","directory":"/a"}`},
		{Seq: 2, Entity: SyncEntitySession, EntityKey: "\n", Op: SyncOpUpsert, Payload: `{"id":"","project":"other","directory":"/b"}`},
	}
	for _, mutation := range mutations {
		if err := s.ApplyPulledMutation(DefaultSyncTargetKey, mutation); err != nil {
			t.Fatalf("ApplyPulledMutation seq=%d: %v", mutation.Seq, err)
		}
	}

	scoped, err := s.ListQuarantinedPulledSessionEvidence("engram")
	if err != nil {
		t.Fatalf("ListQuarantinedPulledSessionEvidence: %v", err)
	}
	if len(scoped) != 1 || scoped[0].RemoteSeq != 1 || scoped[0].EntityKey != "\t" || scoped[0].Project != "engram" {
		t.Fatalf("scoped evidence=%+v", scoped)
	}
	if scoped[0].ReasonCode != SyncSessionIdentityInvalidReasonCode || scoped[0].TargetKey != DefaultSyncTargetKey || scoped[0].Op != SyncOpUpsert {
		t.Fatalf("scoped evidence=%+v", scoped)
	}

	all, err := s.ListQuarantinedPulledSessionEvidence("")
	if err != nil || len(all) != 2 {
		t.Fatalf("unscoped evidence=%+v, err=%v", all, err)
	}
	if all[0].RemoteSeq != 1 || all[1].RemoteSeq != 2 {
		t.Fatalf("unscoped evidence is not ordered by remote seq: %+v", all)
	}

	state, err := s.GetSyncState(DefaultSyncTargetKey)
	if err != nil || state.LastPulledSeq != 2 {
		t.Fatalf("sync state=%+v, err=%v; cursor must advance past quarantined mutations", state, err)
	}
}

// TestAddObservationRejectsEmptyTitle pins the write-time guard for #459: an
// observation without a usable title must never reach the observations table,
// because it also enqueues a cloud upsert the sync validators reject, which
// blocks every later mutation for the project.
func TestAddObservationRejectsEmptyTitle(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-title-guard", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	countMutations := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ?`, SyncEntityObservation).Scan(&n); err != nil {
			t.Fatalf("count sync mutations: %v", err)
		}
		return n
	}
	countObservations := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&n); err != nil {
			t.Fatalf("count observations: %v", err)
		}
		return n
	}

	cases := []struct {
		name  string
		title string
	}{
		{"empty title", ""},
		{"whitespace only title", "   "},
		// stripPrivateTags trims the value, so a title made only of blank
		// characters is still empty after stripping. The guard runs on the
		// post-strip title precisely so redaction cannot smuggle one through.
		{"title empty after stripping private tags", " \t\n "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutationsBefore := countMutations()
			observationsBefore := countObservations()

			id, err := s.AddObservation(AddObservationParams{
				SessionID: "s-title-guard",
				Type:      "note",
				Title:     tc.title,
				Content:   "content that is perfectly valid",
				Project:   "engram",
				Scope:     "project",
			})
			if !errors.Is(err, ErrObservationTitleRequired) {
				t.Fatalf("expected ErrObservationTitleRequired, got id=%d err=%v", id, err)
			}
			if id != 0 {
				t.Fatalf("expected no observation id, got %d", id)
			}
			if got := countObservations(); got != observationsBefore {
				t.Fatalf("expected no observation persisted, count went %d → %d", observationsBefore, got)
			}
			if got := countMutations(); got != mutationsBefore {
				t.Fatalf("expected no sync mutation enqueued, count went %d → %d", mutationsBefore, got)
			}
		})
	}
}

// TestAddObservationAcceptsValidTitle pins that the #459 guard does not change
// behaviour for observations that already carry a usable title, including a
// title whose private tags collapse into the redaction marker.
func TestAddObservationAcceptsValidTitle(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if err := s.CreateSession("s-title-ok", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	cases := []struct {
		name      string
		title     string
		wantTitle string
	}{
		{"plain title", "  Reject empty titles  ", "Reject empty titles"},
		{"title reduced to redaction marker", "<private>secret</private>", "[REDACTED]"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := s.AddObservation(AddObservationParams{
				SessionID: "s-title-ok",
				Type:      "note",
				Title:     tc.title,
				Content:   "content for " + tc.name,
				Project:   "engram",
				Scope:     "project",
			})
			if err != nil {
				t.Fatalf("add observation: %v", err)
			}
			obs, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get observation: %v", err)
			}
			if obs.Title != tc.wantTitle {
				t.Fatalf("expected title %q, got %q", tc.wantTitle, obs.Title)
			}

			var mutations int
			if err := s.db.QueryRow(
				`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`,
				SyncEntityObservation, obs.SyncID,
			).Scan(&mutations); err != nil {
				t.Fatalf("count sync mutations: %v", err)
			}
			if mutations != 1 {
				t.Fatalf("expected 1 sync mutation for %s, got %d", obs.SyncID, mutations)
			}
		})
	}
}

// TestValidateObservationTitleMatchesSyncPayloadRule pins that the write-time
// guard and the sync payload validator agree on what a missing title is, so the
// rule keeps living in exactly one place.
func TestValidateObservationTitleMatchesSyncPayloadRule(t *testing.T) {
	cases := []struct {
		name  string
		title string
		valid bool
	}{
		{"empty", "", false},
		{"whitespace", "   ", false},
		{"present", "Real title", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateObservationTitle(tc.title)
			if tc.valid && err != nil {
				t.Fatalf("expected title %q to be accepted, got %v", tc.title, err)
			}
			if !tc.valid && !errors.Is(err, ErrObservationTitleRequired) {
				t.Fatalf("expected ErrObservationTitleRequired for %q, got %v", tc.title, err)
			}

			payload, marshalErr := json.Marshal(map[string]string{
				"sync_id":    "obs-1",
				"session_id": "s-1",
				"type":       "note",
				"title":      tc.title,
				"content":    "content",
				"scope":      "project",
			})
			if marshalErr != nil {
				t.Fatalf("marshal payload: %v", marshalErr)
			}
			result := ValidateSyncMutationPayload(SyncEntityObservation, SyncOpUpsert, string(payload), "obs-1")
			missingTitle := false
			for _, field := range result.MissingFields {
				if field == "title" {
					missingTitle = true
				}
			}
			if missingTitle == tc.valid {
				t.Fatalf("validator disagrees with write guard for %q: missing_fields=%v", tc.title, result.MissingFields)
			}
		})
	}
}

func TestUpdateObservationRejectsBlankTitleWithoutSideEffects(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-update-title-guard", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-update-title-guard",
		Type:      "note",
		Title:     "Original title",
		Content:   "Original content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	before, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("get original observation: %v", err)
	}
	countMutations := func() int {
		t.Helper()
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, before.SyncID).Scan(&count); err != nil {
			t.Fatalf("count observation mutations: %v", err)
		}
		return count
	}
	mutationsBefore := countMutations()

	for _, title := range []string{"", " \t\n "} {
		title := title
		t.Run(fmt.Sprintf("title %q", title), func(t *testing.T) {
			_, err := s.UpdateObservation(id, UpdateObservationParams{Title: &title})
			if !errors.Is(err, ErrObservationTitleRequired) {
				t.Fatalf("expected ErrObservationTitleRequired, got %v", err)
			}
			after, err := s.GetObservation(id)
			if err != nil {
				t.Fatalf("get observation after rejected update: %v", err)
			}
			if after.Title != before.Title || after.Content != before.Content || after.RevisionCount != before.RevisionCount {
				t.Fatalf("rejected update changed observation: before=%#v after=%#v", before, after)
			}
			if got := countMutations(); got != mutationsBefore {
				t.Fatalf("rejected update enqueued a mutation: got %d, want %d", got, mutationsBefore)
			}
		})
	}
}

func TestUpdateObservationAcceptsPrivateTagOnlyTitle(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "engram")
	if err := s.CreateSession("s-update-redaction", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-update-redaction",
		Type:      "note",
		Title:     "Original title",
		Content:   "Original content",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	title := "<private>secret</private>"
	updated, err := s.UpdateObservation(id, UpdateObservationParams{Title: &title})
	if err != nil {
		t.Fatalf("update observation: %v", err)
	}
	if updated.Title != "[REDACTED]" {
		t.Fatalf("expected redacted title, got %q", updated.Title)
	}

	var mutationCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntityObservation, updated.SyncID).Scan(&mutationCount); err != nil {
		t.Fatalf("count observation mutations: %v", err)
	}
	if mutationCount != 2 {
		t.Fatalf("expected exactly two observation mutations (create and update), got %d", mutationCount)
	}
	var mutation SyncMutation
	if err := s.db.QueryRow(`SELECT op, payload FROM sync_mutations WHERE entity = ? AND entity_key = ? ORDER BY seq DESC LIMIT 1`, SyncEntityObservation, updated.SyncID).Scan(&mutation.Op, &mutation.Payload); err != nil {
		t.Fatalf("load update mutation: %v", err)
	}
	if mutation.Op != SyncOpUpsert {
		t.Fatalf("expected update mutation op %q, got %q", SyncOpUpsert, mutation.Op)
	}
	if validation := ValidateSyncMutationPayload(SyncEntityObservation, mutation.Op, mutation.Payload, updated.SyncID); len(validation.MissingFields) != 0 || validation.ReasonCode != "" {
		t.Fatalf("expected valid update mutation, got %#v", validation)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(mutation.Payload), &payload); err != nil {
		t.Fatalf("decode update mutation payload: %v", err)
	}
	if payload["title"] != "[REDACTED]" {
		t.Fatalf("expected redacted title in update payload, got %#v", payload["title"])
	}
}

// ─── ContextOptions tests (issue #163) ──────────────────────────────────────
//
// FormatContextWithOptions caps each of the 4 sections independently via
// ContextOptions (0 = legacy default, >0 = cap, <0 = omit the section and
// its header) and can compact observation-shaped bullets. FormatContext is
// now a thin wrapper delegating to FormatContextWithOptions with a
// zero-value ContextOptions{}.

// TestFormatContextWithOptionsErrorBranches exercises the four early
// `return "", err` branches in FormatContextWithOptions (Sessions, Pinned,
// Observations, Prompts) that TestFormatContextWithOptions (below) never
// reaches because every fetch there succeeds. Each subtest closes the
// store's DB first, so whichever fetch runs first fails — per the fetch
// order in FormatContextWithOptions (Sessions, then Pinned, then
// Observations, then Prompts), each subtest omits (opts < 0) every section
// ahead of the one under test so that section's fetch is the one that
// actually runs and fails.
func TestFormatContextWithOptionsErrorBranches(t *testing.T) {
	t.Run("sessions fetch error", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := s.FormatContextWithOptions("engram", "project", ContextOptions{}); err == nil {
			t.Fatal("expected error when the Sessions fetch fails on a closed db")
		}
	})

	t.Run("pinned fetch error", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1}); err == nil {
			t.Fatal("expected error when the Pinned fetch fails on a closed db")
		}
	})

	t.Run("observations fetch error", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Pinned: -1}); err == nil {
			t.Fatal("expected error when the Observations fetch fails on a closed db")
		}
	})

	t.Run("prompts fetch error", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Pinned: -1, Observations: -1}); err == nil {
			t.Fatal("expected error when the Prompts fetch fails on a closed db")
		}
	})
}

// TestFormatContextWithOptions seeds enough rows per section (more than
// every legacy default) so defaults, explicit caps, and omission are all
// distinguishable from "everything". cfg.MaxContextResults is pinned to 3
// so the Observations legacy default is a known, assertable number.
func TestFormatContextWithOptions(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour
	cfg.MaxContextResults = 3
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// 7 sessions: more than the legacy Sessions=5 default.
	for i := 0; i < 7; i++ {
		if err := s.CreateSession(fmt.Sprintf("ctx-sess-%d", i), "engram", "/tmp/engram"); err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
	}

	// 12 prompts: more than the legacy Prompts=10 default.
	for i := 0; i < 12; i++ {
		if _, err := s.AddPrompt(AddPromptParams{
			SessionID: "ctx-sess-0",
			Content:   fmt.Sprintf("prompt body %d", i),
			Project:   "engram",
		}); err != nil {
			t.Fatalf("add prompt %d: %v", i, err)
		}
	}

	// 5 unpinned observations with long multi-line bodies: more than
	// cfg.MaxContextResults=3, and enough content for Compact to visibly drop.
	for i := 0; i < 5; i++ {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "ctx-sess-0",
			Type:      "decision",
			Title:     fmt.Sprintf("obs-%d", i),
			Content:   fmt.Sprintf("## Goal\nLine one for obs %d\n\n## Details\nLorem ipsum dolor sit amet, a long body Compact mode should drop entirely.", i),
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add obs %d: %v", i, err)
		}
	}

	// 4 pinned observations: PinnedObservations has no legacy cap, so all 4
	// must survive the zero-value default and only a positive Pinned should
	// trim them.
	for i := 0; i < 4; i++ {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "ctx-sess-0",
			Type:      "architecture",
			Title:     fmt.Sprintf("pin-%d", i),
			Content:   fmt.Sprintf("Pinned body %d with a Lorem ipsum preview Compact should drop.", i),
			Project:   "engram",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add pinned obs %d: %v", i, err)
		}
		if err := s.PinObservation(id); err != nil {
			t.Fatalf("pin obs %d: %v", i, err)
		}
	}

	legacyCtx, err := s.FormatContext("engram", "project")
	if err != nil {
		t.Fatalf("format context legacy: %v", err)
	}

	// ── Zero-value: the mandating test. FormatContextWithOptions with a
	// zero-value ContextOptions must reproduce FormatContext byte-for-byte,
	// since FormatContext is now defined purely as that delegation.
	t.Run("zero value matches legacy FormatContext byte-for-byte", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{})
		if err != nil {
			t.Fatalf("format context zero-value: %v", err)
		}
		if got != legacyCtx {
			t.Fatalf("zero-value ContextOptions must match legacy FormatContext output.\nzero-value:\n%s\nlegacy:\n%s", got, legacyCtx)
		}
	})

	// ── The zero-value output must actually carry the documented legacy
	// numbers (5/10/cfg.MaxContextResults/unlimited), not just agree with
	// itself — guards against both defaults drifting together silently.
	t.Run("zero value applies the documented legacy defaults", func(t *testing.T) {
		if got := strings.Count(legacyCtx, "- **engram** ("); got != 5 {
			t.Fatalf("expected legacy default of 5 sessions, got %d\n%s", got, legacyCtx)
		}
		if got := strings.Count(legacyCtx, "prompt body "); got != 10 {
			t.Fatalf("expected legacy default of 10 prompts, got %d\n%s", got, legacyCtx)
		}
		if got := strings.Count(legacyCtx, "- [decision] **obs-"); got != 3 {
			t.Fatalf("expected legacy default of cfg.MaxContextResults=3 observations, got %d\n%s", got, legacyCtx)
		}
		if got := strings.Count(legacyCtx, "- [architecture] **pin-"); got != 4 {
			t.Fatalf("expected legacy default of unlimited (4) pinned, got %d\n%s", got, legacyCtx)
		}
	})

	t.Run("positive Sessions caps only sessions", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: 2})
		if err != nil {
			t.Fatalf("format context Sessions=2: %v", err)
		}
		if n := strings.Count(got, "- **engram** ("); n != 2 {
			t.Fatalf("expected 2 sessions under Sessions=2, got %d\n%s", n, got)
		}
		if n := strings.Count(got, "prompt body "); n != 10 {
			t.Fatalf("Sessions cap must not affect prompts, got %d\n%s", n, got)
		}
		if n := strings.Count(got, "- [decision] **obs-"); n != 3 {
			t.Fatalf("Sessions cap must not affect observations, got %d\n%s", n, got)
		}
		if n := strings.Count(got, "- [architecture] **pin-"); n != 4 {
			t.Fatalf("Sessions cap must not affect pinned, got %d\n%s", n, got)
		}
	})

	t.Run("negative Sessions omits the section and its header", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1})
		if err != nil {
			t.Fatalf("format context Sessions=-1: %v", err)
		}
		if strings.Contains(got, "### Recent Sessions") {
			t.Fatalf("expected Recent Sessions header omitted, got:\n%s", got)
		}
		if strings.Contains(got, "- **engram** (") {
			t.Fatalf("expected no session bullets, got:\n%s", got)
		}
		if !strings.Contains(got, "### Recent Observations") {
			t.Fatalf("Sessions omission must not touch other sections, got:\n%s", got)
		}
	})

	t.Run("positive Prompts caps only prompts", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Prompts: 3})
		if err != nil {
			t.Fatalf("format context Prompts=3: %v", err)
		}
		if n := strings.Count(got, "prompt body "); n != 3 {
			t.Fatalf("expected 3 prompts under Prompts=3, got %d\n%s", n, got)
		}
		if n := strings.Count(got, "- **engram** ("); n != 5 {
			t.Fatalf("Prompts cap must not affect sessions, got %d\n%s", n, got)
		}
	})

	t.Run("negative Prompts omits the section and its header", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Prompts: -1})
		if err != nil {
			t.Fatalf("format context Prompts=-1: %v", err)
		}
		if strings.Contains(got, "### Recent User Prompts") {
			t.Fatalf("expected Recent User Prompts header omitted, got:\n%s", got)
		}
		if strings.Contains(got, "prompt body ") {
			t.Fatalf("expected no prompt bullets, got:\n%s", got)
		}
		if !strings.Contains(got, "### Pinned") {
			t.Fatalf("Prompts omission must not touch other sections, got:\n%s", got)
		}
	})

	t.Run("positive Observations caps only observations", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Observations: 1})
		if err != nil {
			t.Fatalf("format context Observations=1: %v", err)
		}
		if n := strings.Count(got, "- [decision] **obs-"); n != 1 {
			t.Fatalf("expected 1 observation under Observations=1, got %d\n%s", n, got)
		}
		if n := strings.Count(got, "- [architecture] **pin-"); n != 4 {
			t.Fatalf("Observations cap must not affect pinned, got %d\n%s", n, got)
		}
	})

	t.Run("negative Observations omits the section and its header", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Observations: -1})
		if err != nil {
			t.Fatalf("format context Observations=-1: %v", err)
		}
		if strings.Contains(got, "### Recent Observations") {
			t.Fatalf("expected Recent Observations header omitted, got:\n%s", got)
		}
		if strings.Contains(got, "- [decision] **obs-") {
			t.Fatalf("expected no observation bullets, got:\n%s", got)
		}
		if !strings.Contains(got, "### Pinned") {
			t.Fatalf("Observations omission must not touch other sections, got:\n%s", got)
		}
	})

	t.Run("positive Pinned caps only pinned", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Pinned: 2})
		if err != nil {
			t.Fatalf("format context Pinned=2: %v", err)
		}
		if n := strings.Count(got, "- [architecture] **pin-"); n != 2 {
			t.Fatalf("expected 2 pinned under Pinned=2, got %d\n%s", n, got)
		}
		if n := strings.Count(got, "- [decision] **obs-"); n != 3 {
			t.Fatalf("Pinned cap must not affect observations, got %d\n%s", n, got)
		}
	})

	t.Run("negative Pinned omits the section and its header", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Pinned: -1})
		if err != nil {
			t.Fatalf("format context Pinned=-1: %v", err)
		}
		if strings.Contains(got, "### Pinned") {
			t.Fatalf("expected Pinned header omitted, got:\n%s", got)
		}
		if strings.Contains(got, "- [architecture] **pin-") {
			t.Fatalf("expected no pinned bullets, got:\n%s", got)
		}
		if !strings.Contains(got, "### Recent Observations") {
			t.Fatalf("Pinned omission must not touch other sections, got:\n%s", got)
		}
	})

	t.Run("Compact drops body previews from observation and pinned bullets only", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Compact: true})
		if err != nil {
			t.Fatalf("format context Compact: %v", err)
		}
		if strings.Contains(got, "Lorem ipsum") {
			t.Fatalf("Compact should drop body previews, got:\n%s", got)
		}
		if !strings.Contains(got, "- [decision] **obs-4**\n") {
			t.Fatalf("Compact should keep observation titles bullet-only, got:\n%s", got)
		}
		if !strings.Contains(got, "- [architecture] **pin-3**\n") {
			t.Fatalf("Compact should keep pinned titles bullet-only, got:\n%s", got)
		}
		if !strings.Contains(got, "prompt body ") {
			t.Fatalf("Compact must not affect prompt bullets, got:\n%s", got)
		}
		if len(got) >= len(legacyCtx) {
			t.Fatalf("Compact output (%d) should be smaller than legacy output (%d)", len(got), len(legacyCtx))
		}
	})
}

func TestFormatContextWithOptionsMaxBytes(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("context-budget", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "context-budget",
		Project:   "engram",
		Scope:     "project",
		Type:      "note",
		Title:     strings.Repeat("ASCII title ", 20),
		Content:   "context budget test",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	base := ContextOptions{Sessions: -1, Pinned: -1, Prompts: -1}
	unbounded, err := s.FormatContextWithOptions("engram", "project", base)
	if err != nil {
		t.Fatalf("format unbounded context: %v", err)
	}

	t.Run("zero preserves the unbounded output byte-for-byte", func(t *testing.T) {
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{
			Sessions: -1, Pinned: -1, Prompts: -1, MaxBytes: 0,
		})
		if err != nil {
			t.Fatalf("format zero-budget context: %v", err)
		}
		if got != unbounded {
			t.Fatalf("MaxBytes=0 changed context output\ngot:\n%s\nwant:\n%s", got, unbounded)
		}
	})

	t.Run("ASCII context never exceeds the requested budget", func(t *testing.T) {
		const maxBytes = 96
		if len(unbounded) <= maxBytes {
			t.Fatalf("test fixture must exceed %d bytes, got %d", maxBytes, len(unbounded))
		}
		got, err := s.FormatContextWithOptions("engram", "project", ContextOptions{
			Sessions: -1, Pinned: -1, Prompts: -1, MaxBytes: maxBytes,
		})
		if err != nil {
			t.Fatalf("format bounded context: %v", err)
		}
		if len(got) > maxBytes {
			t.Fatalf("context is %d bytes, exceeds budget %d", len(got), maxBytes)
		}
		if !strings.HasSuffix(got, contextTruncationMarker) {
			t.Fatalf("truncated context missing marker: %q", got)
		}
		if !strings.Contains(got, "ASCII title") {
			t.Fatalf("expected retained ASCII context before truncation, got %q", got)
		}
	})
}

func TestUnenrolledProjectMutationsDoNotEnqueueForSessionObservationAndPrompt(t *testing.T) {
	s := newTestStore(t)
	const project = "unenrolled-guard"
	if err := s.CreateSession("unenrolled-guard-session", project, "/tmp/unenrolled-guard"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "unenrolled-guard-session", Type: "decision", Title: "local only", Content: "no cloud backlog", Project: project, Scope: "project"}); err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{SessionID: "unenrolled-guard-session", Content: "local only", Project: project}); err != nil {
		t.Fatalf("AddPrompt: %v", err)
	}
	if got := scalarInt(t, s, `SELECT COUNT(*) FROM sync_mutations WHERE project = ?`, project); got != 0 {
		t.Fatalf("unenrolled project queued %d mutations, want 0", got)
	}
}

func TestUnenrolledDeleteSupersedesPendingLegacyMutations(t *testing.T) {
	t.Run("session", func(t *testing.T) {
		s := newTestStore(t)
		const project = "unenrolled-session"
		if err := s.EnrollProject(project); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSession("unenrolled-session-id", project, "/tmp/unenrolled-session"); err != nil {
			t.Fatal(err)
		}
		if err := s.UnenrollProject(project); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteSession("unenrolled-session-id"); err != nil {
			t.Fatal(err)
		}
		assertLegacyMutationSuperseded(t, s, project, SyncEntitySession, "unenrolled-session-id")
	})

	t.Run("prompt", func(t *testing.T) {
		s := newTestStore(t)
		const project = "unenrolled-prompt"
		if err := s.EnrollProject(project); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSession("unenrolled-prompt-session", project, "/tmp/unenrolled-prompt"); err != nil {
			t.Fatal(err)
		}
		promptID, err := s.AddPrompt(AddPromptParams{SessionID: "unenrolled-prompt-session", Content: "retire pending upsert", Project: project})
		if err != nil {
			t.Fatal(err)
		}
		var syncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM user_prompts WHERE id = ?`, promptID).Scan(&syncID); err != nil {
			t.Fatal(err)
		}
		if err := s.UnenrollProject(project); err != nil {
			t.Fatal(err)
		}
		if err := s.DeletePrompt(promptID); err != nil {
			t.Fatal(err)
		}
		assertLegacyMutationSuperseded(t, s, project, SyncEntityPrompt, syncID)
	})

	t.Run("observation", func(t *testing.T) {
		s := newTestStore(t)
		const project = "unenrolled-observation"
		if err := s.EnrollProject(project); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSession("unenrolled-observation-session", project, "/tmp/unenrolled-observation"); err != nil {
			t.Fatal(err)
		}
		observationID, err := s.AddObservation(AddObservationParams{SessionID: "unenrolled-observation-session", Type: "decision", Title: "retire pending upsert", Content: "delete while unenrolled", Project: project, Scope: "project"})
		if err != nil {
			t.Fatal(err)
		}
		var syncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, observationID).Scan(&syncID); err != nil {
			t.Fatal(err)
		}
		if err := s.UnenrollProject(project); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteObservation(observationID, false); err != nil {
			t.Fatal(err)
		}
		assertLegacyMutationSuperseded(t, s, project, SyncEntityObservation, syncID)
	})
}

func assertLegacyMutationSuperseded(t *testing.T, s *Store, project, entity, entityKey string) {
	t.Helper()
	var disposition, reason string
	if err := s.db.QueryRow(`SELECT disposition, ifnull(disposition_reason, '') FROM sync_mutations WHERE project = ? AND entity = ? AND entity_key = ? AND op = ? AND source = ?`, project, entity, entityKey, SyncOpUpsert, SyncSourceLocal).Scan(&disposition, &reason); err != nil {
		t.Fatalf("read legacy mutation: %v", err)
	}
	if disposition != "superseded" || strings.TrimSpace(reason) == "" {
		t.Fatalf("legacy mutation disposition=%q reason=%q, want auditable superseded disposition", disposition, reason)
	}
}

func TestLimitContextBytesUTF8AndSmallBudget(t *testing.T) {
	input := "prefix café" + strings.Repeat("界", 10)
	maxBytes := len(contextTruncationMarker) + len("prefix caf") + 1
	got := limitContextBytes(input, maxBytes)
	if got != "prefix caf"+contextTruncationMarker {
		t.Fatalf("UTF-8 truncation = %q, want %q", got, "prefix caf"+contextTruncationMarker)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("UTF-8 truncation produced invalid UTF-8: %q", got)
	}

	smallBudget := len(contextTruncationMarker) - 1
	got = limitContextBytes(input, smallBudget)
	if len(got) > smallBudget {
		t.Fatalf("small budget output is %d bytes, exceeds %d", len(got), smallBudget)
	}
	if strings.Contains(got, contextTruncationMarker) {
		t.Fatalf("marker must not be emitted when it does not fit: %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("small budget output produced invalid UTF-8: %q", got)
	}
}

func TestRuntimeSessionRegistrationPersistsLocalLease(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "runtime-project")

	if err := s.StartSessionWithOwnershipMode("runtime-session", "runtime-project", "/runtime", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("register runtime session: %v", err)
	}

	session, err := s.GetSession("runtime-session")
	if err != nil {
		t.Fatalf("get runtime session: %v", err)
	}
	if session.RuntimeLeaseExpiresAt == nil || *session.RuntimeLeaseExpiresAt == "" {
		t.Fatalf("runtime session lease = %v, want future expiry", session.RuntimeLeaseExpiresAt)
	}
	var future int
	if err := s.DB().QueryRow(`SELECT runtime_lease_expires_at > datetime('now') FROM sessions WHERE id = ?`, "runtime-session").Scan(&future); err != nil {
		t.Fatalf("check runtime lease: %v", err)
	}
	if future != 1 {
		t.Fatalf("runtime session lease must be in the future, got %q", *session.RuntimeLeaseExpiresAt)
	}
}

func TestRuntimeSessionRegistrationRenewsWithoutChangingSessionIdentity(t *testing.T) {
	s := newTestStore(t)
	if err := s.StartSessionWithOwnershipMode("runtime-session", "runtime-project", "/runtime", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("register runtime session: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sessions SET started_at = ?, runtime_lease_expires_at = ? WHERE id = ?`, "2001-02-03 04:05:06", "2001-02-03 04:05:06", "runtime-session"); err != nil {
		t.Fatalf("seed expired lease: %v", err)
	}

	if err := s.StartSessionWithOwnershipMode("runtime-session", "runtime-project", "/ignored", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("renew runtime session: %v", err)
	}

	session, err := s.GetSession("runtime-session")
	if err != nil {
		t.Fatalf("get renewed runtime session: %v", err)
	}
	if session.StartedAt != "2001-02-03 04:05:06" || session.Project != "runtime-project" || session.OwnershipMode != SessionOwnershipProjectOwned || session.EndedAt != nil {
		t.Fatalf("renewed runtime session = %#v, want original identity and active terminal state", session)
	}
	var future int
	if err := s.DB().QueryRow(`SELECT runtime_lease_expires_at > datetime('now') FROM sessions WHERE id = ?`, "runtime-session").Scan(&future); err != nil {
		t.Fatalf("check renewed lease: %v", err)
	}
	if future != 1 {
		t.Fatalf("renewal did not replace expired runtime lease: %#v", session.RuntimeLeaseExpiresAt)
	}
}

func TestRuntimeSessionRenewalSkipsLeaseOnlySyncMutationButJournalsIdentityRepair(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "runtime-project")

	if err := s.StartSessionWithOwnershipMode("runtime-session", "runtime-project", "/runtime", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("register runtime session: %v", err)
	}
	countMutations := func() int {
		t.Helper()
		var count int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_mutations WHERE entity = ? AND entity_key = ? AND op = ?`, SyncEntitySession, "runtime-session", SyncOpUpsert).Scan(&count); err != nil {
			t.Fatalf("count session mutations: %v", err)
		}
		return count
	}
	if got := countMutations(); got != 1 {
		t.Fatalf("new runtime session mutations = %d, want 1", got)
	}
	if _, err := s.DB().Exec(`UPDATE sync_mutations SET acked_at = datetime('now') WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "runtime-session"); err != nil {
		t.Fatalf("ack initial session mutation: %v", err)
	}

	if err := s.StartSessionWithOwnershipMode("runtime-session", "runtime-project", "/runtime", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("renew runtime session: %v", err)
	}
	if got := countMutations(); got != 1 {
		t.Fatalf("lease-only renewal mutations = %d, want 1", got)
	}

	if _, err := s.DB().Exec(`UPDATE sessions SET directory = '' WHERE id = ?`, "runtime-session"); err != nil {
		t.Fatalf("seed blank runtime directory: %v", err)
	}
	if err := s.StartSessionWithOwnershipMode("runtime-session", "runtime-project", "/runtime", SessionOwnershipProjectOwned); err != nil {
		t.Fatalf("repair runtime session identity: %v", err)
	}
	if got := countMutations(); got != 2 {
		t.Fatalf("identity repair mutations = %d, want 2", got)
	}
}

func TestRuntimeSessionRegistrationRejectsEndedSessions(t *testing.T) {
	s := newTestStore(t)
	if err := s.StartSession("runtime-session", "runtime-project", "/runtime"); err != nil {
		t.Fatalf("register runtime session: %v", err)
	}
	if err := s.EndSession("runtime-session", "complete"); err != nil {
		t.Fatalf("end runtime session: %v", err)
	}
	before, err := s.GetSession("runtime-session")
	if err != nil {
		t.Fatalf("get ended runtime session: %v", err)
	}

	if err := s.StartSession("runtime-session", "runtime-project", "/runtime"); !errors.Is(err, ErrSessionAlreadyEnded) {
		t.Fatalf("renew ended runtime session error = %v, want ErrSessionAlreadyEnded", err)
	}
	after, err := s.GetSession("runtime-session")
	if err != nil {
		t.Fatalf("get ended runtime session after renewal: %v", err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("ended runtime session changed: before=%#v after=%#v", before, after)
	}
}

func TestCreateSessionDoesNotCreateRuntimeLease(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("manual-session", "manual-project", "/manual"); err != nil {
		t.Fatalf("create manual session: %v", err)
	}

	session, err := s.GetSession("manual-session")
	if err != nil {
		t.Fatalf("get manual session: %v", err)
	}
	if session.RuntimeLeaseExpiresAt != nil {
		t.Fatalf("manual session lease = %q, want nil", *session.RuntimeLeaseExpiresAt)
	}
}

func TestRuntimeSessionLeaseStaysOutOfSyncAndExportPayloads(t *testing.T) {
	s := newTestStore(t)
	enrollTestProject(t, s, "runtime-project")
	if err := s.StartSession("runtime-session", "runtime-project", "/runtime"); err != nil {
		t.Fatalf("register runtime session: %v", err)
	}

	var mutationPayload string
	if err := s.DB().QueryRow(`SELECT payload FROM sync_mutations WHERE entity = ? AND entity_key = ?`, SyncEntitySession, "runtime-session").Scan(&mutationPayload); err != nil {
		t.Fatalf("read runtime session mutation: %v", err)
	}
	if strings.Contains(mutationPayload, "runtime_lease_expires_at") {
		t.Fatalf("sync mutation leaked runtime lease: %s", mutationPayload)
	}

	exported, err := s.Export()
	if err != nil {
		t.Fatalf("export runtime session: %v", err)
	}
	exportPayload, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal runtime export: %v", err)
	}
	if strings.Contains(string(exportPayload), "runtime_lease_expires_at") {
		t.Fatalf("export leaked runtime lease: %s", exportPayload)
	}
}

// ─── Org grouping axis (#776) ────────────────────────────────────────────────

func TestAddObservation_PersistsAndReturnsOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("org-sess", "org-proj", "/tmp/org"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "org-sess",
		Type:      "decision",
		Title:     "Org tagged decision",
		Content:   "This memory belongs to a specific org",
		Project:   "org-proj",
		Scope:     "project",
		Org:       "acme-corp",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}
	if obs.Org == nil || *obs.Org != "acme-corp" {
		t.Fatalf("expected org %q, got %#v", "acme-corp", obs.Org)
	}
}

func TestAddObservation_OrgDefaultsToNilWhenUnset(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("no-org-sess", "no-org-proj", "/tmp/no-org"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	id, err := s.AddObservation(AddObservationParams{
		SessionID: "no-org-sess",
		Type:      "decision",
		Title:     "Untagged decision",
		Content:   "This memory has no org",
		Project:   "no-org-proj",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}

	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}
	if obs.Org != nil {
		t.Fatalf("expected nil org, got %q", *obs.Org)
	}
}

// TestAddObservation_TopicKeyRevisionPreservesOrg is a regression test: the
// topic-key revision UPDATE must keep writing org on every revision. Org is
// now part of the topic-key identity match (#776, see
// TestTopicKeyUpsertIsScopedByOrg), so a revision can only happen when the
// incoming org already equals the existing row's org — dropping `org = ?`
// from the UPDATE's SET list would silently NULL it out on every revision
// without a row-count change to notice.
//
// This supersedes the scenario this test originally covered, where a second
// save with a DIFFERENT org was expected to "win" and revise the same row.
// Under the topic-key-includes-org identity model that is no longer
// reachable: a different org now starts a separate row instead (see
// TestTopicKeyUpsertIsScopedByOrg).
func TestAddObservation_TopicKeyRevisionPreservesOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("org-sess", "org-proj", "/tmp/org"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	firstID, err := s.AddObservation(AddObservationParams{
		SessionID: "org-sess",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Uses JWT with refresh rotation",
		Project:   "org-proj",
		Scope:     "project",
		Org:       "acme-corp",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add first revision: %v", err)
	}

	secondID, err := s.AddObservation(AddObservationParams{
		SessionID: "org-sess",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Uses JWT with refresh rotation and rate limiting",
		Project:   "org-proj",
		Scope:     "project",
		Org:       "acme-corp",
		TopicKey:  "architecture/auth-model",
	})
	if err != nil {
		t.Fatalf("add second revision: %v", err)
	}
	if secondID != firstID {
		t.Fatalf("expected same-org topic-key save to revise the same row, got first=%d second=%d", firstID, secondID)
	}

	obs, err := s.GetObservation(firstID)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}
	if obs.Org == nil || *obs.Org != "acme-corp" {
		t.Fatalf("expected revision to keep org %q, got %#v", "acme-corp", obs.Org)
	}
	if obs.Content != "Uses JWT with refresh rotation and rate limiting" {
		t.Fatalf("expected revision to update content, got %q", obs.Content)
	}
}

func TestSearch_FiltersByOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Acme rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
	}); err != nil {
		t.Fatalf("add acme observation: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Globex rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
		Org:       "globex-inc",
	}); err != nil {
		t.Fatalf("add globex observation: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Unaffiliated rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("add untagged observation: %v", err)
	}

	acmeResults, err := s.Search("rollout", SearchOptions{Project: "engram", Org: "acme-corp", Limit: 10})
	if err != nil {
		t.Fatalf("search org=acme-corp: %v", err)
	}
	if len(acmeResults) != 1 || acmeResults[0].Title != "Acme rollout plan" {
		t.Fatalf("expected only the acme-corp observation, got %#v", acmeResults)
	}

	allResults, err := s.Search("rollout", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("search without org filter: %v", err)
	}
	if len(allResults) != 3 {
		t.Fatalf("expected all 3 observations without an org filter, got %d", len(allResults))
	}
}

// TestSearchPreviewsContext_FiltersByOrgFTS is a regression test for #776:
// buildSearchPreviewFTSQuery must apply the same org filter as the full
// buildSearchFTSQuery, and scanSearchPreviewRow must expose it on each
// preview result — matching how the FTS path is already covered for
// SearchContext by TestSearch_FiltersByOrg.
func TestSearchPreviewsContext_FiltersByOrgFTS(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Acme rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
	}); err != nil {
		t.Fatalf("add acme observation: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Globex rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
		Org:       "globex-inc",
	}); err != nil {
		t.Fatalf("add globex observation: %v", err)
	}

	acmePreviews, err := s.SearchPreviewsContext(context.Background(), "rollout", SearchOptions{Project: "engram", Org: "acme-corp", Limit: 10})
	if err != nil {
		t.Fatalf("search previews org=acme-corp: %v", err)
	}
	if len(acmePreviews) != 1 || acmePreviews[0].Title != "Acme rollout plan" {
		t.Fatalf("expected only the acme-corp preview, got %#v", acmePreviews)
	}
	if acmePreviews[0].Org == nil || *acmePreviews[0].Org != "acme-corp" {
		t.Fatalf("expected preview to expose org acme-corp, got %#v", acmePreviews[0].Org)
	}

	allPreviews, err := s.SearchPreviewsContext(context.Background(), "rollout", SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("search previews without org filter: %v", err)
	}
	if len(allPreviews) != 2 {
		t.Fatalf("expected both previews without an org filter, got %d", len(allPreviews))
	}
}

// TestSearchPreviewsContext_FiltersByOrgLIKE is a regression test for #776:
// a query with a term under 3 runes takes the LIKE fallback path
// (hasShortFTSTerm), and buildSearchPreviewLIKEQuery must apply the org
// filter there too, not just on the FTS path.
func TestSearchPreviewsContext_FiltersByOrgLIKE(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Acme rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
	}); err != nil {
		t.Fatalf("add acme observation: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "Globex rollout plan",
		Content:   "Keep the rollout gated behind a feature flag",
		Project:   "engram",
		Scope:     "project",
		Org:       "globex-inc",
	}); err != nil {
		t.Fatalf("add globex observation: %v", err)
	}

	const shortQuery = "ro" // 2 runes: forces hasShortFTSTerm's LIKE fallback
	acmePreviews, err := s.SearchPreviewsContext(context.Background(), shortQuery, SearchOptions{Project: "engram", Org: "acme-corp", Limit: 10})
	if err != nil {
		t.Fatalf("search previews org=acme-corp: %v", err)
	}
	if len(acmePreviews) != 1 || acmePreviews[0].Title != "Acme rollout plan" {
		t.Fatalf("expected only the acme-corp preview via LIKE fallback, got %#v", acmePreviews)
	}
	if acmePreviews[0].Org == nil || *acmePreviews[0].Org != "acme-corp" {
		t.Fatalf("expected preview to expose org acme-corp, got %#v", acmePreviews[0].Org)
	}

	allPreviews, err := s.SearchPreviewsContext(context.Background(), shortQuery, SearchOptions{Project: "engram", Limit: 10})
	if err != nil {
		t.Fatalf("search previews without org filter: %v", err)
	}
	if len(allPreviews) != 2 {
		t.Fatalf("expected both previews without an org filter, got %d", len(allPreviews))
	}
}

func TestSearch_TopicKeyDirectMatchFiltersByOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "architecture",
		Title:     "Auth model",
		Content:   "Uses JWT with refresh rotation",
		Project:   "engram",
		Scope:     "project",
		Org:       "acme-corp",
		TopicKey:  "architecture/auth-model",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	results, err := s.Search("architecture/auth-model", SearchOptions{Project: "engram", Org: "globex-inc", Limit: 10})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected topic_key direct match to respect org filter, got %#v", results)
	}

	results, err = s.Search("architecture/auth-model", SearchOptions{Project: "engram", Org: "acme-corp", Limit: 10})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected topic_key direct match for the matching org, got %#v", results)
	}
}

// TestGetObservation_BackwardCompatNullOrg proves that rows persisted before
// the org column existed (simulated here via a raw INSERT that omits it,
// leaving SQLite's default NULL) still load cleanly through the same
// observationSelectColumns/scanObservationRow path used everywhere else.
func TestGetObservation_BackwardCompatNullOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("legacy-sess", "legacy-proj", "/tmp/legacy"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	res, err := s.db.Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		"obs-legacy-no-org", "legacy-sess", "manual", "Legacy row", "Predates the org column", "legacy-proj", "project",
	)
	if err != nil {
		t.Fatalf("raw legacy insert: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}

	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation on legacy row: %v", err)
	}
	if obs.Org != nil {
		t.Fatalf("expected legacy row org to be nil, got %q", *obs.Org)
	}
	if obs.Title != "Legacy row" {
		t.Fatalf("expected legacy row to load correctly, got %#v", obs)
	}
}

func TestListProjectsWithStats_FiltersByOrg(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "proj-acme", "/work/acme"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := s.CreateSession("s2", "proj-globex", "/work/globex"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "acme obs",
		Content:   "acme content",
		Project:   "proj-acme",
		Scope:     "project",
		Org:       "acme-corp",
	}); err != nil {
		t.Fatalf("AddObservation proj-acme: %v", err)
	}

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s2",
		Type:      "decision",
		Title:     "globex obs",
		Content:   "globex content",
		Project:   "proj-globex",
		Scope:     "project",
		Org:       "globex-inc",
	}); err != nil {
		t.Fatalf("AddObservation proj-globex: %v", err)
	}

	stats, err := s.ListProjectsWithStats("acme-corp")
	if err != nil {
		t.Fatalf("ListProjectsWithStats: %v", err)
	}
	if len(stats) != 1 || stats[0].Name != "proj-acme" {
		t.Fatalf("expected only proj-acme when filtering by org=acme-corp, got %#v", stats)
	}

	unfiltered, err := s.ListProjectsWithStats("")
	if err != nil {
		t.Fatalf("ListProjectsWithStats unfiltered: %v", err)
	}
	if len(unfiltered) < 2 {
		t.Fatalf("expected at least 2 projects without an org filter, got %d", len(unfiltered))
	}
}

// TestListProjectsWithStats_OrgFilterExcludesSessionAndPromptOnlyProjects is a
// regression test for #776: org lives only on observations, so an org filter
// must exclude a project that only has sessions and a project that only has
// prompts, rather than reintroducing them from session or prompt data alone
// (the guard clauses in ListProjectsWithStats' session/prompt merge loops).
func TestListProjectsWithStats_OrgFilterExcludesSessionAndPromptOnlyProjects(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "session-only-proj", "/work/session-only"); err != nil {
		t.Fatalf("create session-only session: %v", err)
	}
	if err := s.CreateSession("s2", "prompt-only-proj", "/work/prompt-only"); err != nil {
		t.Fatalf("create prompt-only session: %v", err)
	}
	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "s2",
		Content:   "a prompt with no observation",
		Project:   "prompt-only-proj",
	}); err != nil {
		t.Fatalf("AddPrompt prompt-only-proj: %v", err)
	}
	if err := s.CreateSession("s3", "org-proj", "/work/org-proj"); err != nil {
		t.Fatalf("create org-proj session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s3",
		Type:      "decision",
		Title:     "org-tagged obs",
		Content:   "org-tagged content",
		Project:   "org-proj",
		Scope:     "project",
		Org:       "acme-corp",
	}); err != nil {
		t.Fatalf("AddObservation org-proj: %v", err)
	}

	stats, err := s.ListProjectsWithStats("acme-corp")
	if err != nil {
		t.Fatalf("ListProjectsWithStats: %v", err)
	}
	if len(stats) != 1 || stats[0].Name != "org-proj" {
		t.Fatalf("expected only org-proj when filtering by org=acme-corp, got %#v", stats)
	}

	unfiltered, err := s.ListProjectsWithStats("")
	if err != nil {
		t.Fatalf("ListProjectsWithStats unfiltered: %v", err)
	}
	names := make(map[string]bool, len(unfiltered))
	for _, p := range unfiltered {
		names[p.Name] = true
	}
	for _, want := range []string{"session-only-proj", "prompt-only-proj", "org-proj"} {
		if !names[want] {
			t.Fatalf("expected %q present without an org filter, got %#v", want, unfiltered)
		}
	}
}
