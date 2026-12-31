package plugin_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// Both hosts keep at most this much of a hook's output: Claude Code 2.1.358
// counts characters and leaves a 2,000-character preview of anything longer;
// Codex 0.180.0 counts bytes and drops the middle.
const hookOutputLimit = 10000

func TestLifecycleContextFitsHookOutput(t *testing.T) {
	requireHookBinaries(t)
	binary := bashScriptPath(t, buildEngramBinary(t))
	for host, size := range map[string]func(string) int{
		"claude-code": utf8.RuneCountInString,
		"codex":       func(output string) int { return len(output) },
	} {
		ownership := store.SessionOwnershipProjectOwned
		if host == "codex" {
			ownership = store.SessionOwnershipShared
		}
		for _, script := range []string{"session-start.sh", "post-compaction.sh"} {
			for name, filler := range map[string]string{"ascii": "word ", "multibyte": "記憶 "} {
				t.Run(host+"/"+script+"/"+name, func(t *testing.T) {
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
					const sessionID = "context-size-host"
					if err := db.StartSessionWithOwnershipMode(sessionID, "full-project", root, ownership); err != nil {
						t.Fatal(err)
					}
					for i := range 45 {
						id, err := db.AddObservation(store.AddObservationParams{
							SessionID: sessionID, Project: "full-project", Scope: "project", Type: "decision",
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
					if err := os.Mkdir(filepath.Join(root, ".engram"), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(root, ".engram", "config.json"), []byte(`{"project_name":"full-project"}`), 0600); err != nil {
						t.Fatal(err)
					}
					stubDir := t.TempDir()
					wrapper := "#!/bin/bash\nexec " + codexIntentQuote(binary) + " \"$@\"\n"
					if err := os.WriteFile(filepath.Join(stubDir, "engram"), []byte(wrapper), 0700); err != nil {
						t.Fatal(err)
					}
					input, _ := json.Marshal(map[string]string{"session_id": sessionID, "cwd": root, "source": "startup"})
					command := exec.Command("bash", bashScriptPath(t, filepath.Join(repoRoot(t), "plugin", host, "scripts", script)))
					command.Dir = root
					command.Stdin = bytes.NewReader(input)
					command.Env = append(os.Environ(),
						"ENGRAM_PROFILE=", "ENGRAM_PROJECT=", "ENGRAM_SOCKET=", "PI_CODING_AGENT=", "ENGRAM_URL="+endpoint.URL,
						"ENGRAM_DATA_DIR="+filepath.Join(root, "data"), "HOME="+root, "USERPROFILE="+root,
						"PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
					var diagnostic bytes.Buffer
					command.Stderr = &diagnostic
					stdout, err := command.Output()
					if err != nil {
						t.Fatalf("%v: %s", err, &diagnostic)
					}
					output := string(stdout)
					if got := size(output); got > hookOutputLimit {
						t.Errorf("hook printed %d, %s keeps %d", got, host, hookOutputLimit)
					}
					for _, want := range []string{sessionID, "ACTIVE PROTOCOL", "not a replacement for `mem_save`", "memory 44", "### Recent Sessions"} {
						if !strings.Contains(output, want) {
							t.Errorf("missing %q (stderr %q)", want, diagnostic.String())
						}
					}
					if recent, sessions := strings.Index(output, "### Recent Observations"), strings.Index(output, "### Recent Sessions"); recent < 0 || recent > sessions {
						t.Errorf("recent memories must come first: observations at %d, sessions at %d", recent, sessions)
					}
				})
			}
		}
	}
}
