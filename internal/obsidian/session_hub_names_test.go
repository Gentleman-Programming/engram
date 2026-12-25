package obsidian

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const resumedSession = "2f0c8f3e-6a51-4c0e-9d0b-1f7f5f0f4a11:resume:2"

// sessionHubNames lists the entries of _sessions, so a leftover hub is visible.
func sessionHubNames(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "_sessions"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestSessionHubName(t *testing.T) {
	for _, tc := range []struct{ goos, id, want string }{
		{"windows", "s:resume:2", "s--resume--2.md"},
		{"windows", "manual-save-demo", "manual-save-demo.md"},
		{"darwin", "s:resume:2", "s:resume:2.md"},
		{"linux", "s:resume:2", "s:resume:2.md"},
	} {
		if got := sessionHubName(tc.goos, tc.id); got != tc.want {
			t.Errorf("sessionHubName(%q, %q) = %q, want %q", tc.goos, tc.id, got, tc.want)
		}
	}
}

func TestResumedSessionHubExport(t *testing.T) {
	dir, root := newReconcileVault(t)
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{
		makeObs(1, resumedSession, "demo", "manual", "live", "", "2026-01-01T10:00:00Z"),
	}}}
	want := sessionHubName(runtime.GOOS, resumedSession)
	for range 2 { // the second, incremental run must settle on the same hub
		r, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Errors) != 0 || r.HubsCreated != 1 || r.Deleted != 0 {
			t.Fatalf("export: %+v", r)
		}
		if got := sessionHubNames(t, root); !reflect.DeepEqual(got, []string{want}) {
			t.Fatalf("session hubs = %q, want only %q", got, want)
		}
		if got := readStateFiles(t, root).SessionHubs[resumedSession]; got != filepath.Join("_sessions", want) {
			t.Fatalf("tracked hub = %q", got)
		}
		content, err := os.ReadFile(filepath.Join(root, "_sessions", want))
		if err != nil || !strings.Contains(string(content), "session_id: "+resumedSession+"\n") || !strings.Contains(string(content), "[[live-1]]") {
			t.Fatalf("hub must keep the real session ID and its note link: %q %v", content, err)
		}
	}
}
