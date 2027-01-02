package cloudserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

type pilotMutationTestStore struct {
	*fakeMutationStore
	mode cloudstore.PublicationMode
	err  error
}

func (s *pilotMutationTestStore) PilotPublicationMode(context.Context) (cloudstore.PublicationMode, error) {
	return s.mode, s.err
}

type pilotChunkTestStore struct {
	*fakeStore
	mode cloudstore.PublicationMode
}

func (s *pilotChunkTestStore) PilotPublicationMode(context.Context) (cloudstore.PublicationMode, error) {
	return s.mode, nil
}

func TestApprovalPilotGuardsBothSyncWrites(t *testing.T) {
	const other = "other-project"
	for _, tc := range []struct {
		name    string
		enabled bool
		mixed   bool
		mode    cloudstore.PublicationMode
		err     error
		want    int
	}{
		{"disabled", false, false, cloudstore.PublicationApproval, nil, http.StatusOK},
		{"approval", true, false, cloudstore.PublicationApproval, nil, http.StatusForbidden},
		{"mixed batch", true, true, cloudstore.PublicationApproval, nil, http.StatusForbidden},
		{"direct", true, false, cloudstore.PublicationDirect, nil, http.StatusOK},
		{"policy unavailable", true, false, "", errors.New("policy read failed"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := &pilotMutationTestStore{fakeMutationStore: newFakeMutationStore(), mode: tc.mode, err: tc.err}
			auth := multiProjectAuth{token: "secret", projects: []string{cloudstore.ApprovalPilotProject, other}}
			server := New(ms, auth, 0, WithApprovalPilot(tc.enabled))
			entries := makeMutationEntries(1, cloudstore.ApprovalPilotProject)
			if tc.mixed {
				entries = append(makeMutationEntries(1, other), entries...)
			}
			req := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", marshalPushRequest(t, entries))
			req.Header.Set("Authorization", "Bearer secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want || (tc.want == http.StatusForbidden && !strings.Contains(rec.Body.String(), "approval_required")) {
				t.Fatalf("mutation push: got %d %s, want %d", rec.Code, rec.Body, tc.want)
			}
		})
	}
	store := &pilotChunkTestStore{fakeStore: &fakeStore{}, mode: cloudstore.PublicationApproval}
	server := New(store, fakeAuth{}, 0, WithApprovalPilot(true))
	for _, tc := range []struct {
		project string
		mode    cloudstore.PublicationMode
		want    int
	}{
		{cloudstore.ApprovalPilotProject, cloudstore.PublicationApproval, http.StatusForbidden},
		{other, cloudstore.PublicationApproval, http.StatusOK},
		{cloudstore.ApprovalPilotProject, cloudstore.PublicationDirect, http.StatusOK},
	} {
		store.mode = tc.mode
		req := httptest.NewRequest(http.MethodPost, "/sync/push", strings.NewReader(
			`{"data":{"sessions":[{"id":"pilot-test","directory":"/pilot"}]},"project":"`+tc.project+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("chunk push for %s: got %d %s, want %d", tc.project, rec.Code, rec.Body, tc.want)
		}
	}
}

func TestApprovalPilotRoutesRejectCrossOriginPosts(t *testing.T) {
	server := New(&fakeStore{}, fakeAuth{}, 0, WithApprovalPilot(true))
	for _, route := range []string{dashboard.ApprovalPilotPath, dashboard.ApprovalPilotPath + "/1/approve", dashboard.PublicationSettingsPath} {
		req := httptest.NewRequest(http.MethodPost, route, nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-origin %s: got %d", route, rec.Code)
		}
	}
}
