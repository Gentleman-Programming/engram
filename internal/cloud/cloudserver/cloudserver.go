package cloudserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/chunkcodec"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/constants"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
	engramproject "github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
)

type Option func(*CloudServer)

type ChunkStore interface {
	ReadManifest(ctx context.Context, project string) (*engramsync.Manifest, error)
	WriteChunk(ctx context.Context, project, chunkID, createdBy, clientCreatedAt string, payload []byte) error
	ReadChunk(ctx context.Context, project, chunkID string) ([]byte, error)
	KnownSessionIDs(ctx context.Context, project string) (map[string]struct{}, error)
}

type Authenticator interface {
	Authorize(r *http.Request) error
}

type principalResolver interface {
	ResolveBearerToken(ctx context.Context, token string) (cloudauth.Principal, error)
}

type ProjectAuthorizer interface {
	AuthorizeProject(project string) error
}

type PrincipalProjectAuthorizer interface {
	AuthorizeProjectForPrincipal(ctx context.Context, principal cloudauth.Principal, project string) error
	EnrolledProjectsForPrincipal(ctx context.Context, principal cloudauth.Principal) ([]string, error)
}

type principalContextKey struct{}
type syncAuditPeerKey struct{}

func WithPrincipal(ctx context.Context, principal cloudauth.Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

func PrincipalFromContext(ctx context.Context) (cloudauth.Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(cloudauth.Principal)
	return principal, ok
}

type dashboardSessionCodec interface {
	MintDashboardSession(bearerToken string) (string, error)
	ParseDashboardSession(sessionToken string) (string, error)
}

type staticStatusProvider struct{ status dashboard.SyncStatus }

func (s staticStatusProvider) Status() dashboard.SyncStatus { return s.status }

type CloudServer struct {
	store               ChunkStore
	auth                Authenticator
	principalAuth       principalResolver
	projectAuth         ProjectAuthorizer
	principalProject    PrincipalProjectAuthorizer
	principalState      principalStateStore
	adminIdentity       AdminIdentityStore
	managedHasher       *cloudauth.ManagedTokenHasher
	dashboardScope      func(context.Context, []string) (dashboard.DashboardStore, error)
	dashboardSessionKey []byte
	managed             *managedDashboard
	dashboardAdmin      string
	port                int
	host                string
	maxPushBodyBytes    int64
	mux                 *http.ServeMux
	syncStatus          dashboard.SyncStatusProvider
	// version is the optional running build identifier surfaced in the
	// dashboard chrome (Layout footer + LoginPage). An empty identifier is
	// displayed as "version unknown" on both surfaces.
	version string
}

const defaultHost = "127.0.0.1"
const defaultMaxPushBodyBytes int64 = 8 * 1024 * 1024
const maxDashboardLoginBodyBytes int64 = 16 * 1024
const dashboardSessionCookieName = "engram_dashboard_token"

var ErrDashboardSessionCodecRequired = errors.New("dashboard session codec is required for dashboard auth")

// Request-auth audit vocabulary (engram#1134): every rejected sync/admin
// request authentication is audited best-effort into cloud_auth_audit_log via
// the same AdminIdentityStore sink the dashboard login/bootstrap flows use.
const (
	authAuditActionRequestAuth            = "sync.auth"
	authAuditActionProjectAuthorize       = "sync.authorize"
	authAuditActorSourceRequest           = "request"
	authAuditReasonMissingHeader          = "missing_header"
	authAuditReasonMalformedBearer        = "malformed_bearer"
	authAuditReasonUnknownToken           = "unknown_token"
	authAuditReasonTokenRevoked           = "token_revoked"
	authAuditReasonPrincipalDisabled      = "principal_disabled"
	authAuditReasonTokenPrincipalMismatch = "token_principal_mismatch"
	authAuditReasonPepperMissing          = "pepper_missing"
	authAuditReasonResolverError          = "resolver_error"
	authAuditReasonAuthorizeError         = "authorize_error"
	authAuditReasonProjectForbidden       = "project_forbidden"
)

// requestAuthAuditInsertTimeout bounds the best-effort insert after a rejected
// request auth: the rejection is already decided, so a stalled audit insert
// may delay the response only within this fixed budget, never indefinitely.
const requestAuthAuditInsertTimeout = 3 * time.Second

// Bearer-extraction failure sentinels. bearerTokenFromRequest's error text is
// part of the established 401 response body; the sentinels keep audit reason
// classification independent from those byte-sensitive messages.
var (
	errMissingAuthorizationHeader = errors.New("missing authorization header")
	errAuthorizationNotBearer     = errors.New("authorization must use Bearer token")
)

func WithSyncStatusProvider(provider dashboard.SyncStatusProvider) Option {
	return func(s *CloudServer) {
		s.syncStatus = provider
	}
}

func WithHost(host string) Option {
	return func(s *CloudServer) {
		s.host = strings.TrimSpace(host)
	}
}

func WithProjectAuthorizer(authorizer ProjectAuthorizer) Option {
	return func(s *CloudServer) {
		s.projectAuth = authorizer
	}
}

func WithPrincipalProjectAuthorizer(authorizer PrincipalProjectAuthorizer) Option {
	return func(s *CloudServer) {
		s.principalProject = authorizer
	}
}

func WithAdminIdentityStore(store AdminIdentityStore) Option {
	return func(s *CloudServer) {
		s.adminIdentity = store
		if state, ok := store.(principalStateStore); ok {
			s.principalState = state
		}
	}
}

func WithManagedTokenHasher(hasher *cloudauth.ManagedTokenHasher) Option {
	return func(s *CloudServer) {
		s.managedHasher = hasher
	}
}

func WithDashboardAdminToken(adminToken string) Option {
	return func(s *CloudServer) {
		s.dashboardAdmin = strings.TrimSpace(adminToken)
	}
}

func WithMaxPushBodyBytes(limit int64) Option {
	return func(s *CloudServer) {
		if limit > 0 {
			s.maxPushBodyBytes = limit
		}
	}
}

// WithVersion sets the build identifier (e.g. ldflags-injected semver) that
// the dashboard chrome surfaces in the Layout footer and the LoginPage so
// operators can confirm the running build from the browser alone. The stored
// value is already display-ready, because MountConfig.Version is rendered
// verbatim: a semver build carries exactly one leading "v" whichever shape
// reached us ("v1.20.3" and "1.20.3" both display as "v1.20.3"), while a
// non-semver build identifier such as "dev" is preserved as-is so a local
// build is never mislabelled "vdev". Empty and whitespace-only values stay
// empty; the chrome presents those builds as "version unknown".
func WithVersion(version string) Option {
	return func(s *CloudServer) {
		s.version = displayVersion(version)
	}
}

// displayVersion maps a raw build identifier onto its dashboard display form.
func displayVersion(version string) string {
	trimmed := strings.TrimSpace(version)
	if semver.IsValid(trimmed) {
		return trimmed
	}
	if semver.IsValid("v" + trimmed) {
		return "v" + trimmed
	}
	return trimmed
}

func New(store ChunkStore, authSvc Authenticator, port int, opts ...Option) *CloudServer {
	s := &CloudServer{
		store:            store,
		auth:             authSvc,
		port:             port,
		host:             defaultHost,
		maxPushBodyBytes: defaultMaxPushBodyBytes,
		syncStatus: staticStatusProvider{status: dashboard.SyncStatus{
			Phase:         "degraded",
			ReasonCode:    constants.ReasonTransportFailed,
			ReasonMessage: "sync status provider is unavailable",
		}},
	}
	if keys, ok := authSvc.(interface{ DashboardPrincipalSessionKey() []byte }); ok {
		s.dashboardSessionKey = keys.DashboardPrincipalSessionKey()
	}
	if resolver, ok := authSvc.(principalResolver); ok {
		s.principalAuth = resolver
	}
	if projectAuthorizer, ok := authSvc.(ProjectAuthorizer); ok {
		s.projectAuth = projectAuthorizer
	}
	if principalState, ok := store.(principalStateStore); ok {
		s.principalState = principalState
	}
	for _, opt := range opts {
		opt(s)
	}
	s.routes()
	return s
}

func (s *CloudServer) Start(startup *StartupListener) error {
	addr := cloudListenAddress(s.host, s.port)
	if startup.addr != addr {
		return fmt.Errorf("cloud server address %s differs from startup listener %s (bound to %s)", addr, startup.addr, startup.Addr())
	}
	if err := startup.publish(s.Handler()); err != nil {
		return err
	}
	log.Printf("[engram-cloud] listening on %s", addr)
	ctx := startup.InitializationContext()
	<-ctx.Done()
	return context.Cause(ctx)
}

func (s *CloudServer) Handler() http.Handler {
	if s.mux == nil {
		s.routes()
	}
	if s.managed != nil {
		return s.managed.protect(s.mux)
	}
	return s.mux
}

func (s *CloudServer) pushBodyLimit() int64 {
	if s.maxPushBodyBytes > 0 {
		return s.maxPushBodyBytes
	}
	return defaultMaxPushBodyBytes
}

func (s *CloudServer) routes() {
	s.mux = http.NewServeMux()
	if s.managed != nil && (s.managed.login == nil || s.managed.sessions == nil || s.principalAuth == nil || s.principalProject == nil) {
		s.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "managed authentication unavailable", http.StatusServiceUnavailable)
		})
		return
	}
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard/", http.StatusFound)
	})
	s.mux.HandleFunc("GET /health", s.handleHealth)
	var dashboardStore dashboard.DashboardStore
	if store, ok := s.store.(dashboard.DashboardStore); ok {
		dashboardStore = store
	}
	var managedUsersStore dashboard.ManagedUsersStore
	if s.adminIdentity != nil {
		managedUsersStore = s.adminIdentity
	}
	validateLoginToken := s.validateDashboardLoginToken
	createSessionCookie := func(w http.ResponseWriter, r *http.Request, token string) error {
		sessionToken, err := s.dashboardSessionTokenForRequest(r.Context(), token)
		if err != nil {
			return err
		}
		http.SetCookie(w, &http.Cookie{
			Name:     dashboardSessionCookieName,
			Value:    sessionToken,
			Path:     "/dashboard",
			HttpOnly: true,
			Secure:   dashboardCookieSecure(r),
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int((8 * time.Hour).Seconds()),
		})
		return nil
	}
	if s.auth == nil {
		validateLoginToken = nil
		createSessionCookie = nil
	}
	dashboard.Mount(s.mux, dashboard.MountConfig{
		ManagedAccess:       s.managed != nil,
		RequireSession:      s.authorizeDashboardRequest,
		ValidateLoginToken:  validateLoginToken,
		CreateSessionCookie: createSessionCookie,
		ClearSessionCookie: func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{
				Name:     dashboardSessionCookieName,
				Value:    "",
				Path:     "/dashboard",
				HttpOnly: true,
				Secure:   dashboardCookieSecure(r),
				SameSite: http.SameSiteLaxMode,
				MaxAge:   -1,
			})
		},
		IsAdmin: func(r *http.Request) bool {
			return s.isDashboardAdmin(r)
		},
		CanManageManagedUsers: func(r *http.Request) bool {
			return s.canManageManagedUsers(r)
		},
		GetDisplayName: func(r *http.Request) string {
			return s.dashboardDisplayName(r)
		},
		Store:             dashboardStore,
		StoreForRequest:   s.dashboardStoreForRequest(dashboardStore),
		ManagedUsers:      managedUsersStore,
		MaxLoginBodyBytes: maxDashboardLoginBodyBytes,
		StatusProvider:    s.syncStatus,
		Version:           s.version,
	})
	if s.managed != nil {
		s.managed.mount(s.mux)
		s.mountDashboardGroups()
		for _, path := range []string{auditPath, auditPath + "/export.csv", auditPath + "/export.json"} {
			s.mux.HandleFunc("GET "+path, s.requireDashboardSession(s.handleDashboardAudit))
		}
		s.mux.HandleFunc("GET /dashboard/tokens", s.requireDashboardSession(s.handleDashboardTokens))
		s.mux.HandleFunc("POST /dashboard/tokens", s.requireDashboardSession(s.handleDashboardCreateToken))
		s.mux.HandleFunc("POST /dashboard/tokens/{tokenID}/revoke", s.requireDashboardSession(s.handleDashboardRevokeToken))
		s.mux.HandleFunc("POST /dashboard/admin/users/{principalID}/provisional", s.requireDashboardSession(s.handleDashboardProvisional))
	} else {
		s.mux.HandleFunc("GET /dashboard/bootstrap", s.handleDashboardBootstrapPage)
		s.mux.HandleFunc("POST /dashboard/bootstrap", s.handleDashboardBootstrapSubmit)
	}
	// Dashboard-rendered Managed Users surface (cloud-user-token-management
	// PR4). Registered directly on the mux (like /dashboard/bootstrap above)
	// rather than through dashboard.Mount, because these mutation routes need
	// the admin identity store, managed token hasher, and audit helpers that
	// already live on CloudServer and are proven by admin_handlers.go's JSON
	// /admin/* API — this is the same policy/store/audit path, not a
	// re-decided one.
	s.mux.HandleFunc("GET /dashboard/admin/users/{principalID}", s.requireDashboardSession(s.handleDashboardManagedUserDetail))
	s.mux.HandleFunc("POST /dashboard/admin/users", s.requireDashboardSession(s.handleDashboardCreateManagedUser))
	s.mux.HandleFunc("POST /dashboard/admin/users/{principalID}/enable", s.requireDashboardSession(s.handleDashboardEnableManagedUser))
	s.mux.HandleFunc("POST /dashboard/admin/users/{principalID}/disable", s.requireDashboardSession(s.handleDashboardDisableManagedUser))
	s.mux.HandleFunc("POST /dashboard/admin/users/{principalID}/tokens", s.requireDashboardSession(s.handleDashboardCreateManagedToken))
	s.mux.HandleFunc("POST /dashboard/admin/tokens/{tokenID}/revoke", s.requireDashboardSession(s.handleDashboardRevokeManagedToken))
	s.mux.HandleFunc("POST /dashboard/admin/users/{principalID}/grants", s.requireDashboardSession(s.handleDashboardCreateManagedGrant))
	s.mux.HandleFunc("POST /dashboard/admin/users/{principalID}/grants/{project}/revoke", s.requireDashboardSession(s.handleDashboardRevokeManagedGrant))
	s.mux.HandleFunc("GET /sync/pull", s.withAuth(s.handlePullManifest))
	s.mux.HandleFunc("GET /sync/pull/{chunkID}", s.withAuth(s.handlePullChunk))
	s.mux.HandleFunc("POST /sync/push", s.withAuth(s.handlePushChunk))
	s.mux.HandleFunc("POST /sync/session-authorities", s.withAuth(s.handleRegisterSessionAuthority))
	s.mux.HandleFunc("POST /sync/prompt-pair-claims", s.withAuth(s.handlePromptPairClaim))
	s.mux.HandleFunc("POST /sync/prompt-source-attestations", s.withAuth(s.handlePromptSourceAttestation))
	s.mux.HandleFunc("POST /sync/prompt-source-attestations/verify", s.withAuth(s.handleVerifyPromptSourceAttestation))
	s.mux.HandleFunc("POST /sync/mutations/push", s.withAuth(s.handleMutationPush))
	s.mux.HandleFunc("GET /sync/mutations/pull", s.withAuth(s.handleMutationPull))
	// Device credentials never authorize administration.
	if s.managed != nil {
		return
	}
	s.mux.HandleFunc("GET /admin/users", s.withAuth(s.handleAdminListUsers))
	s.mux.HandleFunc("POST /admin/users", s.withAuth(s.handleAdminCreateUser))
	s.mux.HandleFunc("POST /admin/users/{principalID}/enable", s.withAuth(s.handleAdminEnableUser))
	s.mux.HandleFunc("POST /admin/users/{principalID}/disable", s.withAuth(s.handleAdminDisableUser))
	s.mux.HandleFunc("GET /admin/users/{principalID}/tokens", s.withAuth(s.handleAdminListTokens))
	s.mux.HandleFunc("POST /admin/users/{principalID}/tokens", s.withAuth(s.handleAdminCreateToken))
	s.mux.HandleFunc("POST /admin/tokens/{tokenID}/revoke", s.withAuth(s.handleAdminRevokeToken))
	s.mux.HandleFunc("GET /admin/users/{principalID}/grants", s.withAuth(s.handleAdminListGrants))
	s.mux.HandleFunc("POST /admin/users/{principalID}/grants", s.withAuth(s.handleAdminCreateGrant))
	s.mux.HandleFunc("POST /admin/users/{principalID}/grants/{project}/revoke", s.withAuth(s.handleAdminRevokeGrant))
}

// dashboardStoreForRequest creates a fresh immutable view for managed
// principals. Legacy and local dashboard sessions retain the existing store
// behavior, while missing grant authority or scoped-store support fails closed.
func (s *CloudServer) dashboardStoreForRequest(store dashboard.DashboardStore) func(*http.Request) (dashboard.DashboardStore, error) {
	if store == nil {
		return nil
	}
	return func(r *http.Request) (dashboard.DashboardStore, error) {
		principal, ok := s.dashboardPrincipalFromRequest(r)
		if !ok || (principal.Source != cloudauth.PrincipalSourceManagedToken && principal.Source != cloudauth.PrincipalSourceManagedWeb) {
			return store, nil
		}
		if s.principalProject == nil {
			return nil, errors.New("managed dashboard scope authorizer is not configured")
		}
		projects, err := s.principalProject.EnrolledProjectsForPrincipal(r.Context(), principal)
		if err != nil {
			return nil, fmt.Errorf("resolve managed dashboard project grants: %w", err)
		}
		var view dashboard.DashboardStore
		if s.dashboardScope != nil {
			view, err = s.dashboardScope(r.Context(), projects)
		} else if cloudStore, ok := s.store.(*cloudstore.CloudStore); ok {
			view, err = cloudStore.DashboardStoreForProjectsContext(r.Context(), projects)
		} else {
			return nil, errors.New("managed dashboard scoped store is not configured")
		}
		if err != nil {
			return nil, fmt.Errorf("build managed dashboard project scope: %w", err)
		}
		if view == nil {
			return nil, errors.New("managed dashboard scoped store is unavailable")
		}
		return view, nil
	}
}

func (s *CloudServer) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authenticated, ok := s.authenticateRequest(w, r)
		if !ok {
			return
		}
		if peer := webIP(r); peer.IsValid() {
			authenticated = authenticated.WithContext(context.WithValue(authenticated.Context(), syncAuditPeerKey{}, peer.String()))
		}
		next(w, authenticated)
	}
}

func (s *CloudServer) withAuthHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authenticated, ok := s.authenticateRequest(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, authenticated)
	})
}

func (s *CloudServer) authenticateRequest(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if s.principalAuth != nil {
		token, err := bearerTokenFromRequest(r)
		if err != nil {
			s.recordRequestAuthDeniedAudit(r, requestAuthDenyReason(err))
			http.Error(w, fmt.Sprintf("unauthorized: %v", err), http.StatusUnauthorized)
			return r, false
		}
		principal, err := s.principalAuth.ResolveBearerToken(r.Context(), token)
		if s.managed != nil && err == nil && principal.Source != cloudauth.PrincipalSourceManagedToken {
			err = cloudauth.ErrUnknownToken
		}
		if err != nil {
			s.recordRequestAuthDeniedAudit(r, requestAuthDenyReason(err))
			http.Error(w, fmt.Sprintf("unauthorized: %v", err), http.StatusUnauthorized)
			return r, false
		}
		return r.WithContext(WithPrincipal(r.Context(), principal)), true
	}
	if s.auth != nil {
		if err := s.auth.Authorize(r); err != nil {
			s.recordRequestAuthDeniedAudit(r, authAuditReasonAuthorizeError)
			http.Error(w, fmt.Sprintf("unauthorized: %v", err), http.StatusUnauthorized)
			return r, false
		}
	}
	return r, true
}

// requestAuthDenyReason maps a request-auth rejection to its audit
// reason_code. Resolver errors are classified with errors.Is against the
// sentinel classes ResolveBearerToken returns and wraps. A token record whose
// principal ID does not match the resolved principal is
// ErrTokenPrincipalMismatch (token_principal_mismatch); a stored principal
// that fails Validate() wraps ErrInvalidPrincipal and is a malformed stored
// principal, so it falls to the generic resolver_error bucket.
func requestAuthDenyReason(err error) string {
	switch {
	case errors.Is(err, errMissingAuthorizationHeader):
		return authAuditReasonMissingHeader
	case errors.Is(err, errAuthorizationNotBearer):
		return authAuditReasonMalformedBearer
	case errors.Is(err, cloudauth.ErrUnknownToken):
		return authAuditReasonUnknownToken
	case errors.Is(err, cloudauth.ErrTokenRevoked):
		return authAuditReasonTokenRevoked
	case errors.Is(err, cloudauth.ErrPrincipalDisabled):
		return authAuditReasonPrincipalDisabled
	case errors.Is(err, cloudauth.ErrTokenPrincipalMismatch):
		return authAuditReasonTokenPrincipalMismatch
	case errors.Is(err, cloudauth.ErrTokenPepperRequired):
		return authAuditReasonPepperMissing
	default:
		return authAuditReasonResolverError
	}
}

// recordRequestAuthDeniedAudit emits the per-rejection server log line and
// records a best-effort cloud_auth_audit_log row for a rejected request
// authentication (engram#1134). Successful request auth is intentionally
// unaudited per request because it is a high-volume path.
func (s *CloudServer) recordRequestAuthDeniedAudit(r *http.Request, reason string) {
	log.Printf("[engram-cloud] request auth denied: %s (reason=%s)", r.RemoteAddr, reason)
	s.recordAuthAuditBestEffort(r.Context(), cloudstore.AuthAuditEvent{
		ActorSource: authAuditActorSourceRequest,
		Action:      authAuditActionRequestAuth,
		Outcome:     authAuditOutcomeDenied,
		ReasonCode:  reason,
		Metadata:    map[string]any{"source": authAuditActorSourceRequest},
	}, "request auth")
}

// recordProjectPolicyDeniedAudit records a project authorization denial after
// authentication has succeeded. Bearer credentials are never logged or persisted.
func (s *CloudServer) recordProjectPolicyDeniedAudit(ctx context.Context, project string) {
	principal, ok := PrincipalFromContext(ctx)
	actorID := ""
	actorSource := authAuditActorSourceRequest
	if ok {
		actorID = auditActorPrincipalIDRef(principal)
		actorSource = auditActorSource(principal)
	}
	log.Printf("[engram-cloud] project authorization denied: project=%q actor=%q actor_source=%q reason=%s", project, actorID, actorSource, authAuditReasonProjectForbidden)
	metadata := map[string]any{"source": actorSource}
	if ip, ok := ctx.Value(syncAuditPeerKey{}).(string); ok {
		metadata["ip"] = ip
	}
	s.recordAuthAuditBestEffort(ctx, cloudstore.AuthAuditEvent{
		ActorPrincipalID: actorID,
		ActorSource:      actorSource,
		Project:          project,
		Action:           authAuditActionProjectAuthorize,
		Outcome:          authAuditOutcomeDenied,
		ReasonCode:       authAuditReasonProjectForbidden,
		Metadata:         metadata,
	}, "project authorization")
}

// recordAuthAuditBestEffort uses a request-derived context with cancellation
// detached so audits survive client disconnects, while the fixed timeout keeps
// each synchronous insert bounded.
func (s *CloudServer) recordAuthAuditBestEffort(ctx context.Context, event cloudstore.AuthAuditEvent, auditName string) {
	if s.adminIdentity == nil {
		log.Printf("cloudserver: admin identity store is not configured; %s audit skipped", auditName)
		return
	}
	insertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestAuthAuditInsertTimeout)
	defer cancel()
	if err := s.adminIdentity.InsertAuthAuditEvent(insertCtx, event); err != nil {
		log.Printf("[engram-cloud] %s audit insert failed (best-effort): %v", auditName, err)
	}
}

// bearerTokenFromRequest trims outer whitespace and requires exactly two
// whitespace-delimited Authorization fields. The Bearer scheme is matched
// case-insensitively; tabs and multiple spaces between fields are accepted.
// Whitespace inside a credential or a scheme glued to it is rejected. This
// parser does not enforce RFC character grammar for the credential.
func bearerTokenFromRequest(r *http.Request) (string, error) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if header == "" {
		return "", errMissingAuthorizationHeader
	}
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", errAuthorizationNotBearer
	}
	return parts[1], nil
}

func (s *CloudServer) authorizeDashboardRequest(r *http.Request) error {
	if s.managed != nil {
		return s.managed.authorize(r)
	}
	if s.auth == nil {
		return nil
	}
	cookie, err := r.Cookie(dashboardSessionCookieName)
	if err != nil {
		return err
	}
	if principal, ok := s.dashboardPrincipalFromCookie(r.Context(), cookie.Value); ok {
		*r = *r.WithContext(WithPrincipal(r.Context(), principal))
		return nil
	}
	bearerToken, err := s.dashboardBearerToken(cookie.Value)
	if err != nil {
		return err
	}
	if strings.TrimSpace(bearerToken) == "" {
		return fmt.Errorf("dashboard session token is empty")
	}
	if s.verifyLegacyDashboardAdminCookie(r) {
		return nil
	}
	req, _ := http.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	return s.auth.Authorize(req)
}

func (s *CloudServer) dashboardSessionToken(bearerToken string) (string, error) {
	if codec, ok := s.auth.(dashboardSessionCodec); ok {
		return codec.MintDashboardSession(bearerToken)
	}
	return "", ErrDashboardSessionCodecRequired
}

func (s *CloudServer) dashboardBearerToken(sessionToken string) (string, error) {
	sessionToken = strings.TrimSpace(sessionToken)
	if sessionToken == "" {
		return "", fmt.Errorf("dashboard session token is empty")
	}
	if codec, ok := s.auth.(dashboardSessionCodec); ok {
		return codec.ParseDashboardSession(sessionToken)
	}
	return "", ErrDashboardSessionCodecRequired
}

func dashboardCookieSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	forwardedProto := r.Header.Get("X-Forwarded-Proto")
	for _, proto := range strings.Split(forwardedProto, ",") {
		if strings.EqualFold(strings.TrimSpace(proto), "https") {
			return true
		}
	}
	return false
}

func (s *CloudServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	jsonResponse(w, http.StatusOK, map[string]any{"status": "ok", "service": "engram-cloud"})
}

func (s *CloudServer) isDashboardAdmin(r *http.Request) bool {
	if principal, ok := s.dashboardPrincipalFromRequest(r); ok {
		return isManagedAdminPrincipal(principal) || (principal.Role == cloudauth.RoleAdmin && principal.Source == cloudauth.PrincipalSourceLegacyEnvAdmin)
	}
	return s.verifyLegacyDashboardAdminCookie(r)
}

// canManageManagedUsers derives the rendering capability from the same
// managed-admin principal policy enforced by requireManagedAdmin. It does not
// authorize mutations; their handlers remain responsible for that enforcement.
func (s *CloudServer) canManageManagedUsers(r *http.Request) bool {
	principal, ok := s.dashboardActorPrincipal(r)
	return ok && isManagedAdminPrincipal(principal)
}

func (s *CloudServer) handlePullManifest(w http.ResponseWriter, r *http.Request) {
	project, ok := projectFromRequest(w, r)
	if !ok {
		return
	}
	if !s.authorizeProjectScope(r.Context(), w, project) {
		return
	}
	manifest, err := s.store.ReadManifest(r.Context(), project)
	if err != nil {
		http.Error(w, fmt.Sprintf("read manifest: %v", err), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusOK, manifest)
}

func (s *CloudServer) handlePullChunk(w http.ResponseWriter, r *http.Request) {
	project, ok := projectFromRequest(w, r)
	if !ok {
		return
	}
	if !s.authorizeProjectScope(r.Context(), w, project) {
		return
	}
	chunkID := strings.TrimSpace(r.PathValue("chunkID"))
	if chunkID == "" {
		http.Error(w, "chunkID is required", http.StatusBadRequest)
		return
	}
	chunk, err := s.store.ReadChunk(r.Context(), project, chunkID)
	if err != nil {
		if errors.Is(err, cloudstore.ErrChunkNotFound) {
			http.Error(w, fmt.Sprintf("read chunk: %v", err), http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("read chunk: %v", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Accept")
	if chunkcodec.AcceptsCompressedEnvelope(r.Header.Get("Accept")) && int64(len(chunk)) <= chunkcodec.DefaultMaxDecodedBytes {
		compressed, err := chunkcodec.EncodeCompressedEnvelope(chunk)
		if err != nil {
			http.Error(w, fmt.Sprintf("compress chunk: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", chunkcodec.CompressedEnvelopeContentType())
		_, _ = w.Write(compressed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(chunk)
}

func (s *CloudServer) handlePushChunk(w http.ResponseWriter, r *http.Request) {
	maxPushBodyBytes := s.pushBodyLimit()
	r.Body = http.MaxBytesReader(w, r.Body, maxPushBodyBytes)
	var req chunkPushRequest
	compressed, contentTypeErr := chunkcodec.IsCompressedEnvelopeContentType(r.Header.Get("Content-Type"))
	if contentTypeErr != nil {
		writeActionableError(w, http.StatusUnsupportedMediaType, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, fmt.Sprintf("unsupported push payload: %v", contentTypeErr))
		return
	}
	var err error
	if compressed {
		var encoded []byte
		encoded, err = io.ReadAll(r.Body)
		if err == nil {
			encoded, err = chunkcodec.DecodeCompressedEnvelope(encoded, maxPushBodyBytes)
		}
		if err == nil {
			err = json.Unmarshal(encoded, &req)
		}
	} else {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			err = readErr
		} else if chunkcodec.HasGzipMagic(body) {
			// Resilience against proxies that drop or rewrite the request
			// Content-Type: a gzip stream is identified by its magic bytes, so
			// decode the compressed envelope even though the header disagrees.
			log.Printf("cloudserver: push body is a gzip stream but Content-Type is %q; sniffing and decoding as compressed envelope", r.Header.Get("Content-Type"))
			var decoded []byte
			decoded, err = chunkcodec.DecodeCompressedEnvelope(body, maxPushBodyBytes)
			if err == nil {
				err = json.Unmarshal(decoded, &req)
			}
		} else {
			err = json.Unmarshal(body, &req)
		}
	}
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeActionableError(w, http.StatusRequestEntityTooLarge, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadTooLarge, fmt.Sprintf("push payload too large (max %d bytes)", maxPushBodyBytes))
			return
		}
		if errors.Is(err, chunkcodec.ErrPayloadTooLarge) {
			writeActionableError(w, http.StatusRequestEntityTooLarge, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadTooLarge, fmt.Sprintf("decoded push payload too large (max %d bytes)", maxPushBodyBytes))
			return
		}
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, fmt.Sprintf("invalid push payload: %v (content-type: %q)", err, r.Header.Get("Content-Type")))
		return
	}
	if len(req.Data) == 0 {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, "data is required")
		return
	}
	project := strings.TrimSpace(req.Project)
	if project == "" {
		project = strings.TrimSpace(r.URL.Query().Get("project"))
	}
	if project == "" {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassBlocked, constants.UpgradeErrorCodeProjectRequired, "project is required")
		return
	}
	project, _ = store.NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassBlocked, constants.UpgradeErrorCodeProjectRequired, "project is required")
		return
	}
	if !s.authorizeProjectScope(r.Context(), w, project) {
		return
	}

	// Push-path pause guard: check project sync control before accepting the chunk.
	// Uses a structural interface assertion so the ChunkStore interface is NOT extended.
	// Satisfies REQ-109 / Design Decision 5.
	if storeForControls, ok := s.store.(interface {
		IsProjectSyncEnabled(project string) (bool, error)
	}); ok {
		enabled, err := storeForControls.IsProjectSyncEnabled(project)
		if err != nil {
			writeActionableError(w, http.StatusInternalServerError,
				constants.UpgradeErrorClassBlocked,
				constants.UpgradeErrorCodeInternal,
				fmt.Sprintf("check project control: %v", err))
			return
		}
		if !enabled {
			// REQ-405: emit audit entry for chunk-push pause-rejection before writing 409.
			// Structural type assertion — ChunkStore is NOT extended.
			contributor := strings.TrimSpace(req.CreatedBy)
			if contributor == "" {
				contributor = "unknown"
			}
			if auditor, ok := s.store.(interface {
				InsertAuditEntry(ctx context.Context, entry cloudstore.AuditEntry) error
			}); ok {
				if aerr := auditor.InsertAuditEntry(r.Context(), cloudstore.AuditEntry{
					Contributor: contributor,
					Project:     project,
					Action:      cloudstore.AuditActionChunkPush,
					Outcome:     cloudstore.AuditOutcomeRejectedProjectPaused,
					ReasonCode:  "sync-paused",
				}); aerr != nil {
					log.Printf("cloudserver: audit insert failed (chunk push): %v", aerr)
				}
			} else {
				log.Printf("cloudserver: store (%T) does not implement InsertAuditEntry; audit skipped", s.store)
			}
			// JW4: include project envelope fields in 409 response, consistent
			// with the mutation push 409 envelope (REQ-414 parity for chunk path).
			jsonResponse(w, http.StatusConflict, map[string]any{
				"error_class":    strings.TrimSpace(constants.UpgradeErrorClassPolicy),
				"error_code":     "sync-paused",
				"error":          fmt.Sprintf("sync is paused for project %q", project),
				"project":        project,
				"project_source": engramproject.SourceRequestBody,
				"project_path":   "",
			})
			return
		}
	}

	normalizedData, err := coerceChunkProject(req.Data, project)
	if err != nil {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, fmt.Sprintf("invalid push payload: %v", err))
		return
	}
	chunk, err := validateImportableChunkPayload(normalizedData)
	if err != nil {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, fmt.Sprintf("invalid push payload: %v", err))
		return
	}
	knownSessionIDs, err := s.store.KnownSessionIDs(r.Context(), project)
	if err != nil {
		writeActionableError(w, http.StatusInternalServerError, constants.UpgradeErrorClassBlocked, constants.UpgradeErrorCodeInternal, fmt.Sprintf("validate push payload: %v", err))
		return
	}
	if err := validateChunkSessionReferences(chunk, knownSessionIDs); err != nil {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, fmt.Sprintf("invalid push payload: %v", err))
		return
	}

	computedChunkID := chunkIDFromPayload(normalizedData)
	providedChunkID := strings.TrimSpace(req.ChunkID)
	if providedChunkID != "" && providedChunkID != computedChunkID {
		log.Printf("cloudserver: chunk_id mismatch for project %q: client=%q server=%q; accepting server-canonicalized payload", project, providedChunkID, computedChunkID)
	}
	clientCreatedAt := strings.TrimSpace(req.ClientCreatedAt)
	if clientCreatedAt != "" {
		if _, err := time.Parse(time.RFC3339, clientCreatedAt); err != nil {
			writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodePayloadInvalid, "client_created_at must be RFC3339")
			return
		}
	}

	if err := s.store.WriteChunk(managedChunkSubmissionContext(r.Context()), project, computedChunkID, req.CreatedBy, clientCreatedAt, normalizedData); err != nil {
		if errors.Is(err, cloudstore.ErrChunkConflict) {
			writeActionableError(w, http.StatusConflict, constants.UpgradeErrorClassRepairable, constants.UpgradeErrorCodeChunkConflict, fmt.Sprintf("write chunk: %v", err))
			return
		}
		writeActionableError(w, http.StatusInternalServerError, constants.UpgradeErrorClassBlocked, constants.UpgradeErrorCodeInternal, fmt.Sprintf("write chunk: %v", err))
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"status": "ok", "chunk_id": computedChunkID})
}

type chunkPushRequest struct {
	ChunkID         string          `json:"chunk_id"`
	CreatedBy       string          `json:"created_by"`
	ClientCreatedAt string          `json:"client_created_at"`
	Project         string          `json:"project"`
	Data            json.RawMessage `json:"data"`
}

func chunkIDFromPayload(payload []byte) string {
	return chunkcodec.ChunkID(payload)
}

func projectFromRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	if project == "" {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassBlocked, constants.UpgradeErrorCodeProjectRequired, "project is required")
		return "", false
	}
	project, _ = store.NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		writeActionableError(w, http.StatusBadRequest, constants.UpgradeErrorClassBlocked, constants.UpgradeErrorCodeProjectRequired, "project is required")
		return "", false
	}
	return project, true
}

func (s *CloudServer) authorizeProjectScope(ctx context.Context, w http.ResponseWriter, project string) bool {
	if s.principalProject != nil {
		principal, ok := PrincipalFromContext(ctx)
		if !ok {
			s.recordProjectPolicyDeniedAudit(ctx, project)
			writeActionableError(w, http.StatusForbidden, constants.UpgradeErrorClassPolicy, constants.ReasonPolicyForbidden, "forbidden: principal is required")
			return false
		}
		if usesManagedProjectGrants(principal) {
			if err := s.principalProject.AuthorizeProjectForPrincipal(ctx, principal, project); err != nil {
				s.writeProjectPolicyDenied(ctx, w, project)
				return false
			}
			return true
		}
	}
	if s.projectAuth == nil {
		return true
	}
	if err := s.projectAuth.AuthorizeProject(project); err != nil {
		s.writeProjectPolicyDenied(ctx, w, project)
		return false
	}
	return true
}

func usesManagedProjectGrants(principal cloudauth.Principal) bool {
	return principal.Source == cloudauth.PrincipalSourceManagedToken || principal.Kind == cloudauth.PrincipalKindHuman || principal.Kind == cloudauth.PrincipalKindServiceAccount
}

func writeActionableError(w http.ResponseWriter, status int, class, code, message string) {
	jsonResponse(w, status, map[string]any{
		"error_class": strings.TrimSpace(class),
		"error_code":  strings.TrimSpace(code),
		"error":       strings.TrimSpace(message),
	})
}

func (s *CloudServer) writeProjectPolicyDenied(ctx context.Context, w http.ResponseWriter, project string) {
	s.recordProjectPolicyDeniedAudit(ctx, project)
	writeActionableError(w, http.StatusForbidden, constants.UpgradeErrorClassPolicy, constants.ReasonPolicyForbidden, fmt.Sprintf("forbidden: project %q is not allowed", project))
}

func coerceChunkProject(payload []byte, project string) ([]byte, error) {
	return chunkcodec.CanonicalizeForProject(payload, project)
}

func decodeSyncMutationPayload(payload string, dest any) error {
	return chunkcodec.DecodeSyncMutationPayload(payload, dest)
}

func validateImportableChunkPayload(payload []byte) (engramsync.ChunkData, error) {
	var chunk engramsync.ChunkData
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return engramsync.ChunkData{}, fmt.Errorf("chunk schema: %w", err)
	}
	if err := validateDirectChunkArrayEntries(chunk); err != nil {
		return engramsync.ChunkData{}, err
	}
	return chunk, nil

}

func validateDirectChunkArrayEntries(chunk engramsync.ChunkData) error {
	for i, session := range chunk.Sessions {
		if strings.TrimSpace(session.ID) == "" {
			return fmt.Errorf("sessions[%d].id is required", i)
		}
		if strings.TrimSpace(session.Directory) == "" && session.OwnershipMode != store.SessionOwnershipProjectOwned {
			return fmt.Errorf("sessions[%d].directory is required", i)
		}
	}

	for i, observation := range chunk.Observations {
		if strings.TrimSpace(observation.SyncID) == "" {
			return fmt.Errorf("observations[%d].sync_id is required", i)
		}
		if strings.TrimSpace(observation.SessionID) == "" {
			return fmt.Errorf("observations[%d].session_id is required", i)
		}
		if strings.TrimSpace(observation.Type) == "" {
			return fmt.Errorf("observations[%d].type is required", i)
		}
		if strings.TrimSpace(observation.Title) == "" {
			return fmt.Errorf("observations[%d].title is required", i)
		}
		if strings.TrimSpace(observation.Content) == "" {
			return fmt.Errorf("observations[%d].content is required", i)
		}
		if strings.TrimSpace(observation.Scope) == "" {
			return fmt.Errorf("observations[%d].scope is required", i)
		}
	}

	for i, prompt := range chunk.Prompts {
		if strings.TrimSpace(prompt.SyncID) == "" {
			return fmt.Errorf("prompts[%d].sync_id is required", i)
		}
		if strings.TrimSpace(prompt.SessionID) == "" {
			return fmt.Errorf("prompts[%d].session_id is required", i)
		}
		if strings.TrimSpace(prompt.Content) == "" {
			return fmt.Errorf("prompts[%d].content is required", i)
		}
	}

	return nil
}

func validateChunkSessionReferences(chunk engramsync.ChunkData, knownSessionIDs map[string]struct{}) error {
	chunkSessionIDs := make(map[string]struct{}, len(chunk.Sessions))
	for i, session := range chunk.Sessions {
		sessionID := session.ID
		if strings.TrimSpace(sessionID) == "" {
			return fmt.Errorf("sessions[%d].id is required", i)
		}
		chunkSessionIDs[sessionID] = struct{}{}
	}
	for i, mutation := range chunk.Mutations {
		if mutation.Entity != store.SyncEntitySession || mutation.Op != store.SyncOpUpsert {
			continue
		}
		var body struct {
			ID string `json:"id"`
		}
		if err := decodeSyncMutationPayload(mutation.Payload, &body); err != nil {
			return fmt.Errorf("mutations[%d] invalid payload: %w", i, err)
		}
		sessionID := body.ID
		if strings.TrimSpace(sessionID) == "" {
			sessionID = mutation.EntityKey
		}
		if strings.TrimSpace(sessionID) == "" {
			return fmt.Errorf("mutations[%d].payload.id is required for session upsert", i)
		}
		chunkSessionIDs[sessionID] = struct{}{}
	}

	hasSession := func(sessionID string) bool {
		if _, ok := chunkSessionIDs[sessionID]; ok {
			return true
		}
		_, ok := knownSessionIDs[sessionID]
		return ok
	}

	for i, observation := range chunk.Observations {
		sessionID := observation.SessionID
		if strings.TrimSpace(sessionID) == "" {
			return fmt.Errorf("observations[%d].session_id is required", i)
		}
		if !hasSession(sessionID) {
			return fmt.Errorf("observations[%d] references missing session_id %q", i, sessionID)
		}
	}

	for i, prompt := range chunk.Prompts {
		sessionID := prompt.SessionID
		if strings.TrimSpace(sessionID) == "" {
			return fmt.Errorf("prompts[%d].session_id is required", i)
		}
		if !hasSession(sessionID) {
			return fmt.Errorf("prompts[%d] references missing session_id %q", i, sessionID)
		}
	}

	for i, mutation := range chunk.Mutations {
		if mutation.Entity != store.SyncEntityObservation && mutation.Entity != store.SyncEntityPrompt {
			continue
		}
		var body struct {
			SessionID string `json:"session_id"`
		}
		if err := decodeSyncMutationPayload(mutation.Payload, &body); err != nil {
			return fmt.Errorf("mutations[%d] invalid payload: %w", i, err)
		}
		sessionID := body.SessionID
		if mutation.Op == store.SyncOpUpsert && strings.TrimSpace(sessionID) == "" {
			return fmt.Errorf("mutations[%d].payload.session_id is required for upsert", i)
		}
		if mutation.Op == store.SyncOpUpsert && !hasSession(sessionID) {
			return fmt.Errorf("mutations[%d] references missing session_id %q", i, sessionID)
		}
	}
	return nil
}

func jsonResponse(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
