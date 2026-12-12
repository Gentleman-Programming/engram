package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	versioncheck "github.com/Gentleman-Programming/engram/v3/internal/version"
)

const (
	testVaultPass    = "correct horse battery staple"
	testVaultNewPass = "tr0ub4dor and three"
)

// vaultPromptStub replaces the terminal seams. It answers prompts in order and
// keeps every slice it handed out so tests can check they were zeroed.
type vaultPromptStub struct {
	prompts []string
	handed  [][]byte
}

func stubVaultTerminal(t *testing.T, isTerminal bool, answers ...string) *vaultPromptStub {
	t.Helper()
	stub := &vaultPromptStub{}
	oldIsTerminal, oldPrompt := vaultStdinIsTerminal, vaultPrompt
	vaultStdinIsTerminal = func() bool { return isTerminal }
	vaultPrompt = func(prompt string) ([]byte, error) {
		stub.prompts = append(stub.prompts, prompt)
		if len(answers) == 0 {
			return nil, errors.New("test: no more prompt answers")
		}
		b := []byte(answers[0])
		answers = answers[1:]
		stub.handed = append(stub.handed, b)
		return b, nil
	}
	t.Cleanup(func() { vaultStdinIsTerminal, vaultPrompt = oldIsTerminal, oldPrompt })
	return stub
}

func (s *vaultPromptStub) assertZeroed(t *testing.T) {
	t.Helper()
	for i, b := range s.handed {
		for _, c := range b {
			if c != 0 {
				t.Fatalf("prompt answer %d (%q) was not zeroed after use", i, s.prompts[i])
			}
		}
	}
}

func vaultTestConfig(t *testing.T) (store.Config, string) {
	t.Helper()
	cfg := store.Config{DataDir: t.TempDir()}
	return cfg, filepath.Join(cfg.DataDir, "vault")
}

func createTestVault(t *testing.T, dir string) *vault.Vault {
	t.Helper()
	v, err := vault.Create(dir, testVaultPass)
	if err != nil {
		t.Fatalf("create vault: %v", err)
	}
	return v
}

func runVaultCmd(t *testing.T, cfg store.Config, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	withArgs(t, append([]string{"engram", "vault"}, args...)...)
	stubExitWithPanic(t)
	stdout, stderr, recovered := captureDrainedAndRecover(t, func() { cmdVault(cfg) })
	switch r := recovered.(type) {
	case nil:
		return stdout, stderr, 0
	case exitCode:
		return stdout, stderr, int(r)
	default:
		t.Fatalf("cmdVault panicked: %v", recovered)
		return "", "", -1
	}
}

// captureDrainedAndRecover drains stdout and stderr while fn runs, so output
// larger than a pipe buffer (the full usage text) cannot block, and recovers
// the exit panic installed by stubExitWithPanic.
func captureDrainedAndRecover(t *testing.T, fn func()) (stdout, stderr string, recovered any) {
	t.Helper()
	stdout, stderr = captureOutput(t, func() {
		defer func() { recovered = recover() }()
		fn()
	})
	return stdout, stderr, recovered
}

func openTestVault(t *testing.T, dir, pass string) *vault.Vault {
	t.Helper()
	v, err := vault.Open(dir, pass)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	return v
}

func secretOf(t *testing.T, v *vault.Vault, name string) string {
	t.Helper()
	var got string
	if err := v.Use(name, func(secret []byte) error { got = string(secret); return nil }); err != nil {
		t.Fatalf("use %s: %v", name, err)
	}
	return got
}

func vaultFileExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, vault.FileName))
	return err == nil
}

func TestVaultInitCreatesVaultThatOpensWithTypedPassphrase(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	stub := stubVaultTerminal(t, true, testVaultPass, testVaultPass)

	stdout, stderr, code := runVaultCmd(t, cfg, "init")

	if code != 0 || stderr != "" {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "Vault created in "+dir) {
		t.Fatalf("stdout = %q", stdout)
	}
	if strings.Contains(stdout, testVaultPass) {
		t.Fatalf("stdout leaks the passphrase: %q", stdout)
	}
	if len(stub.prompts) != 2 {
		t.Fatalf("prompts = %q, want two", stub.prompts)
	}
	openTestVault(t, dir, testVaultPass)
	stub.assertZeroed(t)
}

func TestVaultInitRejectsBadPassphraseAndCreatesNothing(t *testing.T) {
	cases := []struct {
		name    string
		answers []string
		stderr  string
	}{
		{name: "mismatch", answers: []string{testVaultPass, testVaultNewPass}, stderr: "engram vault: passphrases do not match; nothing was changed\n"},
		{name: "empty", answers: []string{"", ""}, stderr: "engram vault: passphrase must not be empty\n"},
		{name: "short", answers: []string{"elevenchars", "elevenchars"}, stderr: "engram vault: passphrase must have at least 12 characters; several unrelated words work well\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := vaultTestConfig(t)
			stub := stubVaultTerminal(t, true, tc.answers...)

			stdout, stderr, code := runVaultCmd(t, cfg, "init")

			if code != 1 || stderr != tc.stderr || stdout != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("vault directory must not exist; stat err = %v", err)
			}
			stub.assertZeroed(t)
		})
	}
}

func TestVaultAddStoresEachKind(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		answers    []string
		wantKind   vault.Kind
		wantMeta   vault.Metadata
		wantSecret string
	}{
		{
			name:     "ssh target without key",
			args:     []string{"add", "vps", "--kind", "ssh-target", "--host", "100.64.0.1", "--port", "2222", "--user", "deploy"},
			answers:  []string{testVaultPass},
			wantKind: vault.KindSSHTarget,
			wantMeta: vault.Metadata{Host: "100.64.0.1", Port: 2222, User: "deploy"},
		},
		{
			name:       "ssh target with key",
			args:       []string{"add", "vps-key", "--kind=ssh-target", "--host=vps.example.com", "--user=root", "--secret"},
			answers:    []string{testVaultPass, "-----BEGIN KEY----- abc"},
			wantKind:   vault.KindSSHTarget,
			wantMeta:   vault.Metadata{Host: "vps.example.com", User: "root"},
			wantSecret: "-----BEGIN KEY----- abc",
		},
		{
			name:       "http credential",
			args:       []string{"add", "github-api", "--kind", "http-credential", "--allow-host", "api.github.com", "--allow-host", "uploads.github.com", "--header", "Authorization: Bearer {secret}"},
			answers:    []string{testVaultPass, "ghp_tokenvalue123"},
			wantKind:   vault.KindHTTPCredential,
			wantMeta:   vault.Metadata{AllowedHosts: []string{"api.github.com", "uploads.github.com"}, HeaderTemplate: "Authorization: Bearer {secret}"},
			wantSecret: "ghp_tokenvalue123",
		},
		{
			name:       "web login",
			args:       []string{"add", "staging-admin", "--kind", "web-login", "--user", "qa@example.com", "--origin", "https://staging.example.com"},
			answers:    []string{testVaultPass, "hunter2-web"},
			wantKind:   vault.KindWebLogin,
			wantMeta:   vault.Metadata{User: "qa@example.com", AllowedOrigin: "https://staging.example.com"},
			wantSecret: "hunter2-web",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := vaultTestConfig(t)
			createTestVault(t, dir)
			stub := stubVaultTerminal(t, true, tc.answers...)

			stdout, stderr, code := runVaultCmd(t, cfg, tc.args...)

			if code != 0 || stderr != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			name := tc.args[1]
			if stdout != "Added entry \""+name+"\" ("+string(tc.wantKind)+").\n" {
				t.Fatalf("stdout = %q", stdout)
			}
			if len(stub.prompts) != len(tc.answers) {
				t.Fatalf("prompts = %q, want %d", stub.prompts, len(tc.answers))
			}
			v := openTestVault(t, dir, testVaultPass)
			entries := mustVaultList(t, v)
			if len(entries) != 1 {
				t.Fatalf("entries = %+v", entries)
			}
			want := vault.EntryInfo{Name: name, Kind: tc.wantKind, Metadata: tc.wantMeta, HasSecret: tc.wantSecret != ""}
			if !reflect.DeepEqual(entries[0], want) {
				t.Fatalf("entry = %+v, want %+v", entries[0], want)
			}
			if got := secretOf(t, v, name); got != tc.wantSecret {
				t.Fatalf("secret mismatch: got %d bytes, want %d", len(got), len(tc.wantSecret))
			}
			stub.assertZeroed(t)
		})
	}
}

func TestVaultAddExistingNameRequiresReplace(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	v := createTestVault(t, dir)
	if err := v.Put(vault.Entry{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "old.example.com", User: "old"}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	args := []string{"add", "vps", "--kind", "ssh-target", "--host", "new.example.com", "--user", "new"}

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, args...)
	if code != 1 || stdout != "" || stderr != "engram vault: entry \"vps\" already exists; use --replace to overwrite it\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got := mustVaultList(t, openTestVault(t, dir, testVaultPass))[0].Metadata.Host; got != "old.example.com" {
		t.Fatalf("host = %q, entry must be unchanged", got)
	}

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code = runVaultCmd(t, cfg, append(args, "--replace")...)
	if code != 0 || stderr != "" || stdout != "Replaced entry \"vps\" (ssh-target).\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got := mustVaultList(t, openTestVault(t, dir, testVaultPass))[0].Metadata; got.Host != "new.example.com" || got.User != "new" {
		t.Fatalf("metadata = %+v, want replaced", got)
	}
}

func TestVaultListShowsMetadataWithoutValues(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	v := createTestVault(t, dir)
	const apiSecret, webSecret = "sk-live-0123456789", "web-pass-987"
	for _, e := range []vault.Entry{
		{Name: "api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "X-Api-Key: {secret}"}, Secret: vault.NewSecret([]byte(apiSecret))},
		{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "10.0.0.5", Port: 22, User: "deco"}},
		{Name: "web", Kind: vault.KindWebLogin, Metadata: vault.Metadata{User: "admin", AllowedOrigin: "https://app.example.com"}, Secret: vault.NewSecret([]byte(webSecret))},
	} {
		if err := v.Put(e); err != nil {
			t.Fatalf("seed %s: %v", e.Name, err)
		}
	}
	stubVaultTerminal(t, true, testVaultPass)

	stdout, stderr, code := runVaultCmd(t, cfg, "list")

	if code != 0 || stderr != "" {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	want := "api  http-credential  allow-host=api.example.com header=\"X-Api-Key: {secret}\"  secret: yes\n" +
		"vps  ssh-target  host=10.0.0.5 port=22 user=deco  secret: no\n" +
		"web  web-login  user=admin origin=https://app.example.com  secret: yes\n"
	if stdout != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", stdout, want)
	}
	for _, s := range []string{apiSecret, webSecret, testVaultPass} {
		if strings.Contains(stdout+stderr, s) {
			t.Fatalf("output contains a secret or the passphrase")
		}
	}
}

func TestVaultListEmptyVault(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	createTestVault(t, dir)
	stubVaultTerminal(t, true, testVaultPass)

	stdout, stderr, code := runVaultCmd(t, cfg, "list")

	if code != 0 || stderr != "" || stdout != "The vault has no entries.\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultRemoveDeletesEntry(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	v := createTestVault(t, dir)
	if err := v.Put(vault.Entry{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "h", User: "u"}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	stubVaultTerminal(t, true, testVaultPass)

	stdout, stderr, code := runVaultCmd(t, cfg, "remove", "vps")

	if code != 0 || stderr != "" || stdout != "Removed entry \"vps\".\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if entries := mustVaultList(t, openTestVault(t, dir, testVaultPass)); len(entries) != 0 {
		t.Fatalf("entries = %+v, want none", entries)
	}

	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code = runVaultCmd(t, cfg, "remove", "vps")
	if code != 1 || stdout != "" || stderr != "engram vault: entry not found\n" {
		t.Fatalf("missing entry: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultPassphraseChange(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	createTestVault(t, dir)
	stub := stubVaultTerminal(t, true, testVaultPass, testVaultNewPass, testVaultNewPass)

	stdout, stderr, code := runVaultCmd(t, cfg, "passphrase")

	if code != 0 || stderr != "" || stdout != "Passphrase changed.\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := vault.Open(dir, testVaultPass); !errors.Is(err, vault.ErrWrongPassphrase) {
		t.Fatalf("old passphrase: err = %v, want wrong passphrase", err)
	}
	openTestVault(t, dir, testVaultNewPass)
	stub.assertZeroed(t)

	stubVaultTerminal(t, true, testVaultNewPass, testVaultPass, "something else")
	stdout, stderr, code = runVaultCmd(t, cfg, "passphrase")
	if code != 1 || stdout != "" || stderr != "engram vault: passphrases do not match; nothing was changed\n" {
		t.Fatalf("mismatch: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	openTestVault(t, dir, testVaultNewPass)
}

func TestVaultWrongPassphrase(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	createTestVault(t, dir)
	stubVaultTerminal(t, true, "not the passphrase")

	stdout, stderr, code := runVaultCmd(t, cfg, "list")

	if code != 1 || stdout != "" || stderr != "engram vault: wrong passphrase\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultMissingVault(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	stubVaultTerminal(t, true, testVaultPass)

	stdout, stderr, code := runVaultCmd(t, cfg, "list")

	if code != 1 || stdout != "" || stderr != "engram vault: no vault found; run \"engram vault init\"\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a missing vault must not be created; stat err = %v", err)
	}
}

func TestVaultNonTerminalStdinFailsBeforePrompting(t *testing.T) {
	const want = "engram vault: this command needs an interactive terminal; secrets are never read from arguments, pipes or environment variables\n"
	for _, args := range [][]string{
		{"init"},
		{"add", "vps", "--kind", "ssh-target", "--host", "h", "--user", "u"},
		{"list"},
		{"remove", "vps"},
		{"passphrase"},
	} {
		t.Run(args[0], func(t *testing.T) {
			cfg, dir := vaultTestConfig(t)
			if args[0] != "init" {
				createTestVault(t, dir)
			}
			stub := stubVaultTerminal(t, false, testVaultPass, testVaultPass, testVaultPass)

			stdout, stderr, code := runVaultCmd(t, cfg, args...)

			if code != 2 || stdout != "" || stderr != want {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if len(stub.prompts) != 0 {
				t.Fatalf("prompt was called: %q", stub.prompts)
			}
			if args[0] == "init" && vaultFileExists(dir) {
				t.Fatalf("init without a terminal created a vault")
			}
		})
	}
}

func TestVaultUsageAndUnknownSubcommand(t *testing.T) {
	for _, args := range [][]string{{}, {"--help"}, {"help"}, {"add", "--help"}} {
		t.Run("usage "+strings.Join(args, " "), func(t *testing.T) {
			cfg, _ := vaultTestConfig(t)
			stub := stubVaultTerminal(t, true)
			stdout, stderr, code := runVaultCmd(t, cfg, args...)
			if code != 0 || stderr != "" || !strings.Contains(stdout, "Usage: engram vault <command>") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if len(stub.prompts) != 0 {
				t.Fatalf("usage prompted: %q", stub.prompts)
			}
		})
	}

	cfg, _ := vaultTestConfig(t)
	stub := stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "frobnicate")
	if code != 2 || stdout != "" || !strings.HasPrefix(stderr, "engram vault: unknown command (not shown)\n") || !strings.Contains(stderr, "Usage: engram vault <command>") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if len(stub.prompts) != 0 {
		t.Fatalf("unknown command prompted: %q", stub.prompts)
	}
}

func TestVaultAddRejectsSecretInArguments(t *testing.T) {
	const leaked = "s3cr3t-from-argv"
	cases := []struct {
		name   string
		args   []string
		stderr string
	}{
		{
			name:   "extra positional argument",
			args:   []string{"add", "api", "--kind", "http-credential", "--allow-host", "api.example.com", "--header", "Authorization: Bearer {secret}", leaked},
			stderr: "engram vault: unexpected extra argument; secret values are never accepted as arguments (use --secret to be prompted)\n",
		},
		{
			name:   "secret flag with value",
			args:   []string{"add", "api", "--kind", "http-credential", "--allow-host", "api.example.com", "--header", "Authorization: Bearer {secret}", "--secret=" + leaked},
			stderr: "engram vault: --secret takes no value; the secret is read from the terminal\n",
		},
		{
			name:   "unknown option with value",
			args:   []string{"add", "api", "--kind", "http-credential", "--password=" + leaked},
			stderr: "engram vault: unknown option (not shown, in case it holds a secret); run \"engram vault --help\"\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := vaultTestConfig(t)
			createTestVault(t, dir)
			stub := stubVaultTerminal(t, true, testVaultPass, "typed-secret")

			stdout, stderr, code := runVaultCmd(t, cfg, tc.args...)

			if code != 2 || stdout != "" || stderr != tc.stderr {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if strings.Contains(stdout+stderr, leaked) {
				t.Fatalf("output echoes the argument value")
			}
			if len(stub.prompts) != 0 {
				t.Fatalf("prompted despite invalid arguments: %q", stub.prompts)
			}
			if entries := mustVaultList(t, openTestVault(t, dir, testVaultPass)); len(entries) != 0 {
				t.Fatalf("entries = %+v, want none", entries)
			}
		})
	}
}

func TestMainDispatchesVaultWithoutUpdateCheck(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ENGRAM_DATA_DIR", dataDir)
	checks := 0
	oldCheck := checkForUpdates
	checkForUpdates = func(string) versioncheck.CheckResult {
		checks++
		return versioncheck.CheckResult{Status: versioncheck.StatusUpToDate}
	}
	t.Cleanup(func() { checkForUpdates = oldCheck })
	stub := stubVaultTerminal(t, false)
	withArgs(t, "engram", "vault", "list")
	stubExitWithPanic(t)

	stdout, stderr, recovered := captureDrainedAndRecover(t, func() { main() })

	if recovered != exitCode(2) || stdout != "" || !strings.Contains(stderr, "engram vault: this command needs an interactive terminal") {
		t.Fatalf("exit=%v stdout=%q stderr=%q", recovered, stdout, stderr)
	}
	if checks != 0 || len(stub.prompts) != 0 {
		t.Fatalf("update checks=%d prompts=%q, want none", checks, stub.prompts)
	}
	if shouldCheckForUpdates([]string{"vault", "add"}) {
		t.Fatalf("vault must skip the update check")
	}
}

// Regression: the dispatcher, update-check list and usage text were touched;
// existing commands keep their previous behavior.
func TestVaultWiringKeepsExistingCommandBehavior(t *testing.T) {
	if !shouldCheckForUpdates([]string{"search", "query"}) || shouldCheckForUpdates([]string{"version"}) {
		t.Fatalf("update-check list changed for existing commands")
	}

	stdout, _ := captureOutput(t, printUsage)
	for _, want := range []string{"Usage:", "  search <query>", "  version            Print version", "Environment:", "  vault <command>"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("usage missing %q", want)
		}
	}

	t.Setenv("ENGRAM_DATA_DIR", t.TempDir())
	stubCheckForUpdates(t, versionCheckResult())
	withArgs(t, "engram", "definitely-unknown-command")
	stubExitWithPanic(t)
	stdout, stderr, recovered := captureDrainedAndRecover(t, func() { main() })
	if recovered != exitCode(1) || stderr != "unknown command: definitely-unknown-command\n\n" || !strings.Contains(stdout, "Usage:") {
		t.Fatalf("unknown command: exit=%v stdout=%q stderr=%q", recovered, stdout, stderr)
	}
}

func mustVaultList(t *testing.T, v *vault.Vault) []vault.EntryInfo {
	t.Helper()
	entries, err := v.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return entries
}

// An option given with an empty value must be refused, not treated as absent:
// "--port=" would otherwise store a target without the port the user asked
// for and still report success.
func TestVaultAddRejectsEmptyOptionValue(t *testing.T) {
	base := []string{"add", "vps", "--kind", "ssh-target", "--host", "10.0.0.1", "--user", "deploy"}
	cases := []struct {
		name   string
		extra  []string
		option string
	}{
		{"empty --port=", []string{"--port="}, "--port"},
		{"empty separate --port", []string{"--port", ""}, "--port"},
		{"empty unused --origin", []string{"--origin="}, "--origin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := vaultTestConfig(t)
			createTestVault(t, dir)
			stub := stubVaultTerminal(t, true, testVaultPass)
			stdout, stderr, code := runVaultCmd(t, cfg, append(append([]string{}, base...), tc.extra...)...)
			want := "engram vault: " + tc.option + " needs a value\n"
			if code != 2 || stdout != "" || stderr != want {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want exit 2 and %q", code, stdout, stderr, want)
			}
			if len(stub.prompts) != 0 {
				t.Fatalf("prompted before rejecting the arguments: %q", stub.prompts)
			}
			if entries := mustVaultList(t, openTestVault(t, dir, testVaultPass)); len(entries) != 0 {
				t.Fatalf("entry stored despite the error: %v", entries)
			}
		})
	}
}
