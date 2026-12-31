package plugin_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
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

func TestLifecycleHookOutput(t *testing.T) {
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
			for name, filler := range map[string]string{"ascii": "word ", "multibyte": "記憶 ", "older server": "word "} {
				t.Run(host+"/"+script+"/"+name, func(t *testing.T) {
					root := t.TempDir()
					db, err := store.New(store.FallbackConfig(filepath.Join(root, "data")))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = db.Close() })
					const sessionID = "context-size-host"
					if err := db.StartSessionWithOwnershipMode(sessionID, "full-project", root, ownership); err != nil {
						t.Fatal(err)
					}
					if err := db.StartSessionWithOwnershipMode("other", "full-project", root, store.SessionOwnershipProjectOwned); err != nil {
						t.Fatal(err)
					}
					add := func(session, title string) {
						t.Helper()
						if _, err := db.AddObservation(store.AddObservationParams{
							SessionID: session, Project: "full-project", Scope: "project", Type: "decision",
							Title: title, Content: title + strings.Repeat(filler, 80),
						}); err != nil {
							t.Fatal(err)
						}
					}
					add("other", "foreign memory")
					for i := range 45 {
						add(sessionID, fmt.Sprintf("memory %02d", i))
						if i < 12 {
							if _, err := db.AddPrompt(store.AddPromptParams{SessionID: sessionID, Project: "full-project", Content: strings.Repeat(filler, 60)}); err != nil {
								t.Fatal(err)
							}
						}
					}
					production := server.New(db, 0).Handler()
					endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if name == "older server" {
							query := r.URL.Query()
							query.Del("max_bytes")
							r.URL.RawQuery = query.Encode()
						}
						production.ServeHTTP(w, r)
					}))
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
					for _, want := range []string{sessionID, "ACTIVE PROTOCOL", "not a replacement for `mem_save`"} {
						if !strings.Contains(output, want) {
							t.Errorf("missing %q (stderr %q)", want, diagnostic.String())
						}
					}
					recovers := script == "post-compaction.sh" && name != "older server"
					if got := strings.Contains(output, "memory 44"); got != recovers {
						t.Errorf("newest memory of this session present = %v, want %v", got, recovers)
					}
					if strings.Contains(output, "foreign memory") {
						t.Error("another session's memory was injected")
					}
				})
			}
		}
	}
}
