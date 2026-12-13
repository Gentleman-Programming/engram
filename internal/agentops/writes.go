package agentops

import (
	"errors"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

var ErrEmptyUpdate = errors.New("at least one field is required")

// UpdateObservation distinguishes an omitted field from an explicit empty value.
// Ownership validation and mutation stay together in the store.
func UpdateObservation(s *store.Store, id int64, expected string, p store.UpdateObservationParams) (*store.Observation, error) {
	if p == (store.UpdateObservationParams{}) {
		return nil, ErrEmptyUpdate
	}
	return s.UpdateObservationForProject(id, expected, p)
}

type SaveOptions struct {
	CapturePrompt *bool
	CurrentPrompt string
	Capture       func(*store.Store, *bool, store.AddPromptParams) error
	// Review requests readback and conflict detection after a new commit.
	Review        *store.CandidateOptions
	WriteDuration *time.Duration
}

// SaveResult separates a committed write from best-effort follow-up work.
type SaveResult struct {
	store.AddObservationResult
	Observation    *store.Observation
	PromptError    error
	Candidates     []store.Candidate
	CandidateError error
}

// SaveObservation runs follow-up work only for the first committed write.
// A replay returns the original receipt without generating new prompts or judgments.
func SaveObservation(s *store.Store, p store.AddObservationParams, opts SaveOptions) (SaveResult, error) {
	var start time.Time
	if opts.WriteDuration != nil {
		start = time.Now()
	}
	receipt, err := s.AddObservationWithResult(p)
	if opts.WriteDuration != nil {
		*opts.WriteDuration = time.Since(start)
	}
	if err != nil {
		return SaveResult{}, err
	}
	result := SaveResult{AddObservationResult: receipt}
	if receipt.Replayed {
		return result, nil
	}

	if opts.Review != nil {
		// The receipt remains authoritative when readback is unavailable.
		if obs, readErr := s.GetObservation(receipt.ID); readErr == nil {
			result.Observation = obs
		}
	}
	capture := opts.Capture
	if capture == nil {
		capture = (*store.Store).CapturePromptForSave
	}
	result.PromptError = capture(s, opts.CapturePrompt, store.AddPromptParams{
		SessionID: p.SessionID, Project: p.Project, ProjectProvenance: p.ProjectProvenance, Content: opts.CurrentPrompt,
	})
	if opts.Review != nil {
		review := *opts.Review
		review.Project = p.Project
		review.Scope = p.Scope
		review.RequireSaveRelevance = true
		result.Candidates, result.CandidateError = s.FindCandidates(receipt.ID, review)
	}
	return result, nil
}
