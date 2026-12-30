package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"log"
	"net/netip"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type DashboardLoginStore interface {
	DashboardCredentialsByUsername(context.Context, string) (cloudstore.DashboardCredentials, error)
	DashboardCredentialsByID(context.Context, string) (cloudstore.DashboardCredentials, error)
	ConsumeDashboardTemporary(context.Context, string, int64, cloudstore.AuthAuditEvent) error
	ConsumeDashboardTOTP(context.Context, string, int64, int64, cloudstore.AuthAuditEvent) error
	ConsumeDashboardBackup(context.Context, string, int64, string, cloudstore.AuthAuditEvent) error
	FinishDashboardSetup(context.Context, string, int64, cloudstore.VerifiedDashboardCredentials, cloudstore.AuthAuditEvent) error
	BootstrapDashboard(context.Context, cloudstore.CreateHumanUserParams, func(string) (cloudstore.VerifiedDashboardCredentials, error), cloudstore.AuthAuditEvent) (cloudstore.HumanUser, error)
	InsertAuthAuditEvent(context.Context, cloudstore.AuthAuditEvent) error
}

type DashboardAuthenticator struct {
	store DashboardLoginStore
	key   []byte
	dummy string
	now   func() time.Time
}

func NewDashboardAuthenticator(store DashboardLoginStore, key []byte) (*DashboardAuthenticator, error) {
	if store == nil || len(key) != 32 {
		return nil, errInvalidCredential
	}
	// Unknown and disabled users incur the same password work as a wrong password.
	dummy, err := HashPassword(rand.Text())
	if err != nil {
		return nil, err
	}
	return &DashboardAuthenticator{store: store, key: bytes.Clone(key), dummy: dummy, now: time.Now}, nil
}

type DashboardBinding struct {
	PrincipalID string
	Generation  int64
}

// DashboardLogin has exactly one binding on success. Only Active authorizes
// a dashboard session. Setup is exclusively for the private enrollment flow.
type DashboardLogin struct {
	Active *DashboardBinding
	Setup  *DashboardBinding
}

func dashboardEvent(action, id string, ip netip.Addr) cloudstore.AuthAuditEvent {
	e := cloudstore.AuthAuditEvent{Action: action, ActorSource: "dashboard", ActorPrincipalID: id}
	if ip.IsValid() {
		e.Metadata = map[string]any{"ip": ip.String()}
	}
	return e
}

func (a *DashboardAuthenticator) deny(ctx context.Context, e cloudstore.AuthAuditEvent) error {
	e.TargetPrincipalID, e.ActorPrincipalID = e.ActorPrincipalID, ""
	e.ActorSource, e.Outcome = "unauthenticated", "denied"
	if err := a.store.InsertAuthAuditEvent(ctx, e); err != nil {
		log.Print("[engram-cloud] dashboard denial audit insert failed")
	}
	return errInvalidCredential
}

func (a *DashboardAuthenticator) Login(ctx context.Context, username, password, code string, ip netip.Addr) (DashboardLogin, error) {
	c, err := a.store.DashboardCredentialsByUsername(ctx, username)
	if err != nil {
		c = cloudstore.DashboardCredentials{PasswordVerifier: a.dummy}
	}
	e := dashboardEvent("dashboard.login", c.PrincipalID, ip)
	if c.State == cloudstore.DashboardTemporary || c.State == cloudstore.DashboardSetup {
		e.Action = "recovery.start"
	}
	// The retained setup verifier is only for checking password reuse.
	if c.State == cloudstore.DashboardSetup {
		c.PasswordVerifier = a.dummy
	}
	if !VerifyPassword(password, c.PasswordVerifier) || err != nil {
		return DashboardLogin{}, a.deny(ctx, e)
	}
	id, gen := c.PrincipalID, c.Generation
	switch c.State {
	case cloudstore.DashboardTemporary:
		if a.store.ConsumeDashboardTemporary(ctx, id, gen, e) == nil {
			return DashboardLogin{Setup: &DashboardBinding{id, gen + 1}}, nil
		}
	case cloudstore.DashboardActive:
		if len(code) == 6 {
			seed, err := DecryptTOTPSecret(a.key, id, c.SealedSeed)
			if err != nil {
				return DashboardLogin{}, a.deny(ctx, e)
			}
			step, ok := VerifyTOTP(seed, code, a.now(), c.LastStep)
			if !ok || a.store.ConsumeDashboardTOTP(ctx, id, gen, step, e) != nil {
				return DashboardLogin{}, a.deny(ctx, e)
			}
		} else if code == "" || a.store.ConsumeDashboardBackup(ctx, id, gen, BackupCodeDigest(code), e) != nil {
			return DashboardLogin{}, a.deny(ctx, e)
		}
		return DashboardLogin{Active: &DashboardBinding{id, gen}}, nil
	}
	return DashboardLogin{}, a.deny(ctx, e)
}

// FinishSetup requires the binding and seed from the same private setup session.
func (a *DashboardAuthenticator) FinishSetup(ctx context.Context, setup DashboardBinding, password string, seed []byte, code string, ip netip.Addr) ([]string, error) {
	c, err := a.store.DashboardCredentialsByID(ctx, setup.PrincipalID)
	e := dashboardEvent("recovery.finish", c.PrincipalID, ip)
	if err != nil || c.State != cloudstore.DashboardSetup || c.PrincipalID != setup.PrincipalID || c.Generation != setup.Generation || VerifyPassword(password, c.PasswordVerifier) {
		return nil, a.deny(ctx, e)
	}
	v, codes, err := a.enroll(password, seed, code)
	if err != nil {
		return nil, a.deny(ctx, e)
	}
	v.SealedSeed, err = EncryptTOTPSecret(a.key, c.PrincipalID, seed)
	if err != nil || a.store.FinishDashboardSetup(ctx, c.PrincipalID, c.Generation, v, e) != nil {
		return nil, a.deny(ctx, e)
	}
	return codes, nil
}

// Bootstrap requires prior bootstrap-token authentication and a server-issued seed.
func (a *DashboardAuthenticator) Bootstrap(ctx context.Context, username, password string, seed []byte, code string, ip netip.Addr) ([]string, error) {
	e := dashboardEvent("bootstrap.dashboard", "", ip)
	v, codes, err := a.enroll(password, seed, code)
	if err != nil {
		return nil, a.deny(ctx, e)
	}
	bind := func(id string) (cloudstore.VerifiedDashboardCredentials, error) {
		sealed, err := EncryptTOTPSecret(a.key, id, seed)
		v.SealedSeed = sealed
		return v, err
	}
	if _, err := a.store.BootstrapDashboard(ctx, cloudstore.CreateHumanUserParams{Username: username}, bind, e); err != nil {
		return nil, a.deny(ctx, e)
	}
	return codes, nil
}

func (a *DashboardAuthenticator) enroll(password string, seed []byte, code string) (cloudstore.VerifiedDashboardCredentials, []string, error) {
	var v cloudstore.VerifiedDashboardCredentials
	step, ok := VerifyTOTP(seed, code, a.now(), -1)
	if !ok {
		return v, nil, errInvalidCredential
	}
	verifier, err := HashPassword(password)
	if err != nil {
		return v, nil, err
	}
	v.PasswordVerifier, v.LastStep = verifier, step
	codes := make([]string, 10)
	for i := range codes {
		codes[i] = GenerateBackupCode()
		v.BackupDigests = append(v.BackupDigests, BackupCodeDigest(codes[i]))
	}
	return v, codes, nil
}
