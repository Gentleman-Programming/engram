package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

// The broker runs this test binary in place of ssh when the environment says
// so. The fake records its arguments, writes "out:<command>" to stdout and
// "err:<command>" to stderr, and exits with the chosen status.
const (
	cliFakeSSHEnv       = "ENGRAM_CLI_TEST_FAKE_SSH"
	cliFakeSSHRecordEnv = "ENGRAM_CLI_TEST_FAKE_SSH_RECORD"
	cliFakeSSHExitEnv   = "ENGRAM_CLI_TEST_FAKE_SSH_EXIT"
	vaultAPISecret      = "api-secret-value-0123456789"
)

func init() {
	if os.Getenv(cliFakeSSHEnv) != "1" {
		return
	}
	args := os.Args[1:]
	if path := os.Getenv(cliFakeSSHRecordEnv); path != "" {
		raw, _ := json.Marshal(args)
		_ = os.WriteFile(path, raw, 0o600)
	}
	command := ""
	if len(args) > 0 {
		command = args[len(args)-1]
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	_, _ = fmt.Fprintf(os.Stdout, "out:%s\n", command)
	fmt.Fprintf(os.Stderr, "err:%s\n", command)
	code, _ := strconv.Atoi(os.Getenv(cliFakeSSHExitEnv))
	os.Exit(code)
}

func cliFakeSSH(t *testing.T, exit int) string {
	t.Helper()
	// os.Args is replaced by the command tests, so the binary is found by path.
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	old := broker.SSHProgram
	broker.SSHProgram = self
	t.Cleanup(func() { broker.SSHProgram = old })
	record := filepath.Join(t.TempDir(), "argv.json")
	t.Setenv(cliFakeSSHEnv, "1")
	t.Setenv(cliFakeSSHRecordEnv, record)
	t.Setenv(cliFakeSSHExitEnv, strconv.Itoa(exit))
	return record
}

// brokerTestConfig returns a data directory with a short path (Unix socket
// paths are limited to about 100 bytes) holding a vault with two entries.
func brokerTestConfig(t *testing.T) (store.Config, string, *vault.Vault) {
	t.Helper()
	base, err := os.MkdirTemp("", "ev")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	cfg := store.Config{DataDir: base}
	dir := filepath.Join(base, "vault")
	v := createTestVault(t, dir)
	for _, e := range []vault.Entry{
		{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "100.64.0.1", Port: 2222, User: "deploy"}},
		{Name: "api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "X-Api-Key: {secret}"}, Secret: vault.NewSecret([]byte(vaultAPISecret))},
	} {
		if err := v.Put(e); err != nil {
			t.Fatalf("seed %s: %v", e.Name, err)
		}
	}
	return cfg, dir, v
}

func startTestBroker(t *testing.T, dir string, v *vault.Vault) *broker.Broker {
	t.Helper()
	b, err := broker.Start(dir, v)
	if err != nil {
		t.Fatalf("start broker: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

const vaultNoBroker = "engram vault: no broker is running; start one with \"engram vault serve\"\n"

var tokenLine = regexp.MustCompile(`^[0-9a-f]{64}\n$`)

// createSessionWithCLI runs "engram vault session <name>" and returns the token.
func createSessionWithCLI(t *testing.T, cfg store.Config, name string) string {
	t.Helper()
	stub := stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code := runVaultCmd(t, cfg, "session", name)
	if code != 0 || !tokenLine.MatchString(stdout) {
		t.Fatalf("session: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	wantErr := fmt.Sprintf("engram vault: created session %q; give the token above to the agent as ENGRAM_VAULT_SESSION. It can use only the entries you grant to this session.\n", name)
	if stderr != wantErr {
		t.Fatalf("session stderr = %q\nwant %q", stderr, wantErr)
	}
	if len(stub.prompts) != 1 {
		t.Fatalf("prompts = %q, want the passphrase once", stub.prompts)
	}
	stub.assertZeroed(t)
	return strings.TrimSpace(stdout)
}

func TestVaultAdminCommandsAgainstRunningBroker(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)

	token := createSessionWithCLI(t, cfg, "agent")
	createSessionWithCLI(t, cfg, "idle")

	steps := []struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{[]string{"grant", "agent", "vps"}, 0, "Granted \"vps\" to session \"agent\".\n", ""},
		{[]string{"grant", "agent", "api"}, 0, "Granted \"api\" to session \"agent\".\n", ""},
		{[]string{"grants"}, 0, "agent  api, vps\nidle  (no grants)\n", ""},
		{[]string{"revoke", "agent", "api"}, 0, "Revoked \"api\" from session \"agent\".\n", ""},
		{[]string{"grants"}, 0, "agent  vps\nidle  (no grants)\n", ""},
		{[]string{"grant", "agent", "ghost"}, 1, "", "engram vault: no entry named \"ghost\" in the vault\n"},
		{[]string{"grant", "ghost", "vps"}, 1, "", "engram vault: no session named \"ghost\"\n"},
		{[]string{"revoke", "agent", "api"}, 1, "", "engram vault: session \"agent\" has no grant for entry \"api\"\n"},
		{[]string{"session", "agent"}, 1, "", "engram vault: a session named \"agent\" already exists\n"},
	}
	for _, s := range steps {
		stub := stubVaultTerminal(t, true, testVaultPass)
		stdout, stderr, code := runVaultCmd(t, cfg, s.args...)
		if code != s.code || stdout != s.stdout || stderr != s.stderr {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q\nwant exit=%d stdout=%q stderr=%q", s.args, code, stdout, stderr, s.code, s.stdout, s.stderr)
		}
		if len(stub.prompts) != 1 || stub.prompts[0] != "Vault passphrase: " {
			t.Fatalf("%v: prompts = %q", s.args, stub.prompts)
		}
		stub.assertZeroed(t)
	}

	// The token works for the agent and sees exactly the granted entry.
	t.Setenv("ENGRAM_VAULT_SESSION", token)
	stdout, stderr, code := runVaultCmd(t, cfg, "entries")
	if code != 0 || stderr != "" || stdout != "vps  ssh-target  host=100.64.0.1 port=2222 user=deploy  secret: no\n" {
		t.Fatalf("entries: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// A grant follows the destination: the same name with another host is
	// marked in the listing and no longer offered to the agent.
	if err := v.Put(vault.Entry{Name: "vps", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "10.9.9.9", Port: 2222, User: "deploy"}}); err != nil {
		t.Fatalf("replace entry: %v", err)
	}
	stubVaultTerminal(t, true, testVaultPass)
	stdout, stderr, code = runVaultCmd(t, cfg, "grants")
	if code != 0 || stderr != "" || stdout != "agent  vps (entry changed; grant again)\nidle  (no grants)\n" {
		t.Fatalf("grants after replacing the entry: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	stdout, stderr, code = runVaultCmd(t, cfg, "entries")
	if code != 0 || stderr != "" || stdout != "No entries are granted to this session.\n" {
		t.Fatalf("entries after replacing the entry: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultAdminWrongPassphraseSendsNothing(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	stubVaultTerminal(t, true, "not the passphrase")

	stdout, stderr, code := runVaultCmd(t, cfg, "session", "agent")

	if code != 1 || stdout != "" || stderr != "engram vault: wrong passphrase\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	stubVaultTerminal(t, true, testVaultPass)
	if stdout, _, _ := runVaultCmd(t, cfg, "grants"); stdout != "No sessions.\n" {
		t.Fatalf("grants = %q, want no sessions", stdout)
	}
}

func TestVaultAdminCommandsWithoutBroker(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	for _, args := range [][]string{{"session", "agent"}, {"grant", "agent", "vps"}, {"revoke", "agent", "vps"}, {"grants"}} {
		stub := stubVaultTerminal(t, true, testVaultPass)
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 1 || stdout != "" || stderr != vaultNoBroker {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		if len(stub.prompts) != 0 {
			t.Fatalf("%v: asked for the passphrase with no broker running", args)
		}
	}
}

func TestVaultBrokerHumanCommandsNeedTerminalAndArguments(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	const terminal = "engram vault: this command needs an interactive terminal; secrets are never read from arguments, pipes or environment variables\n"
	cases := []struct {
		args       []string
		isTerminal bool
		stderr     string
	}{
		{[]string{"serve"}, false, terminal},
		{[]string{"session", "agent"}, false, terminal},
		{[]string{"grant", "agent", "vps"}, false, terminal},
		{[]string{"revoke", "agent", "vps"}, false, terminal},
		{[]string{"grants"}, false, terminal},
		{[]string{"session"}, true, "engram vault: usage: engram vault session <name>\n"},
		{[]string{"grant", "agent"}, true, "engram vault: usage: engram vault grant <session> <entry>\n"},
		{[]string{"revoke", "a", "b", "c"}, true, "engram vault: usage: engram vault revoke <session> <entry>\n"},
		{[]string{"grants", "extra"}, true, "engram vault: usage: engram vault grants\n"},
		{[]string{"serve", "extra"}, true, "engram vault: unexpected extra argument; secret values are never accepted as arguments\n"},
	}
	for _, tc := range cases {
		stub := stubVaultTerminal(t, tc.isTerminal, testVaultPass)
		stdout, stderr, code := runVaultCmd(t, cfg, tc.args...)
		if code != 2 || stdout != "" || stderr != tc.stderr {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", tc.args, code, stdout, stderr)
		}
		if len(stub.prompts) != 0 {
			t.Fatalf("%v: prompted: %q", tc.args, stub.prompts)
		}
	}
}

func TestVaultServeRunsBrokerUntilStopped(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	path := broker.SocketPath(dir)
	stub := stubVaultTerminal(t, true, testVaultPass)
	served := false
	old := vaultWaitForStop
	vaultWaitForStop = func(<-chan error) error {
		conn, err := net.Dial("unix", path)
		if err == nil {
			served = true
			_ = conn.Close()
		}
		return nil
	}
	t.Cleanup(func() { vaultWaitForStop = old })

	stdout, stderr, code := runVaultCmd(t, cfg, "serve")

	if code != 0 || stdout != "" || stderr != "engram vault: broker listening on "+path+"\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !served {
		t.Fatalf("nothing accepted connections on %s while serving", path)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket left after serve stopped (stat err = %v)", err)
	}
	stub.assertZeroed(t)
}

func TestVaultServeRefusesSecondBroker(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	stubVaultTerminal(t, true, testVaultPass)
	old := vaultWaitForStop
	vaultWaitForStop = func(<-chan error) error { t.Fatal("second broker started"); return nil }
	t.Cleanup(func() { vaultWaitForStop = old })

	stdout, stderr, code := runVaultCmd(t, cfg, "serve")

	if code != 1 || stdout != "" || stderr != "engram vault: a broker is already running for this vault\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestVaultAgentCommandsNeedSessionToken(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	t.Setenv("ENGRAM_VAULT_SESSION", "")
	const want = "engram vault: ENGRAM_VAULT_SESSION is not set; it must hold a session token from \"engram vault session <name>\"\n"
	for _, args := range [][]string{{"entries"}, {"ssh", "vps", "--", "uptime"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 2 || stdout != "" || stderr != want {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}

	t.Setenv("ENGRAM_VAULT_SESSION", strings.Repeat("ab", 32))
	for _, args := range [][]string{{"entries"}, {"ssh", "vps", "--", "uptime"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 1 || stdout != "" || stderr != "engram vault: missing or unknown session token\n" {
			t.Fatalf("%v unknown token: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestVaultAgentCommandsWithoutBroker(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	t.Setenv("ENGRAM_VAULT_SESSION", strings.Repeat("ab", 32))
	for _, args := range [][]string{{"entries"}, {"ssh", "vps", "--", "uptime"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 1 || stdout != "" || stderr != vaultNoBroker {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

// agentSession creates the session "agent" with the given grants through the
// admin commands and exports its token as the agent would receive it.
func agentSession(t *testing.T, cfg store.Config, entries ...string) {
	t.Helper()
	token := createSessionWithCLI(t, cfg, "agent")
	for _, e := range entries {
		stubVaultTerminal(t, true, testVaultPass)
		if _, stderr, code := runVaultCmd(t, cfg, "grant", "agent", e); code != 0 {
			t.Fatalf("grant %s: %s", e, stderr)
		}
	}
	t.Setenv("ENGRAM_VAULT_SESSION", token)
}

func TestVaultEntriesListsGrantedEntriesWithoutValues(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	agentSession(t, cfg)
	stdout, stderr, code := runVaultCmd(t, cfg, "entries")
	if code != 0 || stderr != "" || stdout != "No entries are granted to this session.\n" {
		t.Fatalf("no grants: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stubVaultTerminal(t, true, testVaultPass)
	if _, stderr, code := runVaultCmd(t, cfg, "grant", "agent", "api"); code != 0 {
		t.Fatalf("grant: %s", stderr)
	}
	stdout, stderr, code = runVaultCmd(t, cfg, "entries")
	want := "api  http-credential  allow-host=api.example.com header=\"X-Api-Key: {secret}\"  secret: yes\n"
	if code != 0 || stderr != "" || stdout != want {
		t.Fatalf("entries: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, vaultAPISecret) {
		t.Fatalf("entries prints a secret value")
	}
	if stdout, _, code := runVaultCmd(t, cfg, "entries", "extra"); code != 2 || stdout != "" {
		t.Fatalf("entries with an argument: exit=%d", code)
	}
}

func TestVaultSSHStreamsOutputAndExitStatus(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	agentSession(t, cfg, "vps")
	record := cliFakeSSH(t, 5)

	// No terminal is needed; words after -- are joined with single spaces,
	// and options after -- belong to the command.
	stubVaultTerminal(t, false)
	stdout, stderr, code := runVaultCmd(t, cfg, "ssh", "vps", "--", "systemctl", "status", "--help", "-h")

	const command = "systemctl status --help -h"
	if code != 5 || stdout != "out:"+command+"\n" || stderr != "err:"+command+"\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("fake ssh did not run: %v", err)
	}
	var argv []string
	_ = json.Unmarshal(raw, &argv)
	want := []string{"-T", "-o", "BatchMode=yes", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", "-o", "PermitLocalCommand=no", "-p", "2222", "-l", "deploy", "--", "100.64.0.1", command}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q\nwant   %q", argv, want)
	}

	t.Setenv(cliFakeSSHExitEnv, "0")
	if _, _, code := runVaultCmd(t, cfg, "ssh", "vps", "--", "true"); code != 0 {
		t.Fatalf("exit status 0 became %d", code)
	}
}

func TestVaultSSHRefusalAndUsage(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	startTestBroker(t, dir, v)
	agentSession(t, cfg, "api")
	record := cliFakeSSH(t, 0)

	for _, entry := range []string{"vps", "api", "missing"} {
		stdout, stderr, code := runVaultCmd(t, cfg, "ssh", entry, "--", "uptime")
		if code != 1 || stdout != "" || stderr != "engram vault: entry is not available to this session\n" {
			t.Fatalf("%s: exit=%d stdout=%q stderr=%q", entry, code, stdout, stderr)
		}
	}
	const usage = "engram vault: usage: engram vault ssh <entry> -- <command...>\n"
	for _, args := range [][]string{{"ssh"}, {"ssh", "vps"}, {"ssh", "vps", "uptime"}, {"ssh", "vps", "--"}, {"ssh", "--", "uptime"}, {"ssh", "vps", "extra", "--", "uptime"}} {
		stdout, stderr, code := runVaultCmd(t, cfg, args...)
		if code != 2 || stdout != "" || stderr != usage {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("ssh ran for a refused or malformed request")
	}
}

// Regression: adding the broker commands to the dispatcher keeps the
// existing subcommands working as before.
func TestVaultExistingSubcommandsStillDispatch(t *testing.T) {
	cfg, dir := vaultTestConfig(t)
	steps := []struct {
		args    []string
		answers []string
		stdout  string
	}{
		{[]string{"init"}, []string{testVaultPass, testVaultPass}, "Vault created in " + dir + ".\n"},
		{[]string{"add", "vps", "--kind", "ssh-target", "--host", "10.0.0.1", "--user", "deco"}, []string{testVaultPass}, "Added entry \"vps\" (ssh-target).\n"},
		{[]string{"list"}, []string{testVaultPass}, "vps  ssh-target  host=10.0.0.1 user=deco  secret: no\n"},
		{[]string{"remove", "vps"}, []string{testVaultPass}, "Removed entry \"vps\".\n"},
		{[]string{"passphrase"}, []string{testVaultPass, testVaultNewPass, testVaultNewPass}, "Passphrase changed.\n"},
	}
	for _, s := range steps {
		stubVaultTerminal(t, true, s.answers...)
		stdout, stderr, code := runVaultCmd(t, cfg, s.args...)
		if code != 0 || stderr != "" || stdout != s.stdout {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", s.args, code, stdout, stderr)
		}
	}
}

func TestVaultUsageListsBrokerCommands(t *testing.T) {
	cfg, _ := vaultTestConfig(t)
	stdout, _, code := runVaultCmd(t, cfg, "--help")
	for _, want := range []string{"  serve ", "  session <name>", "  grant <session> <entry>", "  revoke <session> <entry>", "  grants ", "  entries ", "  ssh <entry> -- <command...>", "ENGRAM_VAULT_SESSION", "  serve --stdio "} {
		if code != 0 || !strings.Contains(stdout, want) {
			t.Fatalf("vault usage lacks %q:\n%s", want, stdout)
		}
	}
	main, _ := captureOutput(t, printUsage)
	for _, want := range []string{"serve, session <name>, grant <session> <entry>, revoke <session> <entry>, grants", "entries, ssh <entry> -- <command...>", "Harness: serve --stdio"} {
		if !strings.Contains(main, want) {
			t.Fatalf("engram usage lacks %q", want)
		}
	}
}

// A harness can hand the token on standard input, so it is not in the
// environment of the command: ENGRAM_VAULT_SESSION=- means "first line".
func TestVaultAgentTokenFromStandardInput(t *testing.T) {
	token := strings.Repeat("ab", 32)
	t.Setenv("ENGRAM_VAULT_SESSION", "-")

	withStdin(t, []byte(token+"\nrequest body"))
	got, code := vaultAgentToken()
	if code != 0 || got != token {
		t.Fatalf("token = %q, exit %d; want the first line", got, code)
	}
	// Only the token line is consumed: the rest stays for --data-stdin.
	rest, err := io.ReadAll(os.Stdin)
	if err != nil || string(rest) != "request body" {
		t.Fatalf("rest of standard input = %q, err %v", rest, err)
	}

	// The longest token accepted is 256 bytes; one more is refused below.
	longest := strings.Repeat("a", 256)
	withStdin(t, []byte(longest+"\n"))
	if got, code := vaultAgentToken(); code != 0 || got != longest {
		t.Fatalf("256-byte token: got %d bytes, exit %d", len(got), code)
	}

	for name, in := range map[string]string{
		"one byte too long": strings.Repeat("a", 257) + "\n",
		"empty":             "",
		"blank line":        "\nbody",
		"no line end":       token,
		"line far too long": strings.Repeat("a", 600) + "\n",
	} {
		withStdin(t, []byte(in))
		_, stderr := captureOutput(t, func() {
			if got, code := vaultAgentToken(); code != 2 || got != "" {
				t.Errorf("%s: token %q, exit %d; want a usage error", name, got, code)
			}
		})
		const want = "engram vault: ENGRAM_VAULT_SESSION is \"-\" but standard input does not start with a session token line\n"
		if stderr != want {
			t.Errorf("%s: stderr = %q", name, stderr)
		}
	}
}
