package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const mergeTestToken = "merge-admin-token"

// seedMergeLegacyProject inserts records stored under a legacy casing of the
// canonical project, plus its sync enrollment, bypassing write normalization
// the way upgraded stores carry legacy identities.
func seedMergeLegacyProject(t *testing.T, st *store.Store) {
	t.Helper()
	for _, stmt := range []string{
		`INSERT INTO sessions (id, project, directory) VALUES ('legacy-session', 'Engram', '/work')`,
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash) VALUES ('legacy-obs', 'legacy-session', 'decision', 'legacy', 'legacy content', 'Engram', 'project', 'legacy-hash')`,
		`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES ('legacy-prompt', 'legacy-session', 'legacy prompt', 'Engram')`,
		`INSERT INTO sync_enrolled_projects (project) VALUES ('Engram')`,
	} {
		if _, err := st.DB().Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

func seedMergeCanonicalProject(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.CreateSession("canon-session", "engram", "/work"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AddObservation(store.AddObservationParams{
		SessionID: "canon-session", Type: "decision", Title: "canon",
		Content: "canon content", Project: "engram", Scope: "project",
	}); err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
}

func mergeRequest(h http.Handler, credential, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/projects/merge", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if credential != "" {
		req.Header.Set("Authorization", credential)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func countProjectRows(t *testing.T, st *store.Store, project string) (sessions, observations, prompts, enrolled int) {
	t.Helper()
	for _, q := range []struct {
		query string
		dest  *int
	}{
		{`SELECT COUNT(*) FROM sessions WHERE project = ?`, &sessions},
		{`SELECT COUNT(*) FROM observations WHERE project = ?`, &observations},
		{`SELECT COUNT(*) FROM user_prompts WHERE project = ?`, &prompts},
		{`SELECT COUNT(*) FROM sync_enrolled_projects WHERE project = ?`, &enrolled},
	} {
		if err := st.DB().QueryRow(q.query, project).Scan(q.dest); err != nil {
			t.Fatalf("count rows with %q: %v", q.query, err)
		}
	}
	return
}

func TestHandleMergeProjectsSuccessAndIdempotent(t *testing.T) {
	t.Setenv("ENGRAM_HTTP_TOKEN", mergeTestToken)
	st := newServerTestStore(t)
	seedMergeLegacyProject(t, st)
	seedMergeCanonicalProject(t, st)
	srv := New(st, 0)
	var writes int32
	srv.SetOnWrite(func() { atomic.AddInt32(&writes, 1) })
	h := srv.Handler()

	body := `{"from":["Engram"],"to":"engram","confirmed":true}`
	rec := mergeRequest(h, "Bearer "+mergeTestToken, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("merge returned %d: %s", rec.Code, rec.Body.String())
	}
	var got store.MergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode merge response: %v (body %s)", err, rec.Body.String())
	}
	if got.Canonical != "engram" ||
		len(got.SourcesMerged) != 1 || got.SourcesMerged[0] != "Engram" ||
		got.ObservationsUpdated != 1 || got.SessionsUpdated != 1 || got.PromptsUpdated != 1 {
		t.Fatalf("merge response = %+v", got)
	}
	if s, o, p, e := countProjectRows(t, st, "Engram"); s+o+p+e != 0 {
		t.Fatalf("legacy rows remain: sessions=%d observations=%d prompts=%d enrolled=%d", s, o, p, e)
	}
	if s, o, p, e := countProjectRows(t, st, "engram"); s != 2 || o != 2 || p != 1 || e != 1 {
		t.Fatalf("canonical rows = sessions:%d observations:%d prompts:%d enrolled:%d, want 2/2/1/1", s, o, p, e)
	}
	if n := atomic.LoadInt32(&writes); n != 1 {
		t.Fatalf("notifyWrite calls = %d, want 1", n)
	}

	// A repeated valid request is an idempotent 200 no-op that still notifies.
	rec = mergeRequest(h, "Bearer "+mergeTestToken, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent merge returned %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"sources_merged":[]`) {
		t.Fatalf("idempotent response must carry an empty sources_merged array: %s", rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode idempotent response: %v", err)
	}
	if got.ObservationsUpdated != 0 || got.SessionsUpdated != 0 || got.PromptsUpdated != 0 {
		t.Fatalf("idempotent merge moved records: %+v", got)
	}
	if n := atomic.LoadInt32(&writes); n != 2 {
		t.Fatalf("notifyWrite calls = %d, want 2", n)
	}

	// Trailing whitespace inside the 8 KiB cap is still a valid body.
	rec = mergeRequest(h, "Bearer "+mergeTestToken, body+" \n")
	if rec.Code != http.StatusOK {
		t.Fatalf("merge with trailing whitespace returned %d: %s", rec.Code, rec.Body.String())
	}
	if n := atomic.LoadInt32(&writes); n != 3 {
		t.Fatalf("notifyWrite calls = %d, want 3", n)
	}
}

func TestHandleMergeProjectsRejections(t *testing.T) {
	validCredential := "Bearer " + mergeTestToken
	cases := []struct {
		name       string
		token      string
		credential string
		body       string
		wantStatus int
		wantError  string
	}{
		{"server token not configured", "", validCredential, `{"from":["Engram"],"to":"engram","confirmed":true}`, http.StatusServiceUnavailable, "server authorization is not configured"},
		{"missing credential", mergeTestToken, "", `{"from":["Engram"],"to":"engram","confirmed":true}`, http.StatusUnauthorized, "authorization required"},
		{"invalid credential", mergeTestToken, "Bearer wrong-token", `{"from":["Engram"],"to":"engram","confirmed":true}`, http.StatusUnauthorized, "invalid token"},
		{"missing confirmation", mergeTestToken, validCredential, `{"from":["Engram"],"to":"engram"}`, http.StatusBadRequest, "confirmed must be true"},
		{"false confirmation", mergeTestToken, validCredential, `{"from":["Engram"],"to":"engram","confirmed":false}`, http.StatusBadRequest, "confirmed must be true"},
		{"invalid JSON", mergeTestToken, validCredential, `{`, http.StatusBadRequest, "invalid JSON"},
		{"trailing garbage", mergeTestToken, validCredential, `{"from":["Engram"],"to":"engram","confirmed":true} trailing`, http.StatusBadRequest, "invalid JSON"},
		{"oversized payload", mergeTestToken, validCredential, `{"from":["Engram"],"to":"engram","confirmed":true,"pad":"` + strings.Repeat("x", 9<<10) + `"}`, http.StatusBadRequest, "invalid JSON"},
		{"oversized trailing whitespace", mergeTestToken, validCredential, `{"from":["Engram"],"to":"engram","confirmed":true}` + strings.Repeat(" ", 9<<10), http.StatusBadRequest, "invalid JSON"},
		{"missing target", mergeTestToken, validCredential, `{"from":["Engram"],"confirmed":true}`, http.StatusBadRequest, "to is required"},
		{"blank target", mergeTestToken, validCredential, `{"from":["Engram"],"to":"   ","confirmed":true}`, http.StatusBadRequest, "to is required"},
		{"empty source list", mergeTestToken, validCredential, `{"from":[],"to":"engram","confirmed":true}`, http.StatusBadRequest, "at least one source project is required in from"},
		{"blank source list", mergeTestToken, validCredential, `{"from":["  "],"to":"engram","confirmed":true}`, http.StatusBadRequest, "at least one source project is required in from"},
		{"source does not normalize", mergeTestToken, validCredential, `{"from":["other"],"to":"engram","confirmed":true}`, http.StatusBadRequest, "must normalize to canonical project"},
		{"mixed valid and invalid sources", mergeTestToken, validCredential, `{"from":["Engram","other"],"to":"engram","confirmed":true}`, http.StatusBadRequest, "must normalize to canonical project"},
		{"blank source entry", mergeTestToken, validCredential, `{"from":["Engram",""],"to":"engram","confirmed":true}`, http.StatusBadRequest, "source project name must not be empty"},
		{"reserved inbox target", mergeTestToken, validCredential, `{"from":["Engram"],"to":"inbox","confirmed":true}`, http.StatusBadRequest, "reserved inbox project cannot be a merge destination"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENGRAM_HTTP_TOKEN", tc.token)
			st := newServerTestStore(t)
			seedMergeLegacyProject(t, st)
			seedMergeCanonicalProject(t, st)
			srv := New(st, 0)
			var writes int32
			srv.SetOnWrite(func() { atomic.AddInt32(&writes, 1) })

			rec := mergeRequest(srv.Handler(), tc.credential, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var resp map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode error response %q: %v", rec.Body.String(), err)
			}
			if !strings.Contains(resp["error"], tc.wantError) {
				t.Fatalf("error = %q, want it to contain %q", resp["error"], tc.wantError)
			}
			if s, o, p, e := countProjectRows(t, st, "Engram"); s != 1 || o != 1 || p != 1 || e != 1 {
				t.Fatalf("legacy rows changed by rejected request: sessions=%d observations=%d prompts=%d enrolled=%d", s, o, p, e)
			}
			if s, o, p, e := countProjectRows(t, st, "engram"); s != 1 || o != 1 || p != 0 || e != 0 {
				t.Fatalf("canonical rows changed by rejected request: sessions=%d observations=%d prompts=%d enrolled=%d", s, o, p, e)
			}
			if n := atomic.LoadInt32(&writes); n != 0 {
				t.Fatalf("notifyWrite calls = %d, want 0 for rejected request", n)
			}
		})
	}
}

func TestHandleMergeProjectsUnexpectedStoreError(t *testing.T) {
	t.Setenv("ENGRAM_HTTP_TOKEN", mergeTestToken)
	st := newServerTestStore(t)
	seedMergeLegacyProject(t, st)
	srv := New(st, 0)
	var writes int32
	srv.SetOnWrite(func() { atomic.AddInt32(&writes, 1) })
	h := srv.Handler()
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	rec := mergeRequest(h, "Bearer "+mergeTestToken, `{"from":["Engram"],"to":"engram","confirmed":true}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error response %q: %v", rec.Body.String(), err)
	}
	if resp["error"] != "project merge is temporarily unavailable" {
		t.Fatalf("error = %q, want generic message", resp["error"])
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "sql") || strings.Contains(strings.ToLower(rec.Body.String()), "database") {
		t.Fatalf("error response leaked store details: %s", rec.Body.String())
	}
	if n := atomic.LoadInt32(&writes); n != 0 {
		t.Fatalf("notifyWrite calls = %d, want 0 on failure", n)
	}
}
