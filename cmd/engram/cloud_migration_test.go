package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type migrationStub struct {
	cloudBootstrapStore
	auth.DashboardLoginStore
	prepared, verifier        string
	credentials               cloudstore.DashboardCredentials
	logins, consumed, commits int
	writeErr                  error
}

func (*migrationStub) Close() error { return nil }
func (s *migrationStub) PrepareDashboardAdmin(_ context.Context, name, verifier string) error {
	if s.writeErr == nil {
		s.prepared, s.verifier = name, verifier
	}
	return s.writeErr
}
func (s *migrationStub) PreparedDashboardAdmin(context.Context) (string, error) {
	return s.prepared, nil
}
func (s *migrationStub) DashboardCredentialsByUsername(_ context.Context, name string) (cloudstore.DashboardCredentials, error) {
	s.logins++
	if name != s.prepared {
		panic("wrong login target")
	}
	return s.credentials, nil
}
func (*migrationStub) InsertAuthAuditEvent(context.Context, cloudstore.AuthAuditEvent) error {
	return nil
}
func (s *migrationStub) ConsumeDashboardTOTP(_ context.Context, id string, gen, step int64, _ cloudstore.AuthAuditEvent) error {
	if id != "id" || gen != 9 || step <= s.credentials.LastStep {
		panic("invalid TOTP consumption")
	}
	s.consumed++
	s.credentials.LastStep = step
	return nil
}
func (s *migrationStub) CommitDashboardMigration(_ context.Context, id string, gen int64) error {
	if id != "id" || gen != 9 || s.consumed != 1 {
		panic("missing authenticated binding")
	}
	s.commits++
	return s.writeErr
}

func migrationConsole(t *testing.T, s *migrationStub, input ...string) {
	t.Helper()
	managedCloudEnv(t)
	t.Setenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN", "")
	oldOpen, oldTTY, oldRead := newCloudBootstrapStore, recoveryIsTerminal, recoveryReadPassword
	t.Cleanup(func() { newCloudBootstrapStore, recoveryIsTerminal, recoveryReadPassword = oldOpen, oldTTY, oldRead })
	newCloudBootstrapStore = func(cloud.Config) (cloudBootstrapStore, error) {
		if s == nil {
			panic("unexpected DB access")
		}
		return s, nil
	}
	recoveryIsTerminal = func(uintptr) bool { return true }
	recoveryReadPassword = func(uintptr) ([]byte, error) {
		if len(input) == 0 {
			return nil, errors.New("private")
		}
		v := input[0]
		input = input[1:]
		return []byte(v), nil
	}
	stubExitWithPanic(t)
}

func checkMigration(t *testing.T, out, stderr string, args ...string) {
	t.Helper()
	withArgs(t, append([]string{"engram", "cloud", "bootstrap"}, args...)...)
	stdout, errout, status := captureOutputAndRecover(t, cmdCloudBootstrap)
	var want any = exitCode(1)
	if out != "" {
		want = nil
	}
	if status != want || stdout != out || errout != stderr {
		t.Fatalf("status=%v stdout=%q stderr=%q", status, stdout, errout)
	}
}

func TestCloudMigrationGuards(t *testing.T) {
	for _, cmd := range []string{"prepare-admin", "commit-managed"} {
		t.Run(cmd, func(t *testing.T) {
			migrationConsole(t, nil)
			for _, args := range [][]string{{cmd}, {cmd, "--username", "--password=private"}, {cmd, "--username", "alice", "private"}} {
				checkMigration(t, "", "usage: engram cloud bootstrap "+cmd+" --username <name>\n", args...)
			}
			for key, value := range map[string]string{
				"ENGRAM_CLOUD_AUTH_MODE":        "legacy",
				"ENGRAM_CLOUD_TOKEN":            "private",
				"ENGRAM_CLOUD_ADMIN":            "private",
				"ENGRAM_CLOUD_INSECURE_NO_AUTH": "1",
				"ENGRAM_CLOUD_BOOTSTRAP_TOKEN":  managedBootstrapToken,
				"ENGRAM_CLOUD_TOTP_KEY":         "private",
				"ENGRAM_CLOUD_TOKEN_PEPPER":     "",
				"ENGRAM_JWT_SECRET":             "",
			} {
				t.Run(key, func(t *testing.T) {
					t.Setenv(key, value)
					checkMigration(t, "", "error: migration requires valid managed configuration without a bootstrap token\n", cmd, "--username", "alice")
				})
			}
			recoveryIsTerminal = func(uintptr) bool { return false }
			checkMigration(t, "", "error: "+cmd+" requires an interactive terminal\n", cmd, "--username", "alice")
		})
	}
}

func TestPrepareAdmin(t *testing.T) {
	const prompts = "Temporary password: \nConfirm temporary password: \n"
	for _, tc := range []struct{ name, confirm, out, err string }{
		{"mismatch", "wrong", "", "error: enter matching non-empty passwords\n"},
		{"store failure", "private", "", "error: could not prepare administrator\n"},
		{"prepared", "private", "Administrator prepared for one-time dashboard setup. Migration not committed.\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &migrationStub{}
			if tc.name == "store failure" {
				s.writeErr = errors.New("private")
			}
			migrationConsole(t, s, "private", tc.confirm)
			checkMigration(t, tc.out, prompts+tc.err, "prepare-admin", "--username", "alice")
			if tc.out != "" {
				if s.prepared != "alice" || !auth.VerifyPassword("private", s.verifier) {
					t.Fatal("wrong preparation")
				}
			} else if s.prepared != "" || s.verifier != "" {
				t.Fatal("prepared after rejection")
			}
			if s.logins != 0 || s.commits != 0 {
				t.Fatal("unexpected login or commit")
			}
		})
	}
}

func TestCommitManaged(t *testing.T) {
	const prompts = "Dashboard password: \nFresh six-digit TOTP: \n"
	const denied = "error: managed migration denied\n"
	verifier, err := auth.HashPassword("private")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, out, stderr string
		logins, commits   int
	}{
		{"different admin", "", denied, 0, 0},
		{"backup", "", prompts + denied, 0, 0},
		{"non-digit", "", prompts + denied, 0, 0},
		{"temporary", "", prompts + denied, 1, 0},
		{"setup", "", prompts + denied, 1, 0},
		{"wrong password", "", prompts + denied, 1, 0},
		{"replay", "", prompts + denied, 1, 0},
		{"stale binding", "", prompts + "error: could not commit managed migration\n", 1, 1},
		{"active", "Managed migration committed. Legacy startup is disabled.\n", prompts, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &migrationStub{prepared: "alice", credentials: cloudstore.DashboardCredentials{
					PrincipalID: "id", Username: "alice", Role: cloudstore.PrincipalRoleAdmin,
					Generation: 9, State: cloudstore.DashboardActive, PasswordVerifier: verifier,
				}}
				seed := auth.GenerateTOTPSecret()
				step := time.Now().Unix() / 30
				mac := hmac.New(sha1.New, seed)
				mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
				h := mac.Sum(nil)
				code := fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[h[19]&15:])&0x7fffffff)%1000000)
				password := "private"
				switch tc.name {
				case "different admin":
					s.prepared = "bob"
				case "backup":
					code = auth.GenerateBackupCode()
				case "non-digit":
					code = "12345a"
				case "temporary":
					s.credentials.State = cloudstore.DashboardTemporary
				case "setup":
					s.credentials.State = cloudstore.DashboardSetup
				case "wrong password":
					password = "wrong"
				case "replay":
					s.credentials.LastStep = step
				case "stale binding":
					s.writeErr = errors.New("private")
				}
				migrationConsole(t, s, password, code)
				sealed, err := auth.EncryptTOTPSecret(cloud.ConfigFromEnv().TOTPKey, "id", seed)
				if err != nil {
					t.Fatal(err)
				}
				s.credentials.SealedSeed = sealed
				checkMigration(t, tc.out, tc.stderr, "commit-managed", "--username", "alice")
				if s.logins != tc.logins || s.commits != tc.commits || s.consumed != tc.commits {
					t.Fatalf("logins=%d commits=%d consumed=%d", s.logins, s.commits, s.consumed)
				}
			})
		})
	}
}

func TestCloudMigrationHelp(t *testing.T) {
	migrationConsole(t, nil)
	withArgs(t, "engram", "cloud", "bootstrap", "--help")
	out, stderr, status := captureOutputAndRecover(t, cmdCloudBootstrap)
	if status != nil || stderr != "" || !strings.Contains(out, "prepare-admin --username <name>") || !strings.Contains(out, "commit-managed --username <name>") {
		t.Fatal("missing migration help")
	}
}
