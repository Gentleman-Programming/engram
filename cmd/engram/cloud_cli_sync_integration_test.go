package main

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func managedSyncClients(t *testing.T, handler http.Handler, laptop, desktop string) (afterRevoke, afterGrantRemoval func()) {
	t.Helper()
	binary := buildCompatibilityBinary(t)
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	cert := filepath.Join(t.TempDir(), "server.pem")
	public := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(cert, public, 0600); err != nil {
		t.Fatal(err)
	}
	client := func(token string) func(string, ...string) string {
		home := t.TempDir()
		return func(wantError string, args ...string) string {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), binary, args...)
			cmd.Dir = home
			cmd.Env = []string{
				"HOME=" + home, "ENGRAM_DATA_DIR=" + filepath.Join(home, "data"),
				"ENGRAM_NO_UPDATE_CHECK=1", "SSL_CERT_FILE=" + cert,
				"ENGRAM_CLOUD_SERVER=" + server.URL, "ENGRAM_CLOUD_TOKEN=" + token,
			}
			out, err := cmd.CombinedOutput()
			if strings.Contains(string(out), laptop) || strings.Contains(string(out), desktop) {
				t.Fatal("device token leaked in CLI output")
			}
			if wantError == "" {
				if err != nil {
					t.Fatalf("%v: %v", args, err)
				}
			} else if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), wantError) {
				status := regexp.MustCompile(`status [0-9]{3}\b`).Find(out)
				t.Fatalf("%v: expected exit 1 with %s, got %v (HTTP status in output: %q)", args, wantError, err, status)
			}
			return string(out)
		}
	}
	a, b := client(laptop), client(desktop)
	a("", "cloud", "enroll", "docs")
	b("", "cloud", "enroll", "docs")
	push := []string{"sync", "--cloud", "--project", "docs"}
	pull := append(push, "--import")
	a("", "save", "laptopnote", "Unique laptop content", "--project", "docs")
	a("", push...)
	b("", pull...)
	if got := strings.Count(b("", "search", "laptopnote", "--project", "docs"), "Unique laptop content"); got != 1 {
		t.Fatalf("desktop found %d copies of laptop memory, want 1", got)
	}
	b("", "save", "desktopnote", "Unique desktop content", "--project", "docs")
	b("", push...)
	a("", pull...)
	if got := strings.Count(a("", "search", "desktopnote", "--project", "docs"), "Unique desktop content"); got != 1 {
		t.Fatalf("laptop found %d copies of desktop memory, want 1", got)
	}
	return func() {
			a("", "save", "revokednote", "Rejected laptop content", "--project", "docs")
			a("status 401", push...)
			a("status 401", pull...)
			b("", pull...)
			if !strings.Contains(b("", "search", "revokednote", "--project", "docs"), "No memories found") {
				t.Fatal("desktop received revoked laptop memory")
			}
		}, func() {
			b("", "save", "blockednote", "Rejected desktop content", "--project", "docs")
			b("status 403", push...)
			b("status 403", pull...)
		}
}
