package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

type dashboardMigrationStore interface {
	auth.DashboardLoginStore
	PrepareDashboardAdmin(context.Context, string, string) error
	PreparedDashboardAdmin(context.Context) (string, error)
	CommitDashboardMigration(context.Context, string, int64) error
}

func cmdCloudMigration(command string, args []string) {
	username := bootstrapUsername(args)
	if username == "" {
		fmt.Fprintf(os.Stderr, "usage: engram cloud bootstrap %s --username <name>\n", command)
		exitFunc(1)
		return
	}
	if err := runCloudMigration(context.Background(), command, username); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		exitFunc(1)
		return
	}
	if command == "prepare-admin" {
		fmt.Println("Administrator prepared for one-time dashboard setup. Migration not committed.")
	} else {
		fmt.Println("Managed migration committed. Legacy startup is disabled.")
	}
}

func runCloudMigration(ctx context.Context, command, username string) error {
	cfg := cloud.ConfigFromEnv()
	token := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_TOKEN"))
	if cfg.AuthMode != cloud.AuthManaged || cfg.BootstrapToken != "" || validateCloudAuthMode(cfg, token, envBool("ENGRAM_CLOUD_INSECURE_NO_AUTH")) != nil {
		return errors.New("migration requires valid managed configuration without a bootstrap token")
	}
	fd := os.Stdin.Fd()
	if !recoveryIsTerminal(fd) {
		return fmt.Errorf("%s requires an interactive terminal", command)
	}
	db, err := newCloudBootstrapStore(cfg)
	if err != nil {
		return errors.New("cannot connect to cloud store")
	}
	defer func() { _ = db.Close() }()
	store, ok := db.(dashboardMigrationStore)
	if !ok {
		return errors.New("cloud store does not support dashboard migration")
	}
	if command == "prepare-admin" {
		verifier, err := readTemporaryVerifier(fd)
		if err != nil {
			return err
		}
		if err := store.PrepareDashboardAdmin(ctx, username, verifier); err != nil {
			return errors.New("could not prepare administrator")
		}
		return nil
	}

	denied := errors.New("managed migration denied")
	prepared, err := store.PreparedDashboardAdmin(ctx)
	if err != nil || prepared != username {
		return denied
	}
	password, err := readConsoleSecret(fd, "Dashboard password: ")
	defer clear(password)
	if err != nil || len(password) == 0 {
		return denied
	}
	code, err := readConsoleSecret(fd, "Fresh six-digit TOTP: ")
	defer clear(code)
	// Login interprets other lengths as backup codes. Never spend one here.
	if err != nil || len(code) != 6 {
		return denied
	}
	for _, digit := range code {
		if digit < '0' || digit > '9' {
			return denied
		}
	}
	authenticator, err := auth.NewDashboardAuthenticator(migrationLogin{store}, cfg.TOTPKey)
	if err != nil {
		return denied
	}
	login, err := authenticator.Login(ctx, username, string(password), string(code), netip.Addr{})
	if err != nil || login.Active == nil {
		return denied
	}
	if err := store.CommitDashboardMigration(ctx, login.Active.PrincipalID, login.Active.Generation); err != nil {
		return errors.New("could not commit managed migration")
	}
	return nil
}

// Login normally consumes a temporary password to start setup. Only the web
// enrollment flow can complete that setup, so reject it without consuming it.
type migrationLogin struct{ auth.DashboardLoginStore }

func (migrationLogin) ConsumeDashboardTemporary(context.Context, string, int64, cloudstore.AuthAuditEvent) error {
	return cloudstore.ErrDashboardCredentials
}
