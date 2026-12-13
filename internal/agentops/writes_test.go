package agentops

import (
	"errors"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func newWriteStore(t *testing.T) *store.Store {
	t.Helper()
	cfg, err := store.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateSession("session", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSaveFollowUpsOnlyOnce(t *testing.T) {
	s := newWriteStore(t)
	p := store.AddObservationParams{
		SessionID: "session", Project: "alpha", Type: "architecture",
		Title: "We use sessions for auth middleware", Content: "Session-based auth in the middleware layer keeps things simple"}
	prior, err := SaveObservation(s, p, SaveOptions{})
	if err != nil || prior.Observation != nil || prior.Candidates != nil {
		t.Fatalf("plain save: %+v %v", prior, err)
	}
	p.OperationID = "save-replay"
	p.Title = "Switched from sessions to JWT for auth"
	p.Content = "Replacing session auth with JWT tokens improves scalability"
	calls := 0
	captureErr := errors.New("capture unavailable")
	var elapsed time.Duration
	opts := SaveOptions{
		CurrentPrompt: "question",
		Review:        &store.CandidateOptions{},
		WriteDuration: &elapsed,
		Capture: func(_ *store.Store, _ *bool, prompt store.AddPromptParams) error {
			calls++
			if prompt.SessionID != p.SessionID || prompt.Project != p.Project || prompt.Content != "question" {
				t.Errorf("wrong prompt: %+v", prompt)
			}
			return captureErr
		},
	}
	saved, err := SaveObservation(s, p, opts)
	if err != nil || saved.Replayed || saved.Observation == nil || !errors.Is(saved.PromptError, captureErr) {
		t.Fatalf("committed save: %+v %v", saved, err)
	}
	if saved.CandidateError != nil || len(saved.Candidates) != 1 || saved.Candidates[0].ID != prior.ID {
		t.Fatalf("reviewed save: %+v %v", saved, err)
	}
	replay, err := SaveObservation(s, p, opts)
	if err != nil || !replay.Replayed || replay.ID != saved.ID || replay.Observation != nil || replay.Candidates != nil || replay.PromptError != nil || calls != 1 {
		t.Fatalf("replay: %+v %v, captures=%d", replay, err, calls)
	}
	p.Content = "changed"
	if _, err := SaveObservation(s, p, opts); !errors.Is(err, store.ErrObservationOperationConflict) || calls != 1 {
		t.Fatalf("mismatched replay: %v, captures=%d", err, calls)
	}
}

func TestUpdateEmptyFields(t *testing.T) {
	s := newWriteStore(t)
	id, err := s.AddObservation(store.AddObservationParams{SessionID: "session", Project: "alpha", Title: "initial", Content: "content", Type: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateObservation(s, id, "alpha", store.UpdateObservationParams{}); !errors.Is(err, ErrEmptyUpdate) {
		t.Fatal(err)
	}
	empty := ""
	if _, err := UpdateObservation(s, id, "alpha", store.UpdateObservationParams{Title: &empty}); !errors.Is(err, store.ErrObservationTitleRequired) {
		t.Fatal(err)
	}
}
