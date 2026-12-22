package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestSearchHTTPReportsRelevanceUnlessStrict(t *testing.T) {
	st := newServerTestStore(t)
	for _, project := range []string{"alpha", "beta"} {
		if err := st.CreateSession("s-"+project, project, ""); err != nil {
			t.Fatal(err)
		}
	}
	add := func(title, project, scope, typ, org, topic string) {
		t.Helper()
		if _, err := st.AddObservation(store.AddObservationParams{SessionID: "s-" + project, Project: project, Scope: scope, Type: typ, Org: org, Title: title, Content: "body of " + title, TopicKey: topic}); err != nil {
			t.Fatal(err)
		}
	}
	add("aurora base", "alpha", "project", "decision", "acme", "decision/aurora-base")
	add("nebula base", "alpha", "project", "decision", "acme", "")
	add("aurora other type", "alpha", "project", "bugfix", "acme", "")
	add("aurora other scope", "alpha", "personal", "decision", "acme", "")
	add("aurora other org", "alpha", "project", "decision", "globex", "")
	add("aurora other project", "beta", "project", "decision", "acme", "")
	h := New(st, 0).Handler()

	get := func(t *testing.T, query, params string, into any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q="+url.QueryEscape(query)+params, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
	}
	const filters = "&project=alpha&scope=project&type=decision&org=acme"
	const note = ", best full matches first, then by relevance (they may not contain every term; if they are off topic, try other keywords)"
	const anyNote = ", ordered by relevance (they may not contain every term; if they are off topic, try other keywords)"
	const none = `No memories found for: "aurora nebula"`

	for _, tc := range []struct {
		name, query, params, summary string
		want                         []string
	}{
		{"omitted keeps every filter", "aurora nebula", filters, "Found 2 memories" + note + ".", []string{"aurora base", "nebula base"}},
		{"explicit any keeps every filter", "aurora nebula", filters + "&match_mode=any", "Found 2 memories" + anyNote + ".", []string{"aurora base", "nebula base"}},
		{"explicit all without match", "aurora nebula", filters + "&match_mode=all", none, nil},
		{"explicit all", "aurora base", filters + "&match_mode=all", "Found 1 memories.", []string{"aurora base"}},
		{"exact topic key", "decision/aurora-base", filters, "Found 1 memories" + note + ".", []string{"aurora base"}},
		{"query without searchable terms stays empty", `""`, filters, `No memories found for: "\"\""`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var full []map[string]any
			get(t, tc.query, tc.params, &full)
			var compact struct {
				Result  string           `json:"result"`
				Results []map[string]any `json:"results"`
			}
			get(t, tc.query, tc.params+"&response_format=compact", &compact)
			for shape, rows := range map[string][]map[string]any{"full": full, "compact": compact.Results} {
				var titles []string
				for _, row := range rows {
					titles = append(titles, row["title"].(string))
				}
				slices.Sort(titles)
				if !slices.Equal(titles, tc.want) {
					t.Errorf("%s titles = %q, want %q", shape, titles, tc.want)
				}
			}
			if compact.Result != tc.summary {
				t.Errorf("summary = %q, want %q", compact.Result, tc.summary)
			}
		})
	}

	t.Run("limit applies by default", func(t *testing.T) {
		var full []map[string]any
		get(t, "aurora nebula", filters+"&limit=1", &full)
		if len(full) != 1 {
			t.Fatalf("limited search returned %d rows, want 1", len(full))
		}
	})
}
