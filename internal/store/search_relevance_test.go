package store

import (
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

func TestSearchDefaultKeepsStrictMatchWithDoubledQuotes(t *testing.T) {
	s := seedRelevance(t, `one hello"world`, `two hello""world`)
	if got := searchTitles(t, s, `hello""world`, ""); len(got) == 0 || got[0] != `two hello""world` {
		t.Fatalf("default = %q, want the strict match first", got)
	}
}

func TestSearchDefaultCountsRepeatedTermsOnce(t *testing.T) {
	contents := []string{"quasar", "aurora one", "aurora two", "aurora three"}
	for i := range 20 {
		contents = append(contents, fmt.Sprintf("unrelated note %d", i))
	}
	s := seedRelevance(t, contents...)
	query := strings.Repeat("aurora ", 100) + "quasar"
	if got, want := searchTitles(t, s, query, ""), searchTitles(t, s, "aurora quasar", ""); !slices.Equal(got, want) {
		t.Fatalf("repeated terms = %q, want the order of the distinct terms %q", got, want)
	}
}

func TestSearchMatchesCombiningMarks(t *testing.T) {
	s := seedRelevance(t, "de ne\u0301 memo", "\u0e17\u0e35\u0e48 note")
	for _, tc := range []struct{ query, mode, want string }{
		// FTS5 drops the accent, which leaves two letters and no trigram.
		{"de ne\u0301", "", "de ne\u0301 memo"},
		{"de ne\u0301", "all", "de ne\u0301 memo"},
		{"de ne\u0301", "any", "de ne\u0301 memo"},
		// FTS5 keeps Thai marks, so this word still counts for relevance.
		{"\u0e17\u0e35\u0e48 aurora", "", "\u0e17\u0e35\u0e48 note"},
		{"\u0e17\u0e35\u0e48 aurora", "any", "\u0e17\u0e35\u0e48 note"},
	} {
		if got := searchTitles(t, s, tc.query, tc.mode); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("query %q mode %q = %q, want %q", tc.query, tc.mode, got, tc.want)
		}
	}
}

func TestSearchDefaultWithLimitOneReturnsTheFullMatch(t *testing.T) {
	filler := strings.Repeat("long filler text about other things ", 20)
	s := seedRelevance(t, "full\n"+filler+"aurora nebula", "aurora partial", "nebula partial")
	ranked, err := s.SearchContext(t.Context(), "aurora nebula", SearchOptions{Limit: 1, MatchMode: "any"})
	if err != nil || len(ranked) != 1 || ranked[0].Title == "full" {
		t.Fatalf("any = %v, err = %v, want a partial match to rank first", ranked, err)
	}
	got, err := s.SearchContext(t.Context(), "aurora nebula", SearchOptions{Limit: 1})
	if err != nil || len(got) != 1 || got[0].Title != "full" {
		t.Fatalf("limit 1 = %v, err = %v, want the full match", got, err)
	}
}
