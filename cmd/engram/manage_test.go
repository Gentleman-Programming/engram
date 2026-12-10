package main

import (
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func withStdin(t *testing.T, content string) {
	t.Helper()
	old := stdinReader
	stdinReader = func() io.Reader { return strings.NewReader(content) }
	t.Cleanup(func() { stdinReader = old })
}

func mustGetObservation(t *testing.T, cfg store.Config, id int64) *store.Observation {
	t.Helper()
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation(%d): %v", id, err)
	}
	return obs
}

func TestCmdGetPrintsTheWholeObservation(t *testing.T) {
	cfg := testConfig(t)
	long := strings.Repeat("a line that search would truncate. ", 40) + "THE-END"
	id := mustSeedObservation(t, cfg, "s-get", "proj", "decision", "Full title", long, "project")

	withArgs(t, "engram", "get", strconv.FormatInt(id, 10))
	stdout, stderr := captureOutput(t, func() { cmdGet(cfg) })
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	for _, want := range []string{"#" + strconv.FormatInt(id, 10), "Full title", "decision", "proj", "THE-END"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("get output missing %q:\n%s", want, stdout)
		}
	}
}

func TestCmdGetJSON(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedObservation(t, cfg, "s-get", "proj", "bugfix", "Json title", "json content", "project")

	withArgs(t, "engram", "get", strconv.FormatInt(id, 10), "--json")
	stdout, _ := captureOutput(t, func() { cmdGet(cfg) })
	var got struct {
		ID      int64  `json:"id"`
		Title   string `json:"title"`
		Content string `json:"content"`
		Pinned  bool   `json:"pinned"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("get --json is not JSON: %v\n%s", err, stdout)
	}
	if got.ID != id || got.Title != "Json title" || got.Content != "json content" || got.Pinned {
		t.Fatalf("unexpected JSON: %+v", got)
	}
}

func TestCmdManageRejectsMissingOrInvalidIDs(t *testing.T) {
	cfg := testConfig(t)
	tests := []struct {
		name string
		run  func(store.Config)
		args []string
		want string
	}{
		{name: "get unknown id", run: cmdGet, args: []string{"get", "999999"}, want: "#999999 not found"},
		{name: "get without id", run: cmdGet, args: []string{"get"}, want: "usage: engram get"},
		{name: "get bad id", run: cmdGet, args: []string{"get", "abc"}, want: "invalid observation id"},
		{name: "update unknown id", run: cmdUpdate, args: []string{"update", "999999", "--title", "x"}, want: "#999999 not found"},
		{name: "update with nothing to change", run: cmdUpdate, args: []string{"update", "1"}, want: "nothing to update"},
		{name: "update unknown flag", run: cmdUpdate, args: []string{"update", "1", "--color", "red"}, want: "unknown flag --color"},
		{name: "pin unknown id", run: cmdPin, args: []string{"pin", "999999"}, want: "#999999 not found"},
		{name: "unpin without id", run: cmdUnpin, args: []string{"unpin"}, want: "usage: engram unpin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, append([]string{"engram"}, tt.args...)...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { tt.run(cfg) })
			if recovered == nil {
				t.Fatalf("expected a non-zero exit")
			}
			if !strings.Contains(stderr, tt.want) {
				t.Fatalf("stderr %q does not contain %q", stderr, tt.want)
			}
		})
	}
}

func TestCmdUpdate(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		stdin string
		check func(t *testing.T, o *store.Observation)
	}{
		{
			name: "title and type",
			args: []string{"--title", "New title", "--type", "decision"},
			check: func(t *testing.T, o *store.Observation) {
				if o.Title != "New title" || o.Type != "decision" {
					t.Fatalf("got title %q type %q", o.Title, o.Type)
				}
			},
		},
		{
			name:  "content from stdin keeps quotes and newlines",
			args:  []string{"--content", "-"},
			stdin: "line one with 'quotes' and $dollars\nline two\n",
			check: func(t *testing.T, o *store.Observation) {
				if !strings.Contains(o.Content, "'quotes' and $dollars\nline two") {
					t.Fatalf("content not taken from stdin: %q", o.Content)
				}
			},
		},
		{
			name: "find and replace",
			args: []string{"--find", "original", "--replace", "edited"},
			check: func(t *testing.T, o *store.Observation) {
				if o.Content != "edited content" {
					t.Fatalf("content = %q", o.Content)
				}
			},
		},
		{
			name: "topic key",
			args: []string{"--topic", "area/subject"},
			check: func(t *testing.T, o *store.Observation) {
				if o.TopicKey == nil || *o.TopicKey != "area/subject" {
					t.Fatalf("topic = %v", o.TopicKey)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			id := mustSeedObservation(t, cfg, "s-upd", "proj", "note", "Old title", "original content", "project")
			withStdin(t, tt.stdin)
			withArgs(t, append([]string{"engram", "update", strconv.FormatInt(id, 10)}, tt.args...)...)
			stdout, stderr := captureOutput(t, func() { cmdUpdate(cfg) })
			if stderr != "" {
				t.Fatalf("expected no stderr, got %q", stderr)
			}
			if !strings.Contains(stdout, "#"+strconv.FormatInt(id, 10)+" updated") {
				t.Fatalf("unexpected stdout %q", stdout)
			}
			tt.check(t, mustGetObservation(t, cfg, id))
		})
	}
}

func TestCmdList(t *testing.T) {
	cfg := testConfig(t)
	mustSeedObservation(t, cfg, "s-list", "alpha", "decision", "Alpha decision", "c", "project")
	mustSeedObservation(t, cfg, "s-list", "alpha", "bugfix", "Alpha bugfix", "c", "project")
	mustSeedObservation(t, cfg, "s-list", "beta", "decision", "Beta decision", "c", "project")

	tests := []struct {
		name     string
		args     []string
		want     []string
		dontWant []string
	}{
		{name: "one project", args: []string{"--project", "alpha"}, want: []string{"Alpha decision", "Alpha bugfix"}, dontWant: []string{"Beta decision"}},
		{name: "one type in a project", args: []string{"--project", "alpha", "--type", "decision"}, want: []string{"Alpha decision"}, dontWant: []string{"Alpha bugfix", "Beta decision"}},
		{name: "every project", args: []string{"--all", "--type", "decision"}, want: []string{"Alpha decision", "Beta decision"}, dontWant: []string{"Alpha bugfix"}},
		{name: "limit", args: []string{"--all", "--limit", "1"}, want: []string{"Beta decision"}, dontWant: []string{"Alpha decision", "Alpha bugfix"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withArgs(t, append([]string{"engram", "list"}, tt.args...)...)
			stdout, stderr := captureOutput(t, func() { cmdList(cfg) })
			if stderr != "" {
				t.Fatalf("expected no stderr, got %q", stderr)
			}
			for _, w := range tt.want {
				if !strings.Contains(stdout, w) {
					t.Errorf("list missing %q:\n%s", w, stdout)
				}
			}
			for _, w := range tt.dontWant {
				if strings.Contains(stdout, w) {
					t.Errorf("list should not show %q:\n%s", w, stdout)
				}
			}
		})
	}

	t.Run("json", func(t *testing.T) {
		withArgs(t, "engram", "list", "--project", "alpha", "--json")
		stdout, _ := captureOutput(t, func() { cmdList(cfg) })
		var got []map[string]any
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("list --json is not a JSON array: %v\n%s", err, stdout)
		}
		if len(got) != 2 {
			t.Fatalf("expected 2 entries, got %d", len(got))
		}
	})
}

func TestCmdPinAndUnpin(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedObservation(t, cfg, "s-pin", "proj", "decision", "Pin me", "c", "project")
	idArg := strconv.FormatInt(id, 10)

	withArgs(t, "engram", "pin", idArg)
	if stdout, stderr := captureOutput(t, func() { cmdPin(cfg) }); stderr != "" || !strings.Contains(stdout, "#"+idArg+" pinned") {
		t.Fatalf("pin: stdout %q stderr %q", stdout, stderr)
	}
	withArgs(t, "engram", "get", idArg)
	if stdout, _ := captureOutput(t, func() { cmdGet(cfg) }); !strings.Contains(stdout, "pinned") {
		t.Fatalf("get should show the pin:\n%s", stdout)
	}

	withArgs(t, "engram", "unpin", idArg)
	if stdout, stderr := captureOutput(t, func() { cmdUnpin(cfg) }); stderr != "" || !strings.Contains(stdout, "#"+idArg+" unpinned") {
		t.Fatalf("unpin: stdout %q stderr %q", stdout, stderr)
	}
}
