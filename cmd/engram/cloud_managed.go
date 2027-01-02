package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
)

func validateCloudAuthMode(cfg cloud.Config, token string, insecure bool) error {
	switch cfg.AuthMode {
	case cloud.AuthLegacy:
		return nil
	case cloud.AuthManaged:
	default:
		return fmt.Errorf("ENGRAM_CLOUD_AUTH_MODE must be legacy or managed")
	}
	// A nonblank value can parse to zero projects (e.g. commas only).
	if len(cfg.AllowedProjects) != 0 || strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_ALLOWED_PROJECTS")) != "" {
		return fmt.Errorf("managed mode forbids ENGRAM_CLOUD_ALLOWED_PROJECTS; use project grants")
	}
	if insecure || token != "" || cfg.AdminToken != "" {
		return fmt.Errorf("managed mode forbids ENGRAM_CLOUD_INSECURE_NO_AUTH, ENGRAM_CLOUD_TOKEN and ENGRAM_CLOUD_ADMIN")
	}
	if cloud.IsDefaultJWTSecret(cfg.JWTSecret) || len(cfg.JWTSecret) < 32 {
		return fmt.Errorf("managed mode requires a non-default ENGRAM_JWT_SECRET of at least 32 bytes")
	}
	if _, err := auth.NewManagedTokenHasher([]byte(cfg.TokenPepper)); err != nil {
		return fmt.Errorf("managed mode requires ENGRAM_CLOUD_TOKEN_PEPPER: %w", err)
	}
	if len(cfg.TOTPKey) != 32 {
		return fmt.Errorf("ENGRAM_CLOUD_TOTP_KEY must be 32 bytes encoded as standard base64")
	}
	raw, encoded := string(cfg.TOTPKey), base64.StdEncoding.EncodeToString(cfg.TOTPKey)
	if cfg.JWTSecret == cfg.TokenPepper || cfg.JWTSecret == raw || cfg.JWTSecret == encoded || cfg.TokenPepper == raw || cfg.TokenPepper == encoded {
		return fmt.Errorf("ENGRAM_JWT_SECRET, ENGRAM_CLOUD_TOKEN_PEPPER and ENGRAM_CLOUD_TOTP_KEY must be independent")
	}
	if bootstrap := cfg.BootstrapToken; bootstrap != "" {
		if len(bootstrap) < 32 || bootstrap == cfg.JWTSecret || bootstrap == cfg.TokenPepper || bootstrap == raw || bootstrap == encoded {
			return fmt.Errorf("ENGRAM_CLOUD_BOOTSTRAP_TOKEN must be an independent secret of at least 32 bytes")
		}
	}
	return nil
}

type cloudStartupStore interface {
	DashboardBootstrapped(context.Context) (bool, error)
	PreparedDashboardAdmin(context.Context) (string, error)
	ListPrincipals(context.Context) ([]cloudstore.Principal, error)
}

// Check the durable marker on every startup, including insecure legacy starts
// and restarts covered by a startup receipt. Account deletion cannot reset it.
func checkCloudBootstrap(ctx context.Context, cs cloudStartupStore, cfg *cloud.Config) error {
	done, err := cs.DashboardBootstrapped(ctx)
	if err != nil {
		return fmt.Errorf("check cloud dashboard bootstrap: %w", err)
	}
	if done {
		if cfg.AuthMode != cloud.AuthManaged {
			return fmt.Errorf("dashboard enrollment completed: ENGRAM_CLOUD_AUTH_MODE=managed required")
		}
		cfg.BootstrapToken = "" // Never install a bootstrap credential after enrollment.
		return nil
	}
	if cfg.AuthMode == cloud.AuthManaged {
		prepared, err := cs.PreparedDashboardAdmin(ctx)
		if err != nil {
			return fmt.Errorf("check prepared dashboard administrator: %w", err)
		}
		if prepared != "" {
			if cfg.BootstrapToken != "" {
				return fmt.Errorf("prepared administrator requires ENGRAM_CLOUD_BOOTSTRAP_TOKEN to be unset")
			}
			return nil
		}
		if cfg.BootstrapToken == "" {
			return fmt.Errorf("initial managed setup requires ENGRAM_CLOUD_BOOTSTRAP_TOKEN")
		}
		principals, err := cs.ListPrincipals(ctx)
		if err != nil {
			return fmt.Errorf("check existing administrators: %w", err)
		}
		for _, p := range principals {
			if p.Role == cloudstore.PrincipalRoleAdmin {
				return fmt.Errorf("managed bootstrap unavailable: administrator already exists")
			}
		}
	}
	return nil
}
