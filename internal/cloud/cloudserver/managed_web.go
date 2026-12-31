package cloudserver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
	"github.com/skip2/go-qrcode"
)

type ManagedDashboardStore interface {
	cloudauth.DashboardLoginStore
	DashboardSessionCredentials(context.Context, string, [sha256.Size]byte, time.Time) (cloudstore.DashboardCredentials, error)
	RevokeDashboardSession(context.Context, [sha256.Size]byte, time.Time, cloudstore.AuthAuditEvent) error
	DashboardBootstrapped(context.Context) (bool, error)
	ListPrincipals(context.Context) ([]cloudstore.Principal, error)
}

type managedDashboard struct {
	store           ManagedDashboardStore
	login           *cloudauth.DashboardAuthenticator
	sessions        cipher.AEAD
	bootstrapDigest [sha256.Size]byte
}

// WithManagedDashboard replaces bearer login and disables bearer administration.
// Install the managed boundary even on configuration errors: never fall back to legacy.
func WithManagedDashboard(store ManagedDashboardStore, totpKey []byte, bootstrapToken string) Option {
	return func(s *CloudServer) {
		m := &managedDashboard{store: store}
		s.managed = m
		if len(s.dashboardSessionKey) < dashboardSessionKeyBytes {
			return
		}
		mac := hmac.New(sha256.New, s.dashboardSessionKey)
		mac.Write([]byte("engram-managed-web:v1"))
		block, err := aes.NewCipher(mac.Sum(nil))
		if err != nil {
			return
		}
		m.sessions, err = cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return
		}
		if token := strings.TrimSpace(bootstrapToken); token != "" {
			m.bootstrapDigest = sha256.Sum256([]byte(token))
		}
		m.login, _ = cloudauth.NewDashboardAuthenticator(store, totpKey)
	}
}

func (m *managedDashboard) protect(next http.Handler) http.Handler {
	guard := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/dashboard") {
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodPost {
				if guard.Check(r) != nil {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				if !parseDashboardMutationForm(w, r) {
					return
				}
				// Existing dashboard mutations read FormValue. Exclude query parameters there too.
				r.Form = r.PostForm
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (m *managedDashboard) mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /dashboard/login", func(w http.ResponseWriter, r *http.Request) {
		renderDashboardAdminComponent(w, r, dashboard.ManagedLoginPage(""))
	})
	mux.HandleFunc("POST /dashboard/login", m.signIn)
	mux.HandleFunc("GET /dashboard/bootstrap", m.bootstrap)
	mux.HandleFunc("POST /dashboard/bootstrap", m.bootstrap)
	mux.HandleFunc("POST /dashboard/setup", m.finish)
	mux.HandleFunc("POST /dashboard/logout", m.logout)
}

// One browser cookie replaces any previous session. Distinct authenticated
// domains prevent even a valid enrollment from authorizing a normal request.
type webSession struct {
	cloudauth.DashboardBinding
	Expires       int64
	BootstrapName string
	Seed          []byte
	digest        [sha256.Size]byte // Derived after authentication; never serialized.
}

const activeDomain = "active"
const setupDomain = "setup"

func (m *managedDashboard) issue(w http.ResponseWriter, r *http.Request, session webSession, domain string, ttl time.Duration) {
	session.Expires = time.Now().Add(ttl).Unix()
	payload, _ := json.Marshal(session)
	sealed := m.sessions.Seal(nil, nil, payload, []byte(domain))
	setWebCookie(w, r, base64.RawURLEncoding.EncodeToString(sealed), int(ttl.Seconds()))
}

func setWebCookie(w http.ResponseWriter, r *http.Request, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: dashboardSessionCookieName, Path: "/dashboard", Value: value, MaxAge: age, HttpOnly: true, Secure: dashboardCookieSecure(r), SameSite: http.SameSiteLaxMode})
}

func (m *managedDashboard) read(r *http.Request, domain string) (webSession, bool) {
	cookie, err := r.Cookie(dashboardSessionCookieName)
	if err != nil {
		return webSession{}, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return webSession{}, false
	}
	payload, err := m.sessions.Open(nil, nil, sealed, []byte(domain))
	var session webSession
	if err != nil || json.Unmarshal(payload, &session) != nil || session.Expires <= time.Now().Unix() {
		return webSession{}, false
	}
	session.digest = sha256.Sum256(sealed)
	return session, true
}

func (m *managedDashboard) authorize(r *http.Request) error {
	session, ok := m.read(r, activeDomain)
	if !ok {
		return cloudauth.ErrInvalidDashboardSessionToken
	}
	return m.authorizeSession(r, session)
}

func (m *managedDashboard) authorizeSession(r *http.Request, session webSession) error {
	// Check revocation and current account state together. Never cache role or state in the cookie.
	c, err := m.store.DashboardSessionCredentials(r.Context(), session.PrincipalID, session.digest, time.Unix(session.Expires, 0))
	if errors.Is(err, cloudstore.ErrDashboardCredentials) {
		return cloudauth.ErrInvalidDashboardSessionToken
	}
	if err != nil {
		return err
	}
	if c.State != cloudstore.DashboardActive || c.PrincipalID != session.PrincipalID || c.Generation != session.Generation {
		return cloudauth.ErrInvalidDashboardSessionToken
	}
	p := cloudauth.Principal{ID: c.PrincipalID, Role: cloudauth.Role(c.Role), Kind: cloudauth.PrincipalKindHuman, Source: cloudauth.PrincipalSourceManagedWeb, Enabled: true, DisplayName: c.Username}
	if err := p.Validate(); err != nil {
		return err
	}
	ctx := dashboard.WithDeviceTokenLink(WithPrincipal(r.Context(), p))
	*r = *r.WithContext(dashboard.WithProjectSyncActor(ctx, p.ID, webIP(r).String()))
	return nil
}

func webIP(r *http.Request) netip.Addr {
	peer, _ := netip.ParseAddrPort(r.RemoteAddr)
	return peer.Addr()
}

func (m *managedDashboard) signIn(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	result, err := m.login.Login(r.Context(), f.Get("username"), f.Get("password"), f.Get("code"), webIP(r))
	if err != nil {
		renderDashboardAdminComponentStatus(w, r, http.StatusUnauthorized, dashboard.ManagedLoginPage("Invalid credentials"))
		return
	}
	if result.Setup != nil {
		m.start(w, r, webSession{DashboardBinding: *result.Setup})
		return
	}
	m.issue(w, r, webSession{DashboardBinding: *result.Active}, activeDomain, 8*time.Hour)
	http.Redirect(w, r, "/dashboard/", http.StatusSeeOther)
}

func (m *managedDashboard) bootstrapOpen(ctx context.Context) bool {
	if m.bootstrapDigest == [sha256.Size]byte{} {
		return false
	}
	done, err := m.store.DashboardBootstrapped(ctx)
	if done || err != nil {
		return false
	}
	principals, err := m.store.ListPrincipals(ctx)
	if err != nil {
		return false
	}
	for _, p := range principals {
		if p.Role == cloudstore.PrincipalRoleAdmin {
			return false
		}
	}
	return true
}

func (m *managedDashboard) bootstrap(w http.ResponseWriter, r *http.Request) {
	open := m.bootstrapOpen(r.Context())
	if r.Method != http.MethodPost {
		if !open {
			http.NotFound(w, r)
			return
		}
		renderDashboardAdminComponent(w, r, dashboard.ManagedBootstrapPage(""))
		return
	}
	name := strings.TrimSpace(r.PostForm.Get("username"))
	digest := sha256.Sum256([]byte(r.PostForm.Get("token")))
	if !open || !hmac.Equal(digest[:], m.bootstrapDigest[:]) || name == "" || len(name) > 256 || name == r.PostForm.Get("token") {
		m.denied(w, r, authAuditActionDashboardBootstrap)
		return
	}
	m.start(w, r, webSession{BootstrapName: name})
}

func (m *managedDashboard) start(w http.ResponseWriter, r *http.Request, session webSession) {
	session.Seed = cloudauth.GenerateTOTPSecret()
	secret := base32.StdEncoding.EncodeToString(session.Seed)
	label := session.BootstrapName
	if label == "" {
		label = session.PrincipalID
	}
	uri := "otpauth://totp/Engram:" + url.PathEscape(label) + "?issuer=Engram&secret=" + secret
	png, err := qrcode.Encode(uri, qrcode.Medium, 256)
	if err != nil {
		http.Error(w, "setup unavailable", http.StatusInternalServerError)
		return
	}
	m.issue(w, r, session, setupDomain, 10*time.Minute)
	renderDashboardAdminComponent(w, r, dashboard.ManagedSetupPage("", secret, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png)))
}

func (m *managedDashboard) finish(w http.ResponseWriter, r *http.Request) {
	session, ok := m.read(r, setupDomain)
	if !ok {
		m.denied(w, r, "dashboard.setup")
		return
	}
	password, code := r.PostForm.Get("password"), r.PostForm.Get("code")
	var codes []string
	var err error
	if session.BootstrapName != "" {
		if !m.bootstrapOpen(r.Context()) {
			m.denied(w, r, authAuditActionDashboardBootstrap)
			return
		}
		codes, err = m.login.Bootstrap(r.Context(), session.BootstrapName, password, session.Seed, code, webIP(r))
	} else {
		codes, err = m.login.FinishSetup(r.Context(), session.DashboardBinding, password, session.Seed, code, webIP(r))
	}
	if err != nil {
		http.Error(w, "setup failed", http.StatusUnauthorized)
		return
	}
	setWebCookie(w, r, "", -1)
	renderDashboardAdminComponent(w, r, dashboard.ManagedBackupCodesPage(codes))
}

func (m *managedDashboard) denied(w http.ResponseWriter, r *http.Request, action string) {
	_ = m.store.InsertAuthAuditEvent(r.Context(), cloudstore.AuthAuditEvent{Action: action, ActorSource: authAuditActorSourceUnauthenticated, Outcome: authAuditOutcomeDenied, Metadata: map[string]any{"ip": webIP(r).String()}})
	http.Error(w, "access denied", http.StatusUnauthorized)
}

func (m *managedDashboard) logout(w http.ResponseWriter, r *http.Request) {
	if session, ok := m.read(r, activeDomain); ok {
		err := m.authorizeSession(r, session)
		if err == nil {
			p, _ := PrincipalFromContext(r.Context())
			e := adminAuditEvent(p, "dashboard.logout", p.ID, "", map[string]any{"ip": webIP(r).String()})
			err = m.store.RevokeDashboardSession(r.Context(), session.digest, time.Unix(session.Expires, 0), e)
		}
		if err != nil && !errors.Is(err, cloudauth.ErrInvalidDashboardSessionToken) {
			http.Error(w, "logout unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	setWebCookie(w, r, "", -1)
	http.Redirect(w, r, "/dashboard/login", http.StatusSeeOther)
}
