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

func TestResumedSessionHubFilenameHasNoColon(t *testing.T) {
	dir, root := newReconcileVault(t)
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{
		makeObs(1, resumedSession, "demo", "manual", "live", "", "2026-01-01T10:00:00Z"),
	}}}
	want := strings.ReplaceAll(resumedSession, ":", "--") + ".md"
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

// A vault from an older version keeps its hub where it is: nothing is renamed,
// removed or written under the new name, which the user may have taken.
func TestResumedSessionHubKeepsItsExistingName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a filename containing ':' cannot exist on Windows")
	}
	const session = "s:resume:2"
	dir, root := newReconcileVault(t)
	obs := makeObs(1, session, "demo", "manual", "live", "", "2026-01-01T10:00:00Z")
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{obs}}}
	if _, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export(); err != nil {
		t.Fatal(err)
	}
	oldPath, newPath := filepath.Join("_sessions", "s:resume:2.md"), filepath.Join("_sessions", "s--resume--2.md")
	if err := os.Rename(filepath.Join(root, newPath), filepath.Join(root, oldPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, newPath), []byte("my copy"), 0644); err != nil {
		t.Fatal(err)
	}
	state := readStateFiles(t, root)
	state.SessionHubs[session] = oldPath
	if err := WriteState(filepath.Join(root, ".engram-sync-state.json"), state); err != nil {
		t.Fatal(err)
	}

	ms.exportData.Observations = append(ms.exportData.Observations, makeObs(2, session, "demo", "manual", "later", "", "2026-01-02T10:00:00Z"))
	r, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil || len(r.Errors) != 0 || r.Deleted != 0 || r.HubsCreated != 1 {
		t.Fatalf("export: %+v %v", r, err)
	}
	if got := sessionHubNames(t, root); !reflect.DeepEqual(got, []string{"s--resume--2.md", "s:resume:2.md"}) {
		t.Fatalf("hubs = %q", got)
	}
	if content, err := os.ReadFile(filepath.Join(root, oldPath)); err != nil || !strings.Contains(string(content), "[[later-2]]") {
		t.Fatalf("existing hub was not updated: %q %v", content, err)
	}
	if content, err := os.ReadFile(filepath.Join(root, newPath)); err != nil || string(content) != "my copy" {
		t.Fatalf("the user's file changed: %q %v", content, err)
	}
	if got := readStateFiles(t, root).SessionHubs[session]; got != oldPath {
		t.Fatalf("tracked = %q", got)
	}

	// Without the old file, as when the vault moves to Windows, the new name is used.
	if err := os.Rename(filepath.Join(root, oldPath), filepath.Join(root, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	r, err = NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil || len(r.Errors) != 0 || r.HubsCreated != 1 {
		t.Fatalf("export: %+v %v", r, err)
	}
	if got := readStateFiles(t, root).SessionHubs[session]; got != newPath {
		t.Fatalf("tracked = %q, want %q", got, newPath)
	}
}
