package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

// fakeLoginBroker listens on the broker socket of cfg and answers every
// request with status and body. The returned function gives the last
// request it received.
func fakeLoginBroker(t *testing.T, status int, body string) (store.Config, func() string) {
	t.Helper()
	cfg, dir, _ := brokerTestConfig(t)
	l, err := net.Listen("unix", broker.SocketPath(dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var mu sync.Mutex
	var got string
	go func() {
		_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") + " " + string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}()
	t.Setenv("ENGRAM_VAULT_SESSION", strings.Repeat("ab", 32))
	stubVaultTerminal(t, false)
	return cfg, func() string {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

const storageStateJSON = `{"cookies":[{"name":"sid","value":"abc","domain":"app.example.com","path":"/","expires":-1,"httpOnly":true,"secure":true,"sameSite":"Lax"}],"origins":[{"origin":"https://app.example.com","localStorage":[]}]}` + "\n"

func TestVaultLoginWritesTheStorageStateToStdout(t *testing.T) {
	cfg, got := fakeLoginBroker(t, http.StatusOK, storageStateJSON)

	stdout, stderr, code := runVaultCmd(t, cfg, "login", "app")
	if code != 0 || stderr != "" || stdout != storageStateJSON {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got() != "POST /v1/login Bearer "+strings.Repeat("ab", 32)+` {"entry":"app"}` {
		t.Fatalf("request = %q", got())
	}

	if _, _, code := runVaultCmd(t, cfg, "login", "app", "--show"); code != 0 || !strings.HasSuffix(got(), ` {"entry":"app","show":true}`) {
		t.Fatalf("--show: exit=%d request=%q", code, got())
	}
}

func TestVaultLoginFailedStdoutWriteExitsNonZero(t *testing.T) {
	cfg, _ := fakeLoginBroker(t, http.StatusOK, storageStateJSON)
	closed, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_ = closed.Close() // every write to it fails
	code := 0
	_, stderr := captureOutput(t, func() {
		captured := os.Stdout
		os.Stdout = closed
		defer func() { os.Stdout = captured }()
		code = vaultLogin(filepath.Join(cfg.DataDir, "vault"), []string{"app"})
	})
	if code != 1 || stderr != "engram vault: could not write the session to standard output\n" {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestVaultLoginFailuresGoToStderr(t *testing.T) {
	cfg, _ := fakeLoginBroker(t, http.StatusBadGateway, `{"error":"the login form posts to another origin"}`+"\n")
	stdout, stderr, code := runVaultCmd(t, cfg, "login", "app")
	if code != 1 || stdout != "" || stderr != "engram vault: the login form posts to another origin\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	cfg, _ = fakeLoginBroker(t, http.StatusOK, `{"cookies":[`)
	stdout, stderr, code = runVaultCmd(t, cfg, "login", "app")
	if code != 1 || stdout != "" || stderr != "engram vault: the broker gave an unreadable answer\n" {
		t.Fatalf("cut answer: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultLoginRefusedByTheBroker(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	if err := v.Put(vault.Entry{Name: "app", Kind: vault.KindWebLogin, Metadata: vault.Metadata{User: "qa", AllowedOrigin: "https://app.example.com"}, Secret: vault.NewSecret([]byte("web-pass-1"))}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	startTestBroker(t, dir, v)
	agentSession(t, cfg, "vps")
	stubVaultTerminal(t, false)
	for _, entry := range []string{"app", "vps", "missing"} {
		stdout, stderr, code := runVaultCmd(t, cfg, "login", entry)
		if code != 1 || stdout != "" || stderr != "engram vault: entry is not available to this session\n" {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", entry, code, stdout, stderr)
		}
	}
}

func TestVaultLoginUsage(t *testing.T) {
	cfg, _ := fakeLoginBroker(t, http.StatusOK, storageStateJSON)
	const usage = "engram vault: usage: engram vault login <entry> [--show]\n"
	for _, args := range [][]string{{"login"}, {"login", "app", "extra"}, {"login", "--show"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 2 || stdout != "" || stderr != usage {
			t.Errorf("%q: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	if _, stderr, code := runVaultCmd(t, cfg, "login", "app", "--shows"); code != 2 || !strings.Contains(stderr, "unknown option") {
		t.Errorf("unknown option: exit=%d stderr=%q", code, stderr)
	}
	t.Setenv("ENGRAM_VAULT_SESSION", "")
	if stdout, stderr, code := runVaultCmd(t, cfg, "login", "app"); code != 2 || stdout != "" || !strings.Contains(stderr, "ENGRAM_VAULT_SESSION is not set") {
		t.Fatalf("no token: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	usageText, _, _ := runVaultCmd(t, cfg, "--help")
	for _, want := range []string{"  login <entry> [--show]", "engram vault login staging-admin > state.json", "--login-path P"} {
		if !strings.Contains(usageText, want) {
			t.Fatalf("vault usage lacks %q", want)
		}
	}
	main, _ := captureOutput(t, printUsage)
	if !strings.Contains(main, "http <entry> <url>, login <entry>") {
		t.Fatalf("engram usage lacks the login command")
	}
}

func TestVaultAddWebLoginWithLoginPath(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	createTestVault(t, dir)
	stubVaultTerminal(t, true, testVaultPass, "hunter2-web")
	stdout, stderr, code := runVaultCmd(t, cfg, "add", "staging-admin", "--kind", "web-login", "--user", "qa@example.com",
		"--origin", "https://staging.example.com", "--login-path", "/auth/sign-in")
	if code != 0 || stderr != "" || stdout != "Added entry \"staging-admin\" (web-login).\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	entries := mustVaultList(t, openTestVault(t, dir, testVaultPass))
	want := vault.Metadata{User: "qa@example.com", AllowedOrigin: "https://staging.example.com", LoginPath: "/auth/sign-in"}
	if len(entries) != 1 || !reflect.DeepEqual(entries[0].Metadata, want) {
		t.Fatalf("entries = %+v", entries)
	}

	stubVaultTerminal(t, true, testVaultPass)
	stdout, _, code = runVaultCmd(t, cfg, "list")
	if code != 0 || stdout != "staging-admin  web-login  user=qa@example.com origin=https://staging.example.com login-path=/auth/sign-in  secret: yes\n" {
		t.Fatalf("list: exit=%d stdout=%q", code, stdout)
	}

	stubVaultTerminal(t, true, testVaultPass)
	_, stderr, code = runVaultCmd(t, cfg, "add", "vps", "--kind", "ssh-target", "--host", "10.0.0.1", "--user", "deco", "--login-path", "/x")
	if code != 1 || stderr != "engram vault: invalid entry: login_path: not used by this kind\n" {
		t.Fatalf("ssh-target with --login-path: exit=%d stderr=%q", code, stderr)
	}
}
