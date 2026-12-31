package plugin_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// Claude Code 2.1.358 keeps at most this many characters of a hook's output.
// Anything longer reaches the model as a file path and a 2,000-character preview.
const claudeHookOutputLimit = 10000

func TestClaudeLifecycleContextFitsHookOutput(t *testing.T) {
	requireHookBinaries(t)
	binary := bashScriptPath(t, buildEngramBinary(t))
	for _, script := range []string{"session-start.sh", "post-compaction.sh"} {
		for name, filler := range map[string]string{"ascii": "word ", "multibyte": "記憶 "} {
			t.Run(script+"/"+name, func(t *testing.T) {
				root := t.TempDir()
				db, err := store.New(store.FallbackConfig(filepath.Join(root, "data")))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				long := strings.Repeat(filler, 60)
				for i := range 6 {
					id := fmt.Sprintf("past-%d", i)
					if err := db.StartSessionWithOwnershipMode(id, "full-project", root, store.SessionOwnershipProjectOwned); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if _, err := db.AddPrompt(store.AddPromptParams{SessionID: id, Project: "full-project", Content: long}); err != nil {
							t.Fatal(err)
						}
					}
					if err := db.EndSession(id, long); err != nil {
						t.Fatal(err)
					}
				}
				const host = "context-size-host"
				if err := db.StartSessionWithOwnershipMode(host, "full-project", root, store.SessionOwnershipProjectOwned); err != nil {
					t.Fatal(err)
				}
				for i := range 45 {
					id, err := db.AddObservation(store.AddObservationParams{
						SessionID: host, Project: "full-project", Scope: "project", Type: "decision",
						Title: fmt.Sprintf("memory %02d %s", i, strings.Repeat(filler, 16)), Content: fmt.Sprintf("body %02d", i),
					})
					if err != nil {
						t.Fatal(err)
					}
					if i < 25 {
						if err := db.PinObservation(id); err != nil {
							t.Fatal(err)
						}
					}
				}
				endpoint := httptest.NewServer(server.New(db, 0).Handler())
				defer endpoint.Close()
				stubDir := t.TempDir()
				wrapper := "#!/bin/bash\nexec " + codexIntentQuote(binary) + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(stubDir, "engram"), []byte(wrapper), 0700); err != nil {
					t.Fatal(err)
				}
				input, _ := json.Marshal(map[string]string{"session_id": host, "cwd": root, "source": "startup"})
				output, diagnostic := runHookWithStderr(t, script, string(input), map[string]string{
					"ENGRAM_PROFILE": "", "ENGRAM_URL": endpoint.URL, "ENGRAM_DATA_DIR": filepath.Join(root, "data"),
					"PATH": stubDir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": root, "USERPROFILE": root,
				})
				if got := utf8.RuneCountInString(output); got > claudeHookOutputLimit {
					t.Errorf("hook printed %d characters, Claude Code keeps %d", got, claudeHookOutputLimit)
				}
				for _, want := range []string{"Confirmed Engram session ID", "not a replacement for `mem_save`", "memory 44", "### Recent Sessions"} {
					if !strings.Contains(output, want) {
						t.Errorf("missing %q (stderr %q)", want, diagnostic)
					}
				}
				if recent, sessions := strings.Index(output, "### Recent Observations"), strings.Index(output, "### Recent Sessions"); recent < 0 || recent > sessions {
					t.Errorf("recent memories must come first: observations at %d, sessions at %d", recent, sessions)
				}
				if got := strings.Count(output, "## Memory from Previous Sessions"); got != 1 {
					t.Errorf("memory heading printed %d times", got)
				}
			})
		}
	}
}
