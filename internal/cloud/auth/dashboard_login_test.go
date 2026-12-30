package auth

import (
	"bytes"
	"context"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

var dashboardIP = netip.MustParseAddr("192.0.2.1")

// RFC 6238, SHA-1 at Unix time 59.
const dashboardSeed = "12345678901234567890"

type loginStore struct {
	account  cloudstore.DashboardCredentials
	denied   []cloudstore.AuthAuditEvent
	attempts []cloudstore.AuthAuditEvent
	verified cloudstore.VerifiedDashboardCredentials
	backup   string
	fail     bool
}

func (s *loginStore) DashboardCredentialsByUsername(_ context.Context, name string) (cloudstore.DashboardCredentials, error) {
	if name != s.account.Username {
		return cloudstore.DashboardCredentials{}, cloudstore.ErrDashboardCredentials
	}
	return s.account, nil
}

func (s *loginStore) DashboardCredentialsByID(_ context.Context, id string) (cloudstore.DashboardCredentials, error) {
	if id != s.account.PrincipalID {
		return cloudstore.DashboardCredentials{}, cloudstore.ErrDashboardCredentials
	}
	return s.account, nil
}

func (s *loginStore) InsertAuthAuditEvent(_ context.Context, e cloudstore.AuthAuditEvent) error {
	s.denied = append(s.denied, e)
	return nil
}

func (s *loginStore) consume(id string, gen int64, e cloudstore.AuthAuditEvent) error {
	s.attempts = append(s.attempts, e)
	if s.fail || id != s.account.PrincipalID || gen != s.account.Generation {
		return cloudstore.ErrDashboardCredentials
	}
	return nil
}

func (s *loginStore) ConsumeDashboardTemporary(_ context.Context, id string, gen int64, e cloudstore.AuthAuditEvent) error {
	if err := s.consume(id, gen, e); err != nil {
		return err
	}
	s.account.State = cloudstore.DashboardSetup
	s.account.Generation++
	return nil
}

func (s *loginStore) ConsumeDashboardTOTP(_ context.Context, id string, gen, step int64, e cloudstore.AuthAuditEvent) error {
	if err := s.consume(id, gen, e); err != nil {
		return err
	}
	s.account.LastStep = step
	return nil
}

func (s *loginStore) ConsumeDashboardBackup(_ context.Context, id string, gen int64, digest string, e cloudstore.AuthAuditEvent) error {
	if err := s.consume(id, gen, e); err != nil || digest != s.backup {
		return cloudstore.ErrDashboardCredentials
	}
	s.backup = ""
	return nil
}

func (s *loginStore) FinishDashboardSetup(_ context.Context, id string, gen int64, v cloudstore.VerifiedDashboardCredentials, e cloudstore.AuthAuditEvent) error {
	if err := s.consume(id, gen, e); err != nil {
		return err
	}
	s.verified = v
	s.account.State = cloudstore.DashboardActive
	return nil
}

func (s *loginStore) BootstrapDashboard(_ context.Context, p cloudstore.CreateHumanUserParams, bind func(string) (cloudstore.VerifiedDashboardCredentials, error), e cloudstore.AuthAuditEvent) (cloudstore.HumanUser, error) {
	s.attempts = append(s.attempts, e)
	v, err := bind("42")
	if err != nil || p.Username != "alice" || s.verified.PasswordVerifier != "" {
		return cloudstore.HumanUser{}, cloudstore.ErrAdminAlreadyExists
	}
	s.verified = v
	return cloudstore.HumanUser{PrincipalID: "42"}, nil
}

func loginFixture(t *testing.T, state string) (*DashboardAuthenticator, *loginStore) {
	t.Helper()
	verifier, err := HashPassword("original")
	if err != nil {
		t.Fatal(err)
	}
	s := &loginStore{account: cloudstore.DashboardCredentials{PrincipalID: "42", Username: "alice", Generation: 7, State: state, PasswordVerifier: verifier}}
	a, err := NewDashboardAuthenticator(s, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return time.Unix(59, 0) }
	return a, s
}

func checkDenied(t *testing.T, s *loginStore, err error, action, id string) {
	t.Helper()
	want := cloudstore.AuthAuditEvent{Action: action, ActorSource: "unauthenticated", TargetPrincipalID: id, Outcome: "denied", Metadata: map[string]any{"ip": dashboardIP.String()}}
	if err != errInvalidCredential || !reflect.DeepEqual(s.denied, []cloudstore.AuthAuditEvent{want}) {
		t.Fatal("expected generic denial and one secret-free audit")
	}
	s.denied = nil
}

func TestDashboardLoginFactors(t *testing.T) {
	a, s := loginFixture(t, cloudstore.DashboardActive)
	sealed, err := EncryptTOTPSecret(make([]byte, 32), "42", []byte(dashboardSeed))
	if err != nil {
		t.Fatal(err)
	}
	s.account.SealedSeed = sealed
	backup := GenerateBackupCode()
	s.backup = BackupCodeDigest(backup)
	for _, tc := range []struct {
		name, user, password, code, target string
		allow, consume                     bool
	}{
		{"unknown", "missing", "original", "287082", "", false, false},
		{"wrong password", "alice", "wrong", backup, "42", false, false},
		{"wrong TOTP", "alice", "original", "287083", "42", false, false},
		{"current TOTP", "alice", "original", "287082", "42", true, true},
		{"replay", "alice", "original", "287082", "42", false, false},
		{"backup", "alice", "original", backup, "42", true, true},
		{"spent backup", "alice", "original", backup, "42", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.attempts = nil
			got, err := a.Login(t.Context(), tc.user, tc.password, tc.code, dashboardIP)
			if tc.consume != (len(s.attempts) == 1) {
				t.Fatal("unexpected consumption attempts")
			}
			if !tc.allow {
				checkDenied(t, s, err, "dashboard.login", tc.target)
				if got != (DashboardLogin{}) {
					t.Fatal("denial returned a binding")
				}
				return
			}
			want := cloudstore.AuthAuditEvent{Action: "dashboard.login", ActorSource: "dashboard", ActorPrincipalID: "42", Metadata: map[string]any{"ip": dashboardIP.String()}}
			if err != nil || got.Setup != nil || got.Active == nil || *got.Active != (DashboardBinding{"42", 7}) || s.account.LastStep != 1 || len(s.denied) != 0 || !reflect.DeepEqual(s.attempts[0], want) {
				t.Fatal("expected audited active login")
			}
		})
	}
}

func TestDashboardLoginTemporary(t *testing.T) {
	a, s := loginFixture(t, cloudstore.DashboardTemporary)
	for _, fail := range []bool{true, false} {
		s.fail = fail
		got, err := a.Login(t.Context(), "alice", "original", "", dashboardIP)
		if fail {
			checkDenied(t, s, err, "recovery.start", "42")
			if got != (DashboardLogin{}) {
				t.Fatal("failed consume returned a binding")
			}
		} else if err != nil || got.Active != nil || got.Setup == nil || *got.Setup != (DashboardBinding{"42", 8}) || s.attempts[1].Action != "recovery.start" {
			t.Fatal("expected only the consumed generation's setup binding")
		}
	}
	got, err := a.Login(t.Context(), "alice", "original", "", dashboardIP)
	checkDenied(t, s, err, "recovery.start", "42")
	if got != (DashboardLogin{}) || len(s.attempts) != 2 {
		t.Fatal("reused temporary password")
	}
}

func TestDashboardLoginEnrollment(t *testing.T) {
	for _, action := range []string{"bootstrap.dashboard", "recovery.finish"} {
		t.Run(action, func(t *testing.T) {
			a, s := loginFixture(t, cloudstore.DashboardSetup)
			binding := DashboardBinding{"42", 7}
			target := "42"
			enroll := func(password, code string) ([]string, error) {
				if action == "bootstrap.dashboard" {
					return a.Bootstrap(t.Context(), "alice", password, []byte(dashboardSeed), code, dashboardIP)
				}
				return a.FinishSetup(t.Context(), binding, password, []byte(dashboardSeed), code, dashboardIP)
			}
			reject := func(password, code string) {
				t.Helper()
				codes, err := enroll(password, code)
				checkDenied(t, s, err, action, target)
				if codes != nil {
					t.Fatal("released codes on rejection")
				}
			}
			if action == "bootstrap.dashboard" {
				target = ""
			} else {
				reject("original", "287082")
				binding.Generation--
				reject("new", "287082")
				binding.Generation++
			}
			reject("new", "287083")
			reject("", "287082")
			if len(s.attempts) != 0 {
				t.Fatal("attempted invalid enrollment")
			}
			codes, err := enroll("new", "287082")
			v := s.verified
			if err != nil || len(codes) == 0 || len(codes) != len(v.BackupDigests) || v.LastStep != 1 || !VerifyPassword("new", v.PasswordVerifier) || s.attempts[0].Action != action {
				t.Fatal("invalid enrollment")
			}
			seed, err := DecryptTOTPSecret(make([]byte, 32), "42", v.SealedSeed)
			if err != nil || !bytes.Equal(seed, []byte(dashboardSeed)) {
				t.Fatal("seed not bound to principal")
			}
			for i, code := range codes {
				if BackupCodeDigest(code) != v.BackupDigests[i] {
					t.Fatal("backup code not usable")
				}
			}
			reject("new", "287082")
		})
	}
}
