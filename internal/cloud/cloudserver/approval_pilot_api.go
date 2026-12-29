package cloudserver

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func (s *CloudServer) pilotReviewAPI(w http.ResponseWriter, r *http.Request) (approvalPilotStore, int64, bool) {
	w.Header().Set("Cache-Control", "no-store")
	principal, _ := PrincipalFromContext(r.Context())
	reviewer, allowed := s.pilotPrincipalAccess(r.Context(), principal)
	if !allowed || !isManagedAdminPrincipal(principal) {
		pilotReviewError(w, http.StatusForbidden, "project_review_forbidden")
		return nil, 0, false
	}
	store, ok := s.store.(approvalPilotStore)
	if !ok {
		pilotReviewError(w, http.StatusServiceUnavailable, "project_review_unavailable")
	}
	return store, reviewer, ok
}

func (s *CloudServer) handlePilotListProposalsAPI(w http.ResponseWriter, r *http.Request) {
	store, reviewer, ok := s.pilotReviewAPI(w, r)
	if !ok {
		return
	}
	rows, err := store.ListPilotProposals(r.Context(), reviewer, true)
	if err != nil {
		log.Printf("list pilot proposals: %v", err)
		pilotReviewError(w, http.StatusInternalServerError, "project_review_unavailable")
		return
	}
	type proposal struct {
		ID         int64  `json:"id"`
		Author     string `json:"author"`
		Title      string `json:"title"`
		Content    string `json:"content"`
		CanApprove bool   `json:"can_approve"`
	}
	pending := make([]proposal, 0)
	for _, row := range rows {
		if row.ChunkID == "" {
			pending = append(pending, proposal{ID: row.ID, Author: row.Author, Title: row.Title, Content: row.Body, CanApprove: row.CanApprove})
		}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"proposals": pending})
}

func (s *CloudServer) handlePilotApproveAPI(w http.ResponseWriter, r *http.Request) {
	store, reviewer, ok := s.pilotReviewAPI(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		pilotReviewError(w, http.StatusBadRequest, "invalid_proposal_id")
		return
	}
	switch err := approvePilotProposal(r.Context(), store, id, reviewer); {
	case errors.Is(err, cloudstore.ErrPilotProposalNotFound):
		pilotReviewError(w, http.StatusNotFound, "proposal_not_found")
	case errors.Is(err, cloudstore.ErrPilotSelfApproval):
		pilotReviewError(w, http.StatusForbidden, "proposal_self_approval_forbidden")
	case errors.Is(err, cloudstore.ErrPilotPublicationPaused):
		pilotReviewError(w, http.StatusConflict, "sync_paused")
	case err != nil:
		log.Printf("approve pilot proposal: %v", err)
		pilotReviewError(w, http.StatusInternalServerError, "project_review_unavailable")
	default:
		jsonResponse(w, http.StatusOK, map[string]any{"id": id, "status": "published"})
	}
}

func pilotReviewError(w http.ResponseWriter, status int, code string) {
	jsonResponse(w, status, map[string]string{"error": code})
}
