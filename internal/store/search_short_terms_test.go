package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// searchTitles runs both observation searches and requires them to agree, so
// every rule below is checked on SearchContext and SearchPreviewsContext.
func searchTitles(t *testing.T, s *Store, query, matchMode string) []string {
	t.Helper()
	return searchTitlesLimit(t, s, query, matchMode, 10)
}

func searchTitlesLimit(t *testing.T, s *Store, query, matchMode string, limit int) []string {
	t.Helper()
	opts := SearchOptions{Project: "engram", Limit: limit, MatchMode: matchMode}
	full, err := s.SearchContext(context.Background(), query, opts)
	if err != nil {
		t.Fatalf("SearchContext(%q, %q): %v", query, matchMode, err)
	}
	previews, err := s.SearchPreviewsContext(context.Background(), query, opts)
	if err != nil {
		t.Fatalf("SearchPreviewsContext(%q, %q): %v", query, matchMode, err)
	}
	titles := make([]string, 0, len(full))
	for _, r := range full {
		titles = append(titles, r.Title)
	}
	previewTitles := make([]string, 0, len(previews))
	for _, r := range previews {
		previewTitles = append(previewTitles, r.Title)
	}
	if !slices.Equal(titles, previewTitles) {
		t.Fatalf("query %q mode %q: full=%q previews=%q", query, matchMode, titles, previewTitles)
	}
	return titles
}

func TestSearchShortTermsKeepRelevanceRanking(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-short-rank", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	// Oldest first: newest-first ordering would reverse the relevance order.
	// The type is searchable too, so it must not contain a queried short term.
	for _, o := range []struct{ title, content string }{
		{"Migration de datos", "migration de esquema"},
		{"Migration only", "schema work"},
		{"Notas de equipo", "resumen de varios temas sin relación, con una mención a migration al final del texto"},
		{"Resumen de la semana", "lista de tareas"},
		{"Avance 50% migration", "schema work"},
	} {
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-short-rank", Type: "bugfix", Title: o.title, Content: o.content, Project: "engram", Scope: "project"}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name, query, mode string
		want              []string
	}{
		{"any ignores the short term when nothing else matches", "zzzz de", "any", []string{}},
		{"default ignores the short term when nothing else matches", "zzzz de", "", []string{}},
		{"all ranks and still requires the short term", "de migration", "all", []string{"Migration de datos", "Notas de equipo"}},
		{"all escapes LIKE wildcards in the short term", "migration %", "all", []string{"Avance 50% migration"}},
		{"only short terms with all stay newest first", "de la", "all", []string{"Resumen de la semana", "Notas de equipo"}},
		{"only short terms with any stay newest first", "de zz", "any", []string{"Resumen de la semana", "Notas de equipo", "Migration de datos"}},
		{"default leads with memories that also have the short term", "migration de", "", []string{"Migration de datos", "Notas de equipo", "Migration only", "Avance 50% migration"}},
		{"only short terms by default match any of them", "de zz", "", []string{"Resumen de la semana", "Notas de equipo", "Migration de datos"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := searchTitles(t, s, tc.query, tc.mode); !slices.Equal(got, tc.want) {
				t.Fatalf("query %q mode %q = %q, want %q", tc.query, tc.mode, got, tc.want)
			}
		})
	}

	t.Run("any returns what the longer term alone returns", func(t *testing.T) {
		want := searchTitles(t, s, "migration", "any")
		if got := searchTitles(t, s, "migration de", "any"); len(want) != 4 || !slices.Equal(got, want) {
			t.Fatalf("mixed any = %q, want ranked %q", got, want)
		}
	})
}

func TestSearchMixedTermsKeepShortTermLimit(t *testing.T) {
	s := newTestStore(t)
	atLimit := "migration" + strings.Repeat(" x", maxFTSShortTermQueryTerms-1)
	opts := SearchOptions{Project: "engram", Scope: "project", Type: "decision", Org: "acme", Limit: 10}
	for _, mode := range []string{"all", "any"} {
		opts.MatchMode = mode
		if _, err := s.SearchContext(context.Background(), atLimit, opts); err != nil {
			t.Fatalf("mode %s at limit: %v", mode, err)
		}
		if _, err := s.SearchContext(context.Background(), atLimit+" x", opts); !errors.Is(err, ErrFTSQueryTooLarge) {
			t.Fatalf("mode %s over limit = %v, want ErrFTSQueryTooLarge", mode, err)
		}
	}
}
