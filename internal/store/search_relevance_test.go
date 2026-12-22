package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// seedRelevance stores one memory per content, titled with its first line.
func seedRelevance(t *testing.T, contents ...string) *Store {
	t.Helper()
	s := newTestStore(t)
	if err := s.CreateSession("s-relevance", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	for _, content := range contents {
		title, _, _ := strings.Cut(content, "\n")
		if _, err := s.AddObservation(AddObservationParams{SessionID: "s-relevance", Type: "bugfix", Title: title, Content: content, Project: "engram", Scope: "project"}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestSearchDefaultMatchesAnyTerm(t *testing.T) {
	s := seedRelevance(t, "aurora nebula quasar", "aurora gateway", "nebula cache", "unrelated note")
	if got := searchTitles(t, s, "aurora nebula quasar", ""); len(got) != 3 || got[0] != "aurora nebula quasar" {
		t.Fatalf("default search = %q, want the full match first and both partial ones", got)
	}
	if got := searchTitles(t, s, "aurora cache", "all"); len(got) != 0 {
		t.Fatalf("explicit all = %q, want nothing", got)
	}
}

func TestSearchDefaultReservesHalfForFullMatches(t *testing.T) {
	filler := strings.Repeat("long filler text about other things ", 20)
	// Full matches mention both terms once in a long body, so partial matches
	// with a term in the title score higher.
	var contents []string
	for i := range 8 {
		contents = append(contents, fmt.Sprintf("full %d\n%s aurora nebula", i, filler))
	}
	for i := range 6 {
		contents = append(contents, fmt.Sprintf("aurora aurora %d", i))
	}
	contents = append(contents, "both\n"+filler+"quasar pulsar", "quasar quasar", "quasar quasar quasar")
	for i := range 40 {
		contents = append(contents, fmt.Sprintf("unrelated note %d", i))
	}
	s := seedRelevance(t, contents...)

	for _, tc := range []struct {
		name, query           string
		limit, full, reserved int
	}{
		{"eight full matches, limit 10", "aurora nebula", 10, 8, 5},
		{"odd limit rounds up", "aurora nebula", 5, 8, 3},
		{"limit 1 is a full match", "aurora nebula", 1, 8, 1},
		{"fewer full matches than reserved places", "quasar pulsar", 10, 1, 1},
		{"no full match", "quasar nebula", 10, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			all := searchTitlesLimit(t, s, tc.query, "all", 20)
			ranked := searchTitlesLimit(t, s, tc.query, "any", 20)
			if len(all) != tc.full || slices.Contains(all, ranked[0]) {
				t.Fatalf("fixture: %d full matches, best any %q; want %d and a partial match", len(all), ranked[0], tc.full)
			}
			want := slices.Clone(all[:tc.reserved])
			for _, title := range ranked {
				if len(want) < tc.limit && !slices.Contains(want, title) {
					want = append(want, title)
				}
			}
			if got := searchTitlesLimit(t, s, tc.query, "", tc.limit); !slices.Equal(got, want) {
				t.Fatalf("default = %q\nwant %q", got, want)
			}
		})
	}

	t.Run("reserved places use the query as written", func(t *testing.T) {
		want := searchTitles(t, s, "¿aurora, nebula?", "any")
		if got := searchTitles(t, s, "¿aurora, nebula?", ""); len(want) != 10 || !slices.Equal(got, want) {
			t.Fatalf("punctuated = %q, want the any ranking %q", got, want)
		}
	})
}

func TestSearchDefaultKeepsLiteralMatchFirst(t *testing.T) {
	contents := []string{"Parser failure\nafter the last deploy the worker logged error: timeout while it was reading a very long configuration file from disk"}
	for i := range 12 {
		contents = append(contents, fmt.Sprintf("error timeout case %d", i))
	}
	s := seedRelevance(t, contents...)
	// "error:" is one term once trimmed, but its literal match still leads.
	for _, query := range []string{"error: timeout", "error:"} {
		if got := searchTitles(t, s, query, ""); len(got) != 10 || got[0] != "Parser failure" {
			t.Errorf("default %q = %q, want the literal match first", query, got)
		}
	}
}

func TestSearchKeepsPunctuationOfShortTerms(t *testing.T) {
	contents := []string{"Runtime pin\nbecause Go: 1.22 broke the build"}
	for i := range 12 {
		contents = append(contents, fmt.Sprintf("Notas %d\ncategorías varias", i))
	}
	s := seedRelevance(t, contents...)
	for _, mode := range []string{"", "any"} {
		if got := searchTitles(t, s, "Go:", mode); len(got) == 0 || got[0] != "Runtime pin" {
			t.Errorf("mode %q = %q, want the literal match first", mode, got)
		}
	}
}

func TestSearchDefaultRanksWithTheLongestTerms(t *testing.T) {
	s := seedRelevance(t, "kubernetes rollout", "zinc")
	twelve := "zinc kubernetes aaaa bbbb cccc dddd eeee ffff gggg hhhh iiii jjjj"
	for _, tc := range []struct {
		name, query, mode string
		want              []string
	}{
		{"twelve terms are all used", twelve, "", []string{"kubernetes rollout", "zinc"}},
		{"repeated terms do not count", twelve + " zinc kubernetes?", "", []string{"kubernetes rollout", "zinc"}},
		{"longer terms displace the shortest", twelve + " kkkkk", "", []string{"kubernetes rollout", "zinc"}},
		{"a shorter term is dropped", strings.ReplaceAll(twelve, "aaaa", "aaaaa bbbbb ccccc ddddd eeeee fffff ggggg hhhhh iiiii jjjjj kkkkk"), "", []string{"kubernetes rollout"}},
		{"ties keep the first terms", "kubernetes aaaa bbbb cccc dddd eeee ffff gggg hhhh iiii jjjj kkkk zinc", "", []string{"kubernetes rollout"}},
		{"explicit any uses every term", "kubernetes aaaa bbbb cccc dddd eeee ffff gggg hhhh iiii jjjj kkkk zinc", "any", []string{"kubernetes rollout", "zinc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := searchTitles(t, s, tc.query, tc.mode)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("query %q mode %q = %q, want %q", tc.query, tc.mode, got, tc.want)
			}
		})
	}
}

func TestSearchDefaultSkipsUselessSecondQuery(t *testing.T) {
	s := seedRelevance(t, "aurora nebula", "aurora gateway")
	original := s.hooks.queryItContext
	queries := 0
	s.hooks.queryItContext = func(ctx context.Context, db *sql.DB, query string, args ...any) (rowScanner, error) {
		queries++
		return original(ctx, db, query, args...)
	}
	for query, want := range map[string]int{"aurora": 1, "aurora aurora": 1, "aurora aurora?": 2, "gateway zzzz": 1, "aurora nebula": 2} {
		queries = 0
		if _, err := s.Search(query, SearchOptions{Project: "engram"}); err != nil || queries != want {
			t.Errorf("query %q ran %d queries (err %v), want %d", query, queries, err, want)
		}
	}
}

func TestSearchDefaultKeepsExactTopicKeyFirst(t *testing.T) {
	s := seedRelevance(t, "decision/aurora-key decision/aurora-key", "decision/aurora-key notes")
	if _, err := s.AddObservation(AddObservationParams{SessionID: "s-relevance", Type: "bugfix", Title: "owner", Content: "plain", Project: "engram", Scope: "project", TopicKey: "decision/aurora-key"}); err != nil {
		t.Fatal(err)
	}
	got := searchTitles(t, s, "decision/aurora-key", "")
	if len(got) != 3 || got[0] != "owner" || slices.Contains(got[1:], "owner") {
		t.Fatalf("default = %q, want the topic owner first and only once", got)
	}
}

func TestSearchWithoutTermsIsEmpty(t *testing.T) {
	s := seedRelevance(t, "aurora")
	for _, query := range []string{`""`, `"" ""`, "   "} {
		for _, mode := range []string{"", "any"} {
			if got := searchTitles(t, s, query, mode); len(got) != 0 {
				t.Fatalf("query %q mode %q = %q, want nothing", query, mode, got)
			}
		}
	}
}

func TestSearchIgnoresSentencePunctuationAroundTerms(t *testing.T) {
	s := seedRelevance(t, "nube privada", "literal ??? marks")
	for _, tc := range []struct {
		query string
		match bool
	}{
		{"nube?", true}, {"¿nube?", true}, {"¡nube!", true}, {"nube.", true}, {"nube,", true},
		{"nube;", true}, {"nube:", true}, {"nube?!...", true}, {`¿"nube"?`, true},
		{"¿la nube?", true}, {"ub?", false}, // trimming would leave a short term
		{".nube", false}, {"?nube", false}, {"nube¿", false}, {"nu.be", false}, {"(nube)", false},
	} {
		want := []string{}
		if tc.match {
			want = []string{"nube privada"}
		}
		for _, mode := range []string{"", "any"} {
			if got := searchTitles(t, s, tc.query, mode); !slices.Equal(got, want) {
				t.Errorf("query %q mode %q = %q, want %q", tc.query, mode, got, want)
			}
		}
	}
	for query, want := range map[string][]string{"nube?": {}, "nube": {"nube privada"}} {
		if got := searchTitles(t, s, query, "all"); !slices.Equal(got, want) {
			t.Errorf("explicit all %q = %q, want %q", query, got, want)
		}
	}
	// A term made only of punctuation has nothing to trim around.
	if got := searchTitles(t, s, "???", ""); !slices.Equal(got, []string{"literal ??? marks"}) {
		t.Errorf("punctuation-only term = %q", got)
	}
}
