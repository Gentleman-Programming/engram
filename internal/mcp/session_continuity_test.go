package mcp

import (
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/hostbind"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestSessionContinuityAcrossResumeAndDelayedClose(t *testing.T) {
	s, dataDir, directory := hostBindingFixture(t)
	const root = "uuid-first"
	const peer = "uuid-second"

	if err := hostbind.Publish(dataDir, os.Getpid(), root); err != nil {
		t.Fatal(err)
	}
	if result := saveTitledWithoutSessionID(t, s, "engram", "continuity-before-resume"); result.IsError {
		t.Fatalf("save before resume failed: %q", callResultText(t, result))
	}
	if err := s.EndSession(root, "first root ended"); err != nil {
		t.Fatal(err)
	}
	rootAfterEnd, err := s.GetSession(root)
	if err != nil {
		t.Fatal(err)
	}
	continuation, err := s.ResumeSessionWithOwnershipMode(root, "engram", directory, store.SessionOwnershipProjectOwned)
	if err != nil {
		t.Fatalf("resume root: %v", err)
	}

	if _, err := s.EndRuntimeSessionIfCurrent(root, "engram", directory, store.SessionOwnershipProjectOwned, "delayed close", root); !errors.Is(err, store.ErrRuntimeSessionEffectiveIDMismatch) {
		t.Fatalf("delayed close error = %v, want ErrRuntimeSessionEffectiveIDMismatch", err)
	}
	rootAfterClose, err := s.GetSession(root)
	if err != nil {
		t.Fatal(err)
	}
	continued, err := s.GetSession(continuation)
	if err != nil {
		t.Fatal(err)
	}
	peerAfterClose, err := s.GetSession(peer)
	if err != nil {
		t.Fatal(err)
	}
	if rootAfterClose.EndedAt == nil || rootAfterEnd.EndedAt == nil || *rootAfterClose.EndedAt != *rootAfterEnd.EndedAt || rootAfterClose.Summary == nil || rootAfterEnd.Summary == nil || *rootAfterClose.Summary != *rootAfterEnd.Summary || continued.EndedAt != nil || peerAfterClose.EndedAt != nil {
		t.Fatalf("delayed close changed session history or liveness: root after end=%+v root after stale close=%+v continuation=%+v peer=%+v", rootAfterEnd, rootAfterClose, continued, peerAfterClose)
	}

	if result := saveTitledWithoutSessionID(t, s, "engram", "continuity-after-resume"); result.IsError {
		t.Fatalf("save after resume failed: %q", callResultText(t, result))
	}
	observations, err := s.RecentObservations("engram", "project", 10)
	if err != nil {
		t.Fatal(err)
	}
	wantSessions := map[string]string{
		"continuity-before-resume": root,
		"continuity-after-resume":  continuation,
	}
	if len(observations) != len(wantSessions) {
		t.Fatalf("observations = %d, want %d", len(observations), len(wantSessions))
	}
	for _, observation := range observations {
		want, ok := wantSessions[observation.Title]
		if !ok || observation.SessionID != want {
			t.Errorf("observation %q attributed to %q, want %q", observation.Title, observation.SessionID, want)
		}
		delete(wantSessions, observation.Title)
	}
	if len(wantSessions) != 0 {
		t.Errorf("missing observations: %v", wantSessions)
	}

	if err := s.EndSession(continuation, "verified continuation ended"); err != nil {
		t.Fatal(err)
	}
	activeBefore, err := s.ActiveRuntimeSessions("engram", directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(activeBefore) != 1 || activeBefore[0] != peer {
		t.Fatalf("active sessions after ending continuation = %v, want only peer %q", activeBefore, peer)
	}
	statsBefore, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if result := saveWithoutSessionID(t, s, "engram"); !result.IsError {
		t.Fatalf("stale host binding unexpectedly succeeded: %q", callResultText(t, result))
	}
	if got := observationSessions(t, s, "engram"); len(got) != 2 {
		t.Fatalf("rejected stale binding wrote an observation: %v", got)
	}
	statsAfter, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	activeAfter, err := s.ActiveRuntimeSessions("engram", directory)
	if err != nil {
		t.Fatal(err)
	}
	if statsAfter.TotalObservations != statsBefore.TotalObservations || statsAfter.TotalSessions != statsBefore.TotalSessions || !reflect.DeepEqual(activeAfter, activeBefore) {
		t.Fatalf("rejected stale binding changed persisted totals or active sessions: observations %d -> %d, sessions %d -> %d, active %v -> %v", statsBefore.TotalObservations, statsAfter.TotalObservations, statsBefore.TotalSessions, statsAfter.TotalSessions, activeBefore, activeAfter)
	}
}
