package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	cloudauth "github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/charmbracelet/x/term"
)

const recoverAdminUsage = "engram cloud bootstrap recover-admin --username <name>"

type adminRecoveryStore interface {
	DashboardBootstrapped(context.Context) (bool, error)
	DashboardCredentialsByUsername(context.Context, string) (cloudstore.DashboardCredentials, error)
	SetDashboardTemporaryPassword(context.Context, string, string, bool, cloudstore.AuthAuditEvent) error
	InsertAuthAuditEvent(context.Context, cloudstore.AuthAuditEvent) error
	Close() error
}

var (
	openRecoveryStore    = func(cfg cloud.Config) (adminRecoveryStore, error) { return cloudstore.New(cfg) }
	recoveryIsTerminal   = term.IsTerminal
	recoveryReadPassword = term.ReadPassword
)

func bootstrapUsername(args []string) string {
	if len(args) != 2 || args[0] != "--username" || strings.HasPrefix(strings.TrimSpace(args[1]), "-") {
		return ""
	}
	return strings.TrimSpace(args[1])
}

func cmdCloudRecoverAdmin(args []string) {
	username := bootstrapUsername(args)
	if username == "" {
		fmt.Fprintln(os.Stderr, "usage:", recoverAdminUsage)
		exitFunc(1)
		return
	}
	if err := recoverAdmin(context.Background(), username); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		exitFunc(1)
		return
	}
	fmt.Println("Temporary password issued for one-time dashboard setup.")
}

func recoverAdmin(ctx context.Context, username string) error {
	fd := os.Stdin.Fd()
	if !recoveryIsTerminal(fd) {
		return errors.New("recover-admin requires an interactive terminal")
	}
	store, err := openRecoveryStore(cloud.ConfigFromEnv())
	if err != nil {
		return errors.New("cannot connect to cloud store")
	}
	defer func() { _ = store.Close() }()

	audit := cloudstore.AuthAuditEvent{ActorSource: "console", Action: "recovery.issue"}
	fail := func(outcome, message string) error {
		audit.Outcome = outcome
		if err := store.InsertAuthAuditEvent(ctx, audit); err != nil {
			fmt.Fprintln(os.Stderr, "warning: could not audit recovery attempt")
		}
		return errors.New(message)
	}
	const denied = "managed administrator recovery denied"
	const failed = "could not issue temporary password"
	ready, err := store.DashboardBootstrapped(ctx)
	if err != nil {
		return fail("error", failed)
	}
	if !ready {
		return fail("denied", denied)
	}
	user, err := store.DashboardCredentialsByUsername(ctx, username)
	if err != nil && !errors.Is(err, cloudstore.ErrDashboardCredentials) {
		return fail("error", failed)
	}
	audit.TargetPrincipalID = user.PrincipalID
	if err != nil || user.Role != cloudstore.PrincipalRoleAdmin {
		return fail("denied", denied)
	}

	verifier, err := readTemporaryVerifier(fd)
	if errors.Is(err, errPasswordMismatch) {
		return fail("denied", err.Error())
	}
	if err != nil {
		return fail("error", err.Error())
	}

	// The store rechecks the role under lock and commits the audit with the reset.
	audit.Outcome = "success"
	err = store.SetDashboardTemporaryPassword(ctx, user.PrincipalID, verifier, true, audit)
	if errors.Is(err, cloudstore.ErrDashboardCredentials) {
		return fail("denied", denied)
	}
	if err != nil {
		return fail("error", failed)
	}
	return nil
}

func readConsoleSecret(fd uintptr, prompt string) ([]byte, error) {
	fmt.Fprint(os.Stderr, prompt)
	value, err := recoveryReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	return value, err
}

var errPasswordMismatch = errors.New("enter matching non-empty passwords")

func readTemporaryVerifier(fd uintptr) (string, error) {
	password, err := readConsoleSecret(fd, "Temporary password: ")
	defer clear(password)
	if err != nil {
		return "", errors.New("cannot read temporary password")
	}
	confirmation, err := readConsoleSecret(fd, "Confirm temporary password: ")
	defer clear(confirmation)
	if err != nil {
		return "", errors.New("cannot read temporary password")
	}
	if len(password) == 0 || !bytes.Equal(password, confirmation) {
		return "", errPasswordMismatch
	}
	verifier, err := cloudauth.HashPassword(string(password))
	if err != nil {
		return "", errors.New("could not issue temporary password")
	}
	return verifier, nil
}
