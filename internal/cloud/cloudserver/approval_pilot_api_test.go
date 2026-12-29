package cloudserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type reviewProjectAuthorizer struct{ allowed bool }

func (p reviewProjectAuthorizer) AuthorizeProjectForPrincipal(_ context.Context, _ cloudauth.Principal, project string) error {
	if !p.allowed || project != cloudstore.ApprovalPilotProject {
		return errors.New("project not granted")
	}
	return nil
}

func (reviewProjectAuthorizer) EnrolledProjectsForPrincipal(context.Context, cloudauth.Principal) ([]string, error) {
	return nil, nil
}

type reviewTestStore struct {
	*fakeStore
	approvalPilotStore
	wrote     bool
	paused    bool
	listed    bool
	reviewErr error
}

func (s *reviewTestStore) ListPilotProposals(_ context.Context, _ int64, _ bool) ([]cloudstore.PilotProposal, error) {
	s.listed = true
	return []cloudstore.PilotProposal{
		{ID: 8, Title: "pending fixture", CanApprove: true},
		{ID: 9, Title: "published fixture", ChunkID: "abcd"},
	}, nil
}

func (s *reviewTestStore) IsProjectSyncEnabled(string) (bool, error) { return !s.paused, nil }

func (s *reviewTestStore) ApprovePilotProposal(_ context.Context, id, reviewer int64) error {
	s.wrote = id == 8 && reviewer == 1
	return s.reviewErr
}

func TestPilotReviewAPIPermissionsAndState(t *testing.T) {
	tests := []struct {
		name, id string
		role     cloudauth.Role
		granted  bool
		paused   bool
		err      error
		status   int
		wantCall bool
	}{
		{"member", "8", cloudauth.RoleMember, true, false, nil, http.StatusForbidden, false},
		{"admin without grant", "8", cloudauth.RoleAdmin, false, false, nil, http.StatusForbidden, false},
		{"bad id", "invalid", cloudauth.RoleAdmin, true, false, nil, http.StatusBadRequest, false},
		{"paused", "8", cloudauth.RoleAdmin, true, true, nil, http.StatusConflict, false},
		{"missing", "8", cloudauth.RoleAdmin, true, false, cloudstore.ErrPilotProposalNotFound, http.StatusNotFound, true},
		{"own proposal", "8", cloudauth.RoleAdmin, true, false, cloudstore.ErrPilotSelfApproval, http.StatusForbidden, true},
		{"published", "8", cloudauth.RoleAdmin, true, false, nil, http.StatusOK, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &reviewTestStore{fakeStore: &fakeStore{}, paused: tt.paused, reviewErr: tt.err}
			s := &CloudServer{store: store, principalProject: reviewProjectAuthorizer{allowed: tt.granted}}
			p := cloudauth.Principal{ID: "1", Kind: cloudauth.PrincipalKindHuman, Source: cloudauth.PrincipalSourceManagedToken, Role: tt.role, Enabled: true}
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req.SetPathValue("id", tt.id)
			req = req.WithContext(WithPrincipal(req.Context(), p))
			rec := httptest.NewRecorder()
			s.handlePilotApproveAPI(rec, req)
			if rec.Code != tt.status || store.wrote != tt.wantCall {
				t.Fatalf("approve HTTP=%d called=%t, want HTTP=%d called=%t", rec.Code, store.wrote, tt.status, tt.wantCall)
			}
		})
	}
}

func TestPilotReviewAPIListsOnlyPendingForAdmin(t *testing.T) {
	store := &reviewTestStore{fakeStore: &fakeStore{}}
	s := &CloudServer{store: store, principalProject: reviewProjectAuthorizer{allowed: true}}
	for _, role := range []cloudauth.Role{cloudauth.RoleMember, cloudauth.RoleAdmin} {
		p := cloudauth.Principal{ID: "1", Kind: cloudauth.PrincipalKindHuman, Source: cloudauth.PrincipalSourceManagedToken, Role: role, Enabled: true}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		s.handlePilotListProposalsAPI(rec, req.WithContext(WithPrincipal(req.Context(), p)))
		if role == cloudauth.RoleMember {
			if rec.Code != http.StatusForbidden || store.listed {
				t.Fatal("member reached proposal listing storage")
			}
		} else if rec.Code != http.StatusOK || !store.listed || !strings.Contains(rec.Body.String(), "pending fixture") ||
			strings.Contains(rec.Body.String(), "published fixture") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected list response: %d %s", rec.Code, rec.Body.String())
		}
	}
}
