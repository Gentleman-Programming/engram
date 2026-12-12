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

func mustSeedTopic(t *testing.T, cfg store.Config, project, scope, topic, title, content string) int64 {
	t.Helper()
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	session := "s-" + project
	if err := s.CreateSession(session, project, "/tmp"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id, err := s.AddObservation(store.AddObservationParams{
		SessionID: session, Project: project, Scope: scope, TopicKey: topic,
		Type: "decision", Title: title, Content: content,
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	return id
}

func TestTopicReferences(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedTopic(t, cfg, "alpha", "project", "area/x", "Alpha topic", "alpha body")
	mustSeedTopic(t, cfg, "beta", "project", "area/x", "Beta topic", "beta body")
	twoScopes := mustSeedTopic(t, cfg, "alpha", "project", "area/both", "Both project", "p")
	mustSeedTopic(t, cfg, "alpha", "personal", "area/both", "Both personal", "q")

	t.Run("get by topic with --project", func(t *testing.T) {
		withArgs(t, "engram", "get", "topic:area/x", "--project", "alpha")
		stdout, stderr := captureOutput(t, func() { cmdGet(cfg) })
		if stderr != "" || !strings.Contains(stdout, "#"+strconv.FormatInt(id, 10)+" [decision] Alpha topic") {
			t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
		}
	})
	t.Run("get by topic@project", func(t *testing.T) {
		withArgs(t, "engram", "get", "topic:area/x@beta")
		stdout, _ := captureOutput(t, func() { cmdGet(cfg) })
		if !strings.Contains(stdout, "Beta topic") || strings.Contains(stdout, "Alpha topic") {
			t.Fatalf("stdout=%q", stdout)
		}
	})
	t.Run("update by topic appends", func(t *testing.T) {
		withStdin(t, "added line\n")
		withArgs(t, "engram", "update", "topic:area/x@alpha", "--append", "-")
		if _, stderr := captureOutput(t, func() { cmdUpdate(cfg) }); stderr != "" {
			t.Fatalf("stderr=%q", stderr)
		}
		if got := mustGetObservation(t, cfg, id).Content; got != "alpha body\nadded line" {
			t.Fatalf("content = %q", got)
		}
	})
	t.Run("pin by topic", func(t *testing.T) {
		withArgs(t, "engram", "pin", "topic:area/x@alpha")
		if stdout, _ := captureOutput(t, func() { cmdPin(cfg) }); !strings.Contains(stdout, "#"+strconv.FormatInt(id, 10)+" pinned") {
			t.Fatalf("stdout=%q", stdout)
		}
	})

	errorCases := []struct {
		name string
		args []string
		want string
	}{
		{name: "unknown topic", args: []string{"get", "topic:area/none@alpha"}, want: `no memory with topic "area/none" in project alpha`},
		{name: "topic in two scopes", args: []string{"get", "topic:area/both@alpha"}, want: "#" + strconv.FormatInt(twoScopes, 10) + " (project)"},
		{name: "append with content", args: []string{"update", "1", "--append", "x", "--content", "y"}, want: "--append cannot be combined"},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, append([]string{"engram"}, tt.args...)...)
			run := cmdGet
			if tt.args[0] == "update" {
				run = cmdUpdate
			}
			_, stderr, recovered := captureOutputAndRecover(t, func() { run(cfg) })
			if recovered == nil || !strings.Contains(stderr, tt.want) {
				t.Fatalf("recovered=%v stderr=%q, want %q", recovered, stderr, tt.want)
			}
		})
	}
}

func TestCmdGetSeveralAndMaxChars(t *testing.T) {
	cfg := testConfig(t)
	a := mustSeedObservation(t, cfg, "s-m", "proj", "note", "First", strings.Repeat("x", 50), "project")
	b := mustSeedObservation(t, cfg, "s-m", "proj", "note", "Second", "short", "project")
	ids := []string{strconv.FormatInt(a, 10), strconv.FormatInt(b, 10)}

	withArgs(t, append(append([]string{"engram", "get"}, ids...), "--max-chars", "10")...)
	stdout, _ := captureOutput(t, func() { cmdGet(cfg) })
	if !strings.Contains(stdout, "First") || !strings.Contains(stdout, "Second") {
		t.Fatalf("both observations expected:\n%s", stdout)
	}
	if strings.Contains(stdout, strings.Repeat("x", 11)) || !strings.Contains(stdout, "(+40 chars)") {
		t.Fatalf("content should be cut at 10 chars:\n%s", stdout)
	}

	withArgs(t, append(append([]string{"engram", "get"}, ids...), "--json")...)
	stdout, _ = captureOutput(t, func() { cmdGet(cfg) })
	var got []map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil || len(got) != 2 {
		t.Fatalf("several ids with --json should give an array of 2: %v\n%s", err, stdout)
	}
}

func TestCmdSaveReadsContentFromStdin(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	withCwd(t, t.TempDir())
	content := "decided X because 'quoted' and $notavar\nsecond line\n"
	withStdin(t, content)
	withArgs(t, "engram", "save", "Stdin title", "-", "--project", "example", "--topic", "area/stdin")
	stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
	if stderr != "" || !strings.Contains(stdout, "Memory saved: #") {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
	id, err := strconv.ParseInt(strings.SplitN(strings.TrimPrefix(stdout, "Memory saved: #"), " ", 2)[0], 10, 64)
	if err != nil {
		t.Fatalf("cannot read the saved id from %q: %v", stdout, err)
	}
	if got := mustGetObservation(t, cfg, id).Content; !strings.Contains(got, "'quoted' and $notavar\nsecond line") {
		t.Fatalf("content not taken from stdin: %q", got)
	}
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

func TestCmdSearchOutput(t *testing.T) {
	cfg := testConfig(t)
	long := "unicorn notes " + strings.Repeat("filler ", 80) + "TAIL-MARK"
	mustSeedTopic(t, cfg, "alpha", "project", "area/unicorn", "Unicorn decision", long)
	mustSeedTopic(t, cfg, "beta", "project", "area/dragon", "Dragon decision", "dragon notes")
	mustSeedTopic(t, cfg, "cross-border", "project", "area/misc", "Misc", "misc notes")

	run := func(t *testing.T, args ...string) (string, string) {
		t.Helper()
		withArgs(t, append([]string{"engram", "search"}, args...)...)
		return captureOutput(t, func() { cmdSearch(cfg) })
	}

	t.Run("shows the topic and cuts long content", func(t *testing.T) {
		stdout, _ := run(t, "unicorn", "--project", "alpha")
		if !strings.Contains(stdout, "topic: area/unicorn") || strings.Contains(stdout, "TAIL-MARK") {
			t.Fatalf("stdout=%s", stdout)
		}
	})
	t.Run("--full keeps the whole content", func(t *testing.T) {
		stdout, _ := run(t, "unicorn", "--project", "alpha", "--full")
		if !strings.Contains(stdout, "TAIL-MARK") {
			t.Fatalf("stdout=%s", stdout)
		}
	})
	t.Run("--json", func(t *testing.T) {
		stdout, _ := run(t, "unicorn", "--project", "alpha", "--json")
		var got []map[string]any
		if err := json.Unmarshal([]byte(stdout), &got); err != nil || len(got) != 1 || got[0]["topic_key"] != "area/unicorn" {
			t.Fatalf("err=%v stdout=%s", err, stdout)
		}
	})
	t.Run("empty result points to the projects that do match", func(t *testing.T) {
		stdout, _ := run(t, "dragon", "--project", "alpha")
		if !strings.Contains(stdout, "No memories found") || !strings.Contains(stdout, "1 in other projects: beta (1)") {
			t.Fatalf("stdout=%s", stdout)
		}
	})

	errorCases := []struct {
		name string
		args []string
		want string
	}{
		{name: "unknown project suggests a close name", args: []string{"misc", "--project", "crossborder"}, want: "did you mean: cross-border"},
		{name: "unknown flag is not searched as text", args: []string{"unicorn", "--jsn"}, want: "unknown flag --jsn"},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, append([]string{"engram", "search"}, tt.args...)...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
			if recovered == nil || !strings.Contains(stderr, tt.want) {
				t.Fatalf("recovered=%v stderr=%q, want %q", recovered, stderr, tt.want)
			}
		})
	}
}

func TestCmdSaveSaysWhenItRevised(t *testing.T) {
	stubExitWithPanic(t)
	cfg := testConfig(t)
	withCwd(t, t.TempDir())
	save := func(content string) string {
		t.Helper()
		withArgs(t, "engram", "save", "Same topic", content, "--project", "example", "--topic", "area/same")
		stdout, stderr := captureOutput(t, func() { cmdSave(cfg) })
		if stderr != "" {
			t.Fatalf("stderr=%q", stderr)
		}
		return stdout
	}
	if first := save("first version"); strings.Contains(first, "revised") {
		t.Fatalf("a new memory must not say revised: %q", first)
	}
	if second := save("second version"); !strings.Contains(second, "revised an existing memory (revision 2)") {
		t.Fatalf("second save should say it revised: %q", second)
	}
}

func TestCommandHelp(t *testing.T) {
	tests := []struct {
		cmd      string
		want     []string
		dontWant []string
	}{
		{cmd: "save", want: []string{"save <title> <msg>", "--topic KEY"}, dontWant: []string{"delete <obs_id>"}},
		{cmd: "delete", want: []string{"delete <obs_id>", "delete session <id>", "delete project <name>"}, dontWant: []string{"timeline"}},
		{cmd: "get", want: []string{"get <ref>...", "topic:KEY[@PROJECT]", "--max-chars N"}},
		{cmd: "no-such-command", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			got := commandHelp(tt.cmd)
			if tt.want == nil && got != "" {
				t.Fatalf("unknown command should give no help, got %q", got)
			}
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("help for %s misses %q:\n%s", tt.cmd, w, got)
				}
			}
			for _, w := range tt.dontWant {
				if strings.Contains(got, w) {
					t.Errorf("help for %s should not include %q:\n%s", tt.cmd, w, got)
				}
			}
		})
	}
}

func TestCmdReview(t *testing.T) {
	cfg := testConfig(t)
	id := mustSeedTopic(t, cfg, "alpha", "project", "area/old", "Old decision", "c")

	old := storeNeedingReview
	t.Cleanup(func() { storeNeedingReview = old })
	var gotProject string
	storeNeedingReview = func(s *store.Store, project string, limit int) ([]store.Observation, error) {
		gotProject = project
		o, err := s.GetObservation(id)
		if err != nil {
			return nil, err
		}
		return []store.Observation{*o}, nil
	}

	t.Run("lists what is due in the project", func(t *testing.T) {
		withArgs(t, "engram", "review", "--project", "alpha")
		stdout, stderr := captureOutput(t, func() { cmdReview(cfg) })
		if stderr != "" || gotProject != "alpha" || !strings.Contains(stdout, "#"+strconv.FormatInt(id, 10)) || !strings.Contains(stdout, "Old decision") {
			t.Fatalf("project=%q stdout=%q stderr=%q", gotProject, stdout, stderr)
		}
	})
	t.Run("mark resets the review date", func(t *testing.T) {
		withArgs(t, "engram", "review", "mark", "topic:area/old@alpha")
		stdout, stderr := captureOutput(t, func() { cmdReview(cfg) })
		if stderr != "" || !strings.Contains(stdout, "#"+strconv.FormatInt(id, 10)+" marked as reviewed") {
			t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
		}
	})
}

func TestCmdDeleteSeveralIDs(t *testing.T) {
	cfg := testConfig(t)
	a := mustSeedObservation(t, cfg, "s-del", "proj", "note", "A", "a", "project")
	b := mustSeedObservation(t, cfg, "s-del", "proj", "note", "B", "b", "project")
	keep := mustSeedObservation(t, cfg, "s-del", "proj", "note", "Keep", "k", "project")

	withArgs(t, "engram", "delete", strconv.FormatInt(a, 10), strconv.FormatInt(b, 10))
	stdout, stderr := captureOutput(t, func() { cmdDelete(cfg) })
	if stderr != "" || !strings.Contains(stdout, "#"+strconv.FormatInt(a, 10)+" soft-deleted") || !strings.Contains(stdout, "#"+strconv.FormatInt(b, 10)+" soft-deleted") {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	for _, id := range []int64{a, b} {
		if _, err := s.GetObservation(id); err == nil {
			t.Errorf("#%d should be deleted", id)
		}
	}
	if _, err := s.GetObservation(keep); err != nil {
		t.Errorf("#%d should be untouched: %v", keep, err)
	}
}
