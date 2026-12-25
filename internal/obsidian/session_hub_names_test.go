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

// seedColonHubs reproduces a vault left by a version that used the raw session
// ID as the hub filename: exported notes plus one tracked hub per session.
func seedColonHubs(t *testing.T, ms *mockStore, dir, root string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a hub filename containing ':' cannot exist on Windows")
	}
	if _, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export(); err != nil {
		t.Fatal(err)
	}
	state := readStateFiles(t, root)
	for id, current := range state.SessionHubs {
		old := filepath.Join("_sessions", id+".md")
		if err := os.Rename(filepath.Join(root, current), filepath.Join(root, old)); err != nil {
			t.Fatal(err)
		}
		state.SessionHubs[id] = old
	}
	if err := WriteState(filepath.Join(root, ".engram-sync-state.json"), state); err != nil {
		t.Fatal(err)
	}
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

func TestSessionHubRenameRetiresOnlyTrackedHubsInScope(t *testing.T) {
	dir, root := newReconcileVault(t)
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{
		makeObs(1, "mine:resume:2", "demo", "manual", "mine", "", "2026-01-01T10:00:00Z"),
		makeObs(2, "theirs:resume:2", "foreign", "manual", "theirs", "", "2026-01-01T10:00:00Z"),
	}}}
	seedColonHubs(t, ms, dir, root)
	if err := os.WriteFile(filepath.Join(root, "_sessions", "untracked:resume:2.md"), []byte("user file"), 0644); err != nil {
		t.Fatal(err)
	}

	r, err := NewExporter(ms, ExportConfig{VaultPath: dir, Project: "demo"}).Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 0 || r.Deleted != 1 || r.HubsCreated != 1 || r.Skipped != 1 {
		t.Fatalf("scoped export: %+v", r)
	}
	if got, want := sessionHubNames(t, root), []string{"mine--resume--2.md", "theirs:resume:2.md", "untracked:resume:2.md"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after scoped export: hubs = %q, want %q", got, want)
	}
	if got, want := readStateFiles(t, root).SessionHubs, map[string]string{
		"mine:resume:2":   filepath.Join("_sessions", "mine--resume--2.md"),
		"theirs:resume:2": filepath.Join("_sessions", "theirs:resume:2.md"),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after scoped export: tracked = %q, want %q", got, want)
	}

	r, err = NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 0 || r.Deleted != 1 || r.HubsCreated != 2 {
		t.Fatalf("full export: %+v", r)
	}
	if got, want := sessionHubNames(t, root), []string{"mine--resume--2.md", "theirs--resume--2.md", "untracked:resume:2.md"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after full export: hubs = %q, want %q", got, want)
	}
}

func TestSessionHubRenameRetriesFailedRemoval(t *testing.T) {
	t.Run("session still has notes", func(t *testing.T) { testRetriesFailedRemoval(t, false) })
	t.Run("session lost its notes", func(t *testing.T) { testRetriesFailedRemoval(t, true) })
}

func testRetriesFailedRemoval(t *testing.T, deletedToo bool) {
	t.Helper()
	dir, root := newReconcileVault(t)
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{
		makeObs(1, "s:resume:2", "demo", "manual", "live", "", "2026-01-01T10:00:00Z"),
	}}}
	seedColonHubs(t, ms, dir, root)
	old := filepath.Join(root, "_sessions", "s:resume:2.md")
	saved := filepath.Join(root, "saved-hub")
	if err := os.Rename(old, saved); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory in the hub's place cannot be removed.
	if err := os.MkdirAll(filepath.Join(old, "blocker"), 0755); err != nil {
		t.Fatal(err)
	}

	r, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 1 || !strings.Contains(r.Errors[0].Error(), "delete ") || r.Deleted != 0 || r.HubsCreated != 1 {
		t.Fatalf("failed removal must be reported: %+v", r)
	}
	if got := sessionHubNames(t, root); !reflect.DeepEqual(got, []string{"s--resume--2.md", "s:resume:2.md"}) {
		t.Fatalf("after failed removal: hubs = %q", got)
	}
	oldPath, newPath := filepath.Join("_sessions", "s:resume:2.md"), filepath.Join("_sessions", "s--resume--2.md")
	state := readStateFiles(t, root)
	if state.SessionHubs["s:resume:2"] != newPath || !reflect.DeepEqual(state.PendingRetirements, map[int64][]string{1: {oldPath}}) {
		t.Fatalf("both files must stay tracked: hubs = %q, pending = %v", state.SessionHubs, state.PendingRetirements)
	}

	if err := os.Rename(old, filepath.Join(root, "blocker")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, old); err != nil {
		t.Fatal(err)
	}
	// The session loses its last note before the retry: neither hub may stay.
	if deletedToo {
		deletedAt := "2026-01-02T10:00:00Z"
		ms.exportData.Observations[0].DeletedAt = &deletedAt
	}
	r, err = NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil {
		t.Fatal(err)
	}
	wantHubs, wantTracked := []string{"s--resume--2.md"}, map[string]string{"s:resume:2": newPath}
	if deletedToo {
		wantHubs, wantTracked = []string{}, map[string]string{}
	}
	if len(r.Errors) != 0 {
		t.Fatalf("retry: %+v", r)
	}
	if got := sessionHubNames(t, root); !reflect.DeepEqual(got, wantHubs) {
		t.Fatalf("after retry: hubs = %q, want %q", got, wantHubs)
	}
	state = readStateFiles(t, root)
	if !reflect.DeepEqual(state.SessionHubs, wantTracked) || len(state.PendingRetirements) != 0 {
		t.Fatalf("after retry: hubs = %q, pending = %v", state.SessionHubs, state.PendingRetirements)
	}
}

func TestSessionHubRenameRecoversFromFailedWrite(t *testing.T) {
	dir, root := newReconcileVault(t)
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{
		makeObs(1, "s:resume:2", "demo", "manual", "live", "", "2026-01-01T10:00:00Z"),
	}}}
	seedColonHubs(t, ms, dir, root)
	blocked := filepath.Join(root, "_sessions", "s--resume--2.md")
	if err := os.Mkdir(blocked, 0755); err != nil {
		t.Fatal(err)
	}

	r, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 1 || !strings.Contains(r.Errors[0].Error(), "write session hub") || r.Deleted != 0 || r.HubsCreated != 0 {
		t.Fatalf("failed write must be reported: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(root, "_sessions", "s:resume:2.md")); err != nil {
		t.Fatalf("a failed write must keep the old hub: %v", err)
	}
	if got := readStateFiles(t, root).SessionHubs["s:resume:2"]; got != filepath.Join("_sessions", "s:resume:2.md") {
		t.Fatalf("old hub no longer tracked: %q", got)
	}

	if err := os.Rename(blocked, filepath.Join(root, "blocker")); err != nil {
		t.Fatal(err)
	}
	r, err = NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 0 || r.Deleted != 1 || r.HubsCreated != 1 {
		t.Fatalf("recovery: %+v", r)
	}
	if got := sessionHubNames(t, root); !reflect.DeepEqual(got, []string{"s--resume--2.md"}) {
		t.Fatalf("after recovery: hubs = %q", got)
	}
}

// The sync state is a file in the user's vault: a hub entry that points anywhere
// but the session's own old hub must never cause a removal.
func TestSessionHubRenameRemovesOnlyTheSessionsOldHub(t *testing.T) {
	dir, root := newReconcileVault(t)
	ms := &mockStore{exportData: &store.ExportData{Observations: []store.Observation{
		makeObs(1, "s:resume:2", "demo", "manual", "live", "", "2026-01-01T10:00:00Z"),
		makeObs(2, "plain", "demo", "manual", "other", "", "2026-01-01T10:00:00Z"),
	}}}
	if _, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export(); err != nil {
		t.Fatal(err)
	}
	state := readStateFiles(t, root)
	note := state.Files[1]
	state.SessionHubs["s:resume:2"] = note
	state.SessionHubs["plain"] = note
	if err := WriteState(filepath.Join(root, ".engram-sync-state.json"), state); err != nil {
		t.Fatal(err)
	}

	r, err := NewExporter(ms, ExportConfig{VaultPath: dir}).Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) != 0 || r.Deleted != 0 || r.HubsCreated != 2 {
		t.Fatalf("export: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(root, note)); err != nil {
		t.Fatalf("a live note was removed: %v", err)
	}
	if got, want := readStateFiles(t, root).SessionHubs, map[string]string{
		"s:resume:2": filepath.Join("_sessions", "s--resume--2.md"),
		"plain":      filepath.Join("_sessions", "plain.md"),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tracked = %q, want %q", got, want)
	}
}
