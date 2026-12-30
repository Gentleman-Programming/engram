package cloud

import (
	"encoding/base64"
	"os"
	"strconv"
	"strings"
)

type AuthMode uint8

const (
	AuthLegacy AuthMode = iota // Preserve existing installations and zero-value configs.
	AuthManaged
	authInvalid
)

type Config struct {
	AuthMode         AuthMode
	TOTPKey          []byte
	BootstrapToken   string
	DSN              string
	JWTSecret        string
	CORSOrigins      []string
	MaxPool          int
	Port             int
	BindHost         string
	AdminToken       string
	AllowedProjects  []string
	MaxPushBodyBytes int64
	// StartupReceiptDir opts in to a startup proof cache in a private
	// directory. The audit feed is provisioned separately.
	StartupReceiptDir string
	// TokenPepper is the dedicated secret used to hash managed cloud tokens
	// (see internal/cloud/auth.ManagedTokenHasher). It MUST be distinct from
	// JWTSecret so rotating the dashboard/session signing secret does not
	// implicitly rotate or invalidate stored managed token verifiers.
	TokenPepper string
}

const DefaultJWTSecret = "engram-dev-jwt-secret-for-local-smoke-1234"
const DefaultMaxPushBodyBytes int64 = 8 * 1024 * 1024

func DefaultConfig() Config {
	return Config{
		DSN:              "postgres://engram:engram_dev@localhost:5433/engram_cloud?sslmode=disable",
		JWTSecret:        DefaultJWTSecret,
		CORSOrigins:      []string{"*"},
		MaxPool:          10,
		Port:             8080,
		BindHost:         "127.0.0.1",
		MaxPushBodyBytes: DefaultMaxPushBodyBytes,
	}
}

func IsDefaultJWTSecret(secret string) bool {
	return strings.TrimSpace(secret) == DefaultJWTSecret
}

func ConfigFromEnv() Config {
	cfg := DefaultConfig()
	if mode, ok := os.LookupEnv("ENGRAM_CLOUD_AUTH_MODE"); ok {
		switch strings.TrimSpace(mode) {
		case "legacy":
		case "managed":
			cfg.AuthMode = AuthManaged
			cfg.BootstrapToken = strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_BOOTSTRAP_TOKEN"))
			if key, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_TOTP_KEY"))); err == nil {
				cfg.TOTPKey = key
			}
		default:
			cfg.AuthMode = authInvalid
		}
	}
	cfg.StartupReceiptDir = strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_STARTUP_RECEIPT_DIR"))
	if v := strings.TrimSpace(os.Getenv("ENGRAM_DATABASE_URL")); v != "" {
		cfg.DSN = v
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_JWT_SECRET")); v != "" {
		cfg.JWTSecret = v
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_ADMIN")); v != "" {
		cfg.AdminToken = v
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_TOKEN_PEPPER")); v != "" {
		cfg.TokenPepper = v
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Port = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_HOST")); v != "" {
		cfg.BindHost = v
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_MAX_PUSH_BYTES")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			cfg.MaxPushBodyBytes = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_ALLOWED_PROJECTS")); v != "" {
		parts := strings.Split(v, ",")
		projects := make([]string, 0, len(parts))
		seen := make(map[string]struct{})
		for _, part := range parts {
			project := strings.TrimSpace(part)
			if project == "" {
				continue
			}
			if _, ok := seen[project]; ok {
				continue
			}
			seen[project] = struct{}{}
			projects = append(projects, project)
		}
		cfg.AllowedProjects = projects
	}
	return cfg
}
