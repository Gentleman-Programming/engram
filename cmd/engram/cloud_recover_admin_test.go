package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func TestRecoverAdminHelpScope(t *testing.T) {
	for _, command := range []string{"--help", "admin", "recover-token"} {
		t.Run(command, func(t *testing.T) {
			stubExitWithPanic(t)
			args := []string{"engram", "cloud", "bootstrap", command}
			if command != "--help" {
				args = append(args, "recover-admin", "--username", "alice")
			}
			withArgs(t, args...)
			out, stderr, status := captureOutputAndRecover(t, cmdCloudBootstrap)
			if command == "--help" {
				if status != nil || stderr != "" || !strings.Contains(out, recoverAdminUsage) {
					t.Fatalf("missing recovery help: %v %q %q", status, out, stderr)
				}
			} else if status != exitCode(1) || stderr != "error: unknown flag: recover-admin\n" || strings.Contains(out, "recover-admin") {
				t.Fatalf("changed legacy rejection: %v %q %q", status, out, stderr)
			}
		})
	}
}

func TestRecoverAdminRejectsArgumentsWithoutEcho(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing", nil},
		{"empty", []string{"--username", " "}},
		{"flag as username", []string{"--username", "--password=private"}},
		{"password flag", []string{"--username", "alice", "--password", "private"}},
		{"positional password", []string{"--username", "alice", "private"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, append([]string{"engram", "cloud", "bootstrap", "recover-admin"}, tc.args...)...)
			out, stderr, status := captureOutputAndRecover(t, cmdCloudBootstrap)
			if status != exitCode(1) || out != "" || stderr != "usage: engram cloud bootstrap recover-admin --username <name>\n" {
				t.Fatalf("unexpected result: status=%v stdout=%q stderr=%q", status, out, stderr)
			}
		})
	}
}

type recoveryStoreStub struct {
	marker      bool
	credentials cloudstore.DashboardCredentials
	writeErr    error
	writes      int
	audits      []cloudstore.AuthAuditEvent
}

func (s *recoveryStoreStub) Close() error { return nil }
func (s *recoveryStoreStub) DashboardBootstrapped(context.Context) (bool, error) {
	return s.marker, nil
}
func (s *recoveryStoreStub) DashboardCredentialsByUsername(_ context.Context, name string) (cloudstore.DashboardCredentials, error) {
	if name != s.credentials.Username {
		return cloudstore.DashboardCredentials{}, cloudstore.ErrDashboardCredentials
	}
	return s.credentials, nil
}
func (s *recoveryStoreStub) InsertAuthAuditEvent(_ context.Context, e cloudstore.AuthAuditEvent) error {
	s.audits = append(s.audits, e)
	return nil
}
func (s *recoveryStoreStub) SetDashboardTemporaryPassword(ctx context.Context, id, verifier string, adminOnly bool, e cloudstore.AuthAuditEvent) error {
	s.writes++
	if !adminOnly || id != "admin-id" {
		panic("unprotected or incorrect recovery target")
	}
	if s.writeErr != nil {
		return s.writeErr
	}
	s.credentials.PasswordVerifier = verifier
	return s.InsertAuthAuditEvent(ctx, e)
}

func TestRecoverAdminConsole(t *testing.T) {
	const prompts = "Temporary password: \nConfirm temporary password: \n"
	const denied = "error: managed administrator recovery denied\n"
	const failed = "error: could not issue temporary password\n"
	for _, tc := range []struct {
		name     string
		state    string
		input    []string
		writeErr error
		stderr   string
		outcome  string
		writes   int
	}{
		{"not a terminal", "", nil, nil, "error: recover-admin requires an interactive terminal\n", "", 0},
		{"no marker", "", nil, nil, denied, "denied", 0},
		{"unknown or disabled", "", nil, nil, denied, "denied", 0},
		{"member", "", nil, nil, denied, "denied", 0},
		{"empty", "active", []string{"", ""}, nil, prompts + "error: enter matching non-empty passwords\n", "denied", 0},
		{"mismatch", "active", []string{"private", "different"}, nil, prompts + "error: enter matching non-empty passwords\n", "denied", 0},
		{"read failure", "active", nil, nil, "Temporary password: \nerror: cannot read temporary password\n", "error", 0},
		{"demoted", "active", []string{"private", "private"}, cloudstore.ErrDashboardCredentials, prompts + denied, "denied", 1},
		{"audit failure", "active", []string{"private", "private"}, errors.New("private"), prompts + failed, "error", 1},
		{"issue", "active", []string{"private", "private"}, nil, prompts, "success", 1},
		{"reissue after setup expired", "setup", []string{"private", "private"}, nil, prompts, "success", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, "engram", "cloud", "bootstrap", "recover-admin", "--username", "alice")
			s := &recoveryStoreStub{marker: tc.name != "no marker", writeErr: tc.writeErr, credentials: cloudstore.DashboardCredentials{PrincipalID: "admin-id", Username: "alice", Role: cloudstore.PrincipalRoleAdmin, State: tc.state, PasswordVerifier: "old"}}
			target := "admin-id"
			switch tc.name {
			case "member":
				s.credentials.Role = "member"
			case "unknown or disabled":
				s.credentials.Username = "other"
				target = ""
			case "no marker":
				target = ""
			}
			oldOpen, oldTTY, oldRead := openRecoveryStore, recoveryIsTerminal, recoveryReadPassword
			t.Cleanup(func() { openRecoveryStore, recoveryIsTerminal, recoveryReadPassword = oldOpen, oldTTY, oldRead })
			recoveryIsTerminal = func(uintptr) bool { return tc.name != "not a terminal" }
			openRecoveryStore = func(cloud.Config) (adminRecoveryStore, error) {
				if tc.outcome == "" {
					t.Fatal("opened store without TTY")
				}
				return s, nil
			}
			input := tc.input
			recoveryReadPassword = func(uintptr) ([]byte, error) {
				if len(input) == 0 {
					return nil, errors.New("private")
				}
				v := input[0]
				input = input[1:]
				return []byte(v), nil
			}
			out, stderr, status := captureOutputAndRecover(t, cmdCloudBootstrap)
			var wantStatus any = exitCode(1)
			wantOut := ""
			if tc.outcome == "success" {
				wantStatus, wantOut = nil, "Temporary password issued for one-time dashboard setup.\n"
				if !cloudauth.VerifyPassword("private", s.credentials.PasswordVerifier) {
					t.Fatal("missing verifier")
				}
			} else if s.credentials.PasswordVerifier != "old" {
				t.Fatal("changed password on rejection")
			}
			if out != wantOut || stderr != tc.stderr || status != wantStatus || s.writes != tc.writes || len(input) != 0 {
				t.Fatalf("status=%v stdout=%q stderr=%q writes=%d unread=%d", status, out, stderr, s.writes, len(input))
			}
			if tc.outcome != "" && !reflect.DeepEqual(s.audits, []cloudstore.AuthAuditEvent{{ActorSource: "console", Action: "recovery.issue", TargetPrincipalID: target, Outcome: tc.outcome}}) {
				t.Fatal("wrong or unsafe audit")
			}
		})
	}
}
