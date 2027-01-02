package cloudserver

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

func (s *CloudServer) handleDashboardProvisional(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireManagedAdmin(w, r)
	if !ok {
		return
	}
	id := r.PathValue("principalID")
	if actor.Source != cloudauth.PrincipalSourceManagedWeb || actor.ID == id {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	store, ok := s.adminStore(w)
	if !ok {
		return
	}
	issuer, ok := store.(interface {
		SetDashboardTemporaryPassword(context.Context, string, string, bool, cloudstore.AuthAuditEvent) error
	})
	const failed = "could not issue temporary password"
	if !ok {
		http.Error(w, failed, http.StatusInternalServerError)
		return
	}
	user, found, err := findManagedUserByPrincipalID(r.Context(), store, id)
	if err != nil {
		http.Error(w, failed, http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "managed user not found", http.StatusNotFound)
		return
	}
	if !user.Enabled {
		http.Error(w, "enable this user before issuing a temporary password", http.StatusConflict)
		return
	}
	password := rand.Text()
	verifier, err := cloudauth.HashPassword(password)
	if err == nil {
		audit := adminAuditEvent(actor, "recovery.issue", user.PrincipalID, "", map[string]any{"ip": webIP(r).String()})
		err = issuer.SetDashboardTemporaryPassword(r.Context(), user.PrincipalID, verifier, false, audit)
	}
	if errors.Is(err, cloudstore.ErrDashboardCredentials) {
		http.Error(w, failed, http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, failed, http.StatusInternalServerError)
		return
	}
	renderDashboardAdminComponent(w, r, s.dashboardAdminLayout(r, "Temporary Password", dashboard.ProvisionalAccessPage(user, password)))
}
