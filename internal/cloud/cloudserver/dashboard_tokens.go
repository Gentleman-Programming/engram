package cloudserver

import (
	"net/http"
	"slices"
	"strings"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
)

// These routes are mounted only behind managed web session validation.
func (s *CloudServer) handleDashboardTokens(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	store, ok := s.adminStore(w)
	if !ok {
		return
	}
	tokens, err := store.ListPrincipalTokens(r.Context(), actor.ID)
	if err != nil {
		http.Error(w, "cannot list device tokens", http.StatusInternalServerError)
		return
	}
	for i := range tokens {
		tokens[i] = sanitizeTokenForDisplay(tokens[i])
	}
	renderDashboardAdminComponent(w, r, dashboard.Layout("Device tokens", actor.DisplayName, "tokens", actor.Role == cloudauth.RoleAdmin, s.version, dashboard.DeviceTokens(tokens)))
}

func (s *CloudServer) handleDashboardCreateToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	store, ok := s.adminStore(w)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if name == "" {
		http.Error(w, "device name is required", http.StatusBadRequest)
		return
	}
	if s.managedHasher == nil {
		http.Error(w, "device tokens unavailable", http.StatusServiceUnavailable)
		return
	}
	token, err := cloudauth.GenerateManagedToken("live")
	if err != nil {
		http.Error(w, "cannot generate device token", http.StatusInternalServerError)
		return
	}
	hash, err := s.managedHasher.Hash(token.Raw)
	if err != nil {
		http.Error(w, "cannot hash device token", http.StatusInternalServerError)
		return
	}
	_, err = store.CreatePrincipalTokenWithAudit(r.Context(), cloudstore.CreatePrincipalTokenParams{
		PrincipalID: actor.ID, CreatedByPrincipalID: actor.ID, Name: name, TokenPrefix: token.Prefix, TokenHash: hash,
	}, adminAuditEvent(actor, authAuditActionTokenCreate, actor.ID, "", nil))
	if err != nil {
		http.Error(w, "cannot create device token", http.StatusInternalServerError)
		return
	}
	renderDashboardAdminComponent(w, r, dashboard.Layout("Device token created", actor.DisplayName, "tokens", actor.Role == cloudauth.RoleAdmin, s.version, dashboard.DeviceTokenCreated(name, token.Raw)))
}

func (s *CloudServer) handleDashboardRevokeToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	store, ok := s.adminStore(w)
	if !ok {
		return
	}
	id := r.PathValue("tokenID")
	// Token IDs and ownership are immutable. Never use a posted principal or
	// allow the administrative revoke operation to target an arbitrary ID.
	tokens, err := store.ListPrincipalTokens(r.Context(), actor.ID)
	if err != nil {
		http.Error(w, "cannot list device tokens", http.StatusInternalServerError)
		return
	}
	if !slices.ContainsFunc(tokens, func(t cloudstore.PrincipalToken) bool {
		return t.ID == id && t.PrincipalID == actor.ID && t.RevokedAt == nil
	}) {
		http.NotFound(w, r)
		return
	}
	if err := store.RevokePrincipalToken(r.Context(), id, actor.ID, ""); err != nil {
		http.Error(w, "cannot revoke device token", http.StatusInternalServerError)
		return
	}
	if err := s.recordAdminAudit(r.Context(), store, actor, authAuditActionTokenRevoke, actor.ID, "", map[string]any{"id": id}); err != nil {
		http.Error(w, "cannot record revocation audit", http.StatusInternalServerError)
		return
	}
	redirectDashboardAdmin(w, r, "/dashboard/tokens")
}
