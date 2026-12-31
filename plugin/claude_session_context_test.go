package plugin_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestClaudeLifecycleConfirmedContext(t *testing.T) {
	requireHookBinaries(t)
	binary := bashScriptPath(t, buildEngramBinary(t))
	for _, script := range []string{"session-start.sh", "post-compaction.sh"} {
		for _, mode := range []string{"full", "slim", "core"} {
			t.Run(script+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				db, err := store.New(store.FallbackConfig(filepath.Join(root, "data")))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				const host = "context-resume-host"
				if err := db.StartSessionWithOwnershipMode(host, "persisted-owner", root, store.SessionOwnershipProjectOwned); err != nil {
					t.Fatal(err)
				}
				if err := db.EndSession(host, "finished"); err != nil {
					t.Fatal(err)
				}
				production := server.New(db, 0).Handler()
				var registrations atomic.Int32
				endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Fixture-Authentication") != "curl" {
						http.Error(w, "external server requires curl authentication", http.StatusUnauthorized)
						return
					}
					if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
						registrations.Add(1)
					}
					switch r.URL.Path {
					case "/project/current":
						_, _ = io.WriteString(w, `{"project":"new-cwd-owner","project_source":"config"}`)
					case "/context/compaction":
						if got := r.URL.Query().Get("session_id"); got != host+":resume:2" {
							t.Errorf("recovered session %q, want the live continuation", got)
						}
						_, _ = io.WriteString(w, `{"context":"synthetic history"}`)
					case "/sessions/" + host:
						if registrations.Load() != 0 {
							http.Error(w, "session lookup unavailable after registration", http.StatusServiceUnavailable)
							return
						}
						production.ServeHTTP(w, r)
					default:
						production.ServeHTTP(w, r)
					}
				}))
				defer endpoint.Close()
				stubDir := t.TempDir()
				wrapper := "#!/bin/bash\nif [ \"$*\" = \"protocol-mode claude-code\" ]; then printf '%s\\n' '" + mode + "'; exit 0; fi\nexec " + codexIntentQuote(binary) + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(stubDir, "engram"), []byte(wrapper), 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{".curlrc", "_curlrc"} {
					if err := os.WriteFile(filepath.Join(root, name), []byte("header = \"X-Fixture-Authentication: curl\"\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				input, _ := json.Marshal(map[string]string{"session_id": host, "cwd": root, "source": "resume"})
				output, diagnostic := runHookWithStderr(t, script, string(input), map[string]string{
					"ENGRAM_PROFILE": mode, "ENGRAM_URL": endpoint.URL, "ENGRAM_DATA_DIR": filepath.Join(root, "data"),
					"PATH": stubDir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": root, "USERPROFILE": root, "CURL_HOME": root,
				})
				if got := registrations.Load(); got != 1 {
					t.Fatalf("lifecycle made %d authenticated registration requests, want one: %q", got, diagnostic)
				}
				if !strings.Contains(output, `Confirmed Engram session ID (JSON): "context-resume-host:resume:2"`) {
					t.Fatalf("missing effective continuation in %s context: %q", mode, output)
				}
				recovery := strings.Index(output, "synthetic history")
				if (recovery >= 0) != (script == "post-compaction.sh") {
					t.Fatalf("session recovery belongs only after compaction: %q", output)
				}
				if recovery >= 0 && strings.Index(output, "Confirmed Engram session ID") > recovery {
					t.Fatal("identity must precede the session recovery")
				}
				if script == "post-compaction.sh" && mode != "core" && !strings.Contains(output, "Use project: 'persisted-owner'") {
					t.Fatalf("summary lost the persisted project: %q", output)
				}
				if strings.Contains(output, "ACTIVE PROTOCOL") != (mode == "full") {
					t.Fatalf("protocol mode changed: %q", output)
				}
				if mode == "core" {
					if !strings.Contains(output, "Engram core") || strings.Contains(output, "mem_session_") || strings.Contains(output, "mem_review") {
						t.Fatalf("wrong profile: %q", output)
					}
					if script == "post-compaction.sh" && !strings.Contains(output, "mem_save with type session_summary") {
						t.Fatal("missing core summary")
					}
					if script == "post-compaction.sh" && !strings.Contains(output, `mem_search using match_mode: "all" and distinctive words from the title`) {
						t.Fatal("uncertain saves must be verified strictly")
					}
				} else if script == "post-compaction.sh" && !strings.Contains(output, "FIRST: Call mem_session_summary") {
					t.Fatal("compaction recovery instruction missing")
				}
			})
		}
	}
}
