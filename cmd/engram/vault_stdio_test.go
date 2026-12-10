package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

// The channel key and a session token a harness would generate at random.
var (
	testChannelKey = bytes.Repeat([]byte{0x5a}, 32)
	testHarnessTok = strings.Repeat("7c", 32)
)

func testTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func stdioMAC(key []byte, label, payload string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("engram-vault-stdio " + label + "\n" + payload))
	return hex.EncodeToString(m.Sum(nil))
}

// stdioServe is "engram vault serve --stdio" running in this process with
// pipes for its standard streams, as a harness would start it.
type stdioServe struct {
	t      *testing.T
	in     *os.File      // the harness end of the child's standard input
	out    *bufio.Reader // the harness end of the child's standard output
	rawOut strings.Builder
	done   chan int
	stderr chan string
	first  string // the first line written, as written
}

// startStdioServe runs the command, writes input (the passphrase and key
// lines, with their line endings) and reads the first line it answers.
func startStdioServe(t *testing.T, cfg store.Config, input string) *stdioServe {
	t.Helper()
	return startStdioServeInput(t, cfg, input, false)
}

// startStdioServeInput is startStdioServe; closeInput closes standard input
// right after input is written.
func startStdioServeInput(t *testing.T, cfg store.Config, input string, closeInput bool) *stdioServe {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	s := &stdioServe{t: t, in: inW, out: bufio.NewReader(outR), done: make(chan int, 1), stderr: make(chan string, 1)}
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = inR, outW, errW
	t.Cleanup(func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr })
	go func() {
		raw, _ := io.ReadAll(errR)
		s.stderr <- string(raw)
	}()
	go func() {
		code := runVault(filepath.Join(cfg.DataDir, "vault"), []string{"serve", "--stdio"})
		_ = outW.Close()
		_ = errW.Close()
		_ = inR.Close()
		s.done <- code
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-s.done:
		case <-time.After(10 * time.Second):
			t.Errorf("serve --stdio did not stop after its input closed")
		}
	})
	if _, err := io.WriteString(inW, input); err != nil {
		t.Fatalf("write first lines: %v", err)
	}
	if closeInput {
		_ = inW.Close()
	}
	s.first = s.readLine()
	// The command holds its own streams from the start; the test's are back.
	os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
	return s
}

// startKeyed starts the command with the passphrase and the test channel key
// and returns it with the verified first line's JSON.
func startKeyed(t *testing.T, cfg store.Config, pass string) (*stdioServe, string) {
	t.Helper()
	s := startStdioServe(t, cfg, pass+"\n"+hex.EncodeToString(testChannelKey)+"\n")
	return s, s.verify(s.first)
}

func (s *stdioServe) readLine() string {
	s.t.Helper()
	type result struct {
		line string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		line, err := s.out.ReadString('\n')
		got <- result{line, err}
	}()
	select {
	case r := <-got:
		s.rawOut.WriteString(r.line)
		if r.err != nil {
			s.t.Fatalf("read a line from serve --stdio: %v (got %q)", r.err, r.line)
		}
		return r.line
	case <-time.After(10 * time.Second):
		s.t.Fatalf("serve --stdio did not answer")
		return ""
	}
}

// verify checks that a line the broker wrote is "<mac> <json>\n" with a mac
// made with the channel key and the "resp" label, and returns the JSON.
func (s *stdioServe) verify(line string) string {
	s.t.Helper()
	mac, payload, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	if !ok || len(mac) != 64 || mac != stdioMAC(testChannelKey, "resp", payload) {
		s.t.Fatalf("broker line does not verify with the channel key: %q", line)
	}
	return payload
}

// sendRaw writes one line as given.
func (s *stdioServe) sendRaw(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatalf("write request: %v", err)
	}
}

func signedRequest(payload string) string {
	return stdioMAC(testChannelKey, "req", payload) + " " + payload
}

// ask writes one signed request and returns the verified JSON answer.
func (s *stdioServe) ask(payload string) string {
	s.t.Helper()
	s.sendRaw(signedRequest(payload))
	return s.verify(s.readLine())
}

// askRaw writes one line as given and returns the verified JSON answer.
func (s *stdioServe) askRaw(line string) string {
	s.t.Helper()
	s.sendRaw(line)
	return s.verify(s.readLine())
}

// stop closes standard input and returns the exit code, the rest of standard
// output and standard error.
func (s *stdioServe) stop() (int, string, string) {
	s.t.Helper()
	_ = s.in.Close()
	rest, _ := io.ReadAll(s.out)
	s.rawOut.Write(rest)
	select {
	case code := <-s.done:
		s.done <- code // for the cleanup
		return code, string(rest), <-s.stderr
	case <-time.After(10 * time.Second):
		s.t.Fatalf("serve --stdio did not stop after its input closed")
		return 0, "", ""
	}
}

func readyJSON(t *testing.T, dir string) string {
	t.Helper()
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	socket, _ := json.Marshal(broker.SocketPath(abs))
	dirJSON, _ := json.Marshal(abs)
	return `{"ready":true,"socket":` + string(socket) + `,"dir":` + string(dirJSON) + "}"
}

func TestVaultServeStdioReadyLineAndStopOnEOF(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	s, ready := startKeyed(t, cfg, testVaultPass)
	if ready != readyJSON(t, dir) {
		t.Fatalf("ready = %q, want %q", ready, readyJSON(t, dir))
	}
	conn, err := net.Dial("unix", broker.SocketPath(dir))
	if err != nil {
		t.Fatalf("socket not served: %v", err)
	}
	_ = conn.Close()

	code, rest, stderr := s.stop()
	if code != 0 || rest != "" {
		t.Fatalf("after EOF: exit=%d stdout rest=%q stderr=%q", code, rest, stderr)
	}
	if _, err := os.Lstat(broker.SocketPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("socket left after stdin closed (stat err = %v)", err)
	}
	if strings.Contains(stderr, testVaultPass) {
		t.Fatalf("stderr holds the passphrase")
	}
}

// Errors after the key was read are signed; errors before it are bare.
func TestVaultServeStdioRefusesWithErrorLine(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	key := hex.EncodeToString(testChannelKey)
	cases := []struct {
		name, input, want string
		signed            bool
		setup             func(t *testing.T)
	}{
		{"wrong passphrase", "not the passphrase\n" + key + "\n", `{"error":"wrong passphrase"}`, true, nil},
		{"missing vault", testVaultPass + "\n" + key + "\n", `{"error":"no vault found; run \"engram vault init\""}`, true, func(t *testing.T) {
			if err := os.Rename(dir, dir+".moved"); err != nil {
				t.Fatalf("move vault: %v", err)
			}
			t.Cleanup(func() { _ = os.Rename(dir+".moved", dir) })
		}},
		{"broker running", testVaultPass + "\n" + key + "\n", `{"error":"a broker is already running for this vault"}`, true, func(t *testing.T) {
			startTestBroker(t, dir, v)
		}},
		{"no key line", testVaultPass + "\n", `{"error":"read the channel key from standard input: input closed"}`, false, nil},
		{"short key", testVaultPass + "\n" + key[:62] + "\n", `{"error":"the channel key must be 64 lowercase hex characters (32 random bytes)"}`, false, nil},
		{"uppercase key", testVaultPass + "\n" + strings.ToUpper(key) + "\n", `{"error":"the channel key must be 64 lowercase hex characters (32 random bytes)"}`, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.setup != nil {
				c.setup(t)
			}
			s := startStdioServeInput(t, cfg, c.input, c.name == "no key line")
			got := s.first
			if c.signed {
				got = s.verify(s.first)
			} else {
				got = strings.TrimSuffix(got, "\n")
			}
			code, rest, stderr := s.stop()
			if got != c.want || code != 1 || rest != "" {
				t.Fatalf("first=%q exit=%d rest=%q stderr=%q", s.first, code, rest, stderr)
			}
			for _, secret := range []string{testVaultPass, "not the passphrase", key} {
				if strings.Contains(s.first+stderr, secret) {
					t.Fatalf("output holds the passphrase or the key")
				}
			}
		})
	}
}

func TestVaultServeStdioAdministersTheBroker(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	record := cliFakeSSH(t, 0)
	s, _ := startKeyed(t, cfg, testVaultPass)

	steps := []struct{ request, want string }{
		{`{"id":1,"op":"session","name":"agent","token_sha256":"` + testTokenHash(testHarnessTok) + `"}`, `{"id":1,"ok":true}`},
		{`{"id":2,"op":"grant","session":"agent","entry":"vps"}`, `{"id":2,"ok":true}`},
		{`{"id":3,"op":"grants"}`, `{"id":3,"ok":true,"sessions":[{"name":"agent","entries":["vps"]}]}`},
	}
	for _, step := range steps {
		if got := s.ask(step.request); got != step.want {
			t.Fatalf("%s -> %q, want %q", step.request, got, step.want)
		}
	}

	// The agent uses the harness's token through the socket.
	t.Setenv("ENGRAM_VAULT_SESSION", testHarnessTok)
	stubVaultTerminal(t, false)
	stdout, stderr, code := runVaultCmd(t, cfg, "ssh", "vps", "--", "uptime")
	if code != 0 || stdout != "out:uptime\n" {
		t.Fatalf("ssh: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("fake ssh did not run: %v", err)
	}
	_ = os.Remove(record)

	// Another token, even one hashing to nothing stored, is not a session.
	t.Setenv("ENGRAM_VAULT_SESSION", strings.Repeat("7d", 32))
	stdout, stderr, code = runVaultCmd(t, cfg, "ssh", "vps", "--", "uptime")
	if code != 1 || stdout != "" || stderr != "engram vault: missing or unknown session token\n" {
		t.Fatalf("ssh with another token: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	if got := s.ask(`{"id":4,"op":"revoke","session":"agent","entry":"vps"}`); got != `{"id":4,"ok":true}` {
		t.Fatalf("revoke -> %q", got)
	}
	t.Setenv("ENGRAM_VAULT_SESSION", testHarnessTok)
	stdout, stderr, code = runVaultCmd(t, cfg, "ssh", "vps", "--", "uptime")
	if code != 1 || stdout != "" || stderr != "engram vault: entry is not available to this session\n" {
		t.Fatalf("ssh after revoke: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("fake ssh ran after revoke")
	}

	// entries lists every entry in the vault, granted or not, never a value.
	want := `{"id":5,"ok":true,"entries":[` +
		`{"name":"api","kind":"http-credential","metadata":{"allowed_hosts":["api.example.com"],"header_template":"X-Api-Key: {secret}"},"has_secret":true},` +
		`{"name":"vps","kind":"ssh-target","metadata":{"host":"100.64.0.1","port":2222,"user":"deploy"},"has_secret":false}]}`
	if got := s.ask(`{"id":5,"op":"entries"}`); got != want {
		t.Fatalf("entries -> %q\nwant %q", got, want)
	}

	code, _, stderr = s.stop()
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	raw, _ := readBrokerAudit(t, dir)
	all := s.rawOut.String() + stderr + raw
	for _, secret := range []string{vaultAPISecret, testVaultPass, testHarnessTok, hex.EncodeToString(testChannelKey)} {
		if strings.Contains(all, secret) {
			t.Fatalf("stdout, stderr or the audit log holds a secret, the passphrase, the token or the key")
		}
	}

	// Each change wrote the same audit line as its HTTP counterpart.
	var ops []string
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var rec struct{ Session, Entry, Operation, Outcome string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("audit line %q: %v", line, err)
		}
		if rec.Operation != "ssh" {
			ops = append(ops, fmt.Sprintf("%s %s %s %s", rec.Operation, rec.Session, rec.Entry, rec.Outcome))
		}
	}
	wantOps := []string{"session-create agent  ok", "grant-add agent vps ok", "grant-remove agent vps ok"}
	if strings.Join(ops, "|") != strings.Join(wantOps, "|") {
		t.Fatalf("audit admin lines = %q, want %q", ops, wantOps)
	}
}

func TestVaultServeStdioErrorsKeepTheBrokerRunning(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	s, _ := startKeyed(t, cfg, testVaultPass)
	const badName = "invalid session name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)"
	const badHash = "token_sha256 must be the SHA-256 of the session token, as 64 lowercase hex characters"
	hash := testTokenHash(testHarnessTok)
	steps := []struct{ request, want string }{
		{`{"id":1,"op":"session","name":"agent","token_sha256":"` + hash + `"}`, `{"id":1,"ok":true}`},
		{`{"id":2,"op":"session","name":"agent","token_sha256":"` + testTokenHash("other") + `"}`, `{"id":2,"ok":false,"error":"a session named \"agent\" already exists"}`},
		{`{"id":3,"op":"grant","session":"ghost","entry":"vps"}`, `{"id":3,"ok":false,"error":"no session named \"ghost\""}`},
		{`{"id":4,"op":"grant","session":"agent","entry":"ghost"}`, `{"id":4,"ok":false,"error":"no entry named \"ghost\" in the vault"}`},
		{`{"id":5,"op":"session","name":"bad name!","token_sha256":"` + testTokenHash("x") + `"}`, `{"id":5,"ok":false,"error":"` + badName + `"}`},
		{`{"id":6,"op":"revoke","session":"agent","entry":"vps"}`, `{"id":6,"ok":false,"error":"session \"agent\" has no grant for entry \"vps\""}`},
		{`not json`, `{"id":0,"ok":false,"error":"each request must be one JSON object on one line"}`},
		{`{"id":7,"op":"explode"}`, `{"id":7,"ok":false,"error":"unknown op \"explode\"; use session, grant, revoke, grants or entries"}`},
		{`{"id":8,"op":"grant","session":7}`, `{"id":8,"ok":false,"error":"each request must be one JSON object on one line"}`},
		{`{"id":9,"op":"session","name":"other"}`, `{"id":9,"ok":false,"error":"` + badHash + `"}`},
		{`{"id":10,"op":"session","name":"other","token_sha256":"` + strings.ToUpper(testTokenHash("y")) + `"}`, `{"id":10,"ok":false,"error":"` + badHash + `"}`},
		{`{"id":11,"op":"session","name":"other","token_sha256":"` + hash + `"}`, `{"id":11,"ok":false,"error":"another session already uses this token"}`},
		{`{"id":12,"op":"grant","session":"agent","entry":"vps"}`, `{"id":12,"ok":true}`},
	}
	for _, step := range steps {
		if got := s.ask(step.request); got != step.want {
			t.Fatalf("%s -> %q, want %q", step.request, got, step.want)
		}
	}

	// Several requests written at once are answered in order, ids echoed.
	for _, p := range []string{`{"id":20,"op":"grants"}`, `{"id":21,"op":"explode"}`, `{"id":22,"op":"entries"}`} {
		s.sendRaw(signedRequest(p))
	}
	for _, id := range []string{`{"id":20,`, `{"id":21,`, `{"id":22,`} {
		if got := s.verify(s.readLine()); !strings.HasPrefix(got, id) {
			t.Fatalf("answer %q, want it to start with %s", got, id)
		}
	}
	if code, _, stderr := s.stop(); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

// A line that is not authenticated with the channel key, or that repeats or
// goes back in ids, changes nothing, is recorded as refused, and the broker
// keeps answering the harness.
func TestVaultServeStdioRefusesUnauthenticatedLines(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	s, _ := startKeyed(t, cfg, testVaultPass)
	const notAuth = `{"id":0,"ok":false,"error":"the request is not authenticated with the channel key"}`
	const badID = `{"id":0,"ok":false,"error":"the request id must be an integer greater than every id already used on this channel"}`

	first := `{"id":5,"op":"session","name":"agent","token_sha256":"` + testTokenHash(testHarnessTok) + `"}`
	if got := s.ask(first); got != `{"id":5,"ok":true}` {
		t.Fatalf("session -> %q", got)
	}
	grant := `{"id":6,"op":"grant","session":"agent","entry":"vps"}`
	otherKey := bytes.Repeat([]byte{0x11}, 32)
	attempts := []struct{ name, line, want string }{
		{"no mac", grant, notAuth},
		{"wrong mac", stdioMAC(otherKey, "req", grant) + " " + grant, notAuth},
		{"resp label", stdioMAC(testChannelKey, "resp", grant) + " " + grant, notAuth},
		{"mac of other bytes", stdioMAC(testChannelKey, "req", grant) + " " + grant + " ", notAuth},
		{"replayed line", signedRequest(first), badID},
		{"lower id", signedRequest(`{"id":4,"op":"grant","session":"agent","entry":"vps"}`), badID},
		{"no id", signedRequest(`{"op":"grant","session":"agent","entry":"vps"}`), badID},
		{"fractional id", signedRequest(`{"id":6.5,"op":"grant","session":"agent","entry":"vps"}`), badID},
		{"string id", signedRequest(`{"id":"6","op":"grant","session":"agent","entry":"vps"}`), badID},
	}
	for _, a := range attempts {
		if got := s.askRaw(a.line); got != a.want {
			t.Fatalf("%s: answer %q, want %q", a.name, got, a.want)
		}
	}
	if got := s.ask(`{"id":7,"op":"grants"}`); got != `{"id":7,"ok":true,"sessions":[{"name":"agent","entries":[]}]}` {
		t.Fatalf("a refused line changed the grants: %q", got)
	}
	if got := s.ask(grant); got != badID { // a correct mac, but id 6 after 7
		t.Fatalf("id 6 after 7: %q", got)
	}
	if got := s.ask(`{"id":8,"op":"grant","session":"agent","entry":"vps"}`); got != `{"id":8,"ok":true}` {
		t.Fatalf("valid request after refusals: %q", got)
	}
	if code, _, stderr := s.stop(); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}

	raw, _ := readBrokerAudit(t, dir)
	denied := strings.Count(raw, `"operation":"stdio-request","outcome":"denied"`)
	if denied != len(attempts)+1 {
		t.Fatalf("audit has %d refused stdio requests, want %d:\n%s", denied, len(attempts)+1, raw)
	}
}

func TestVaultServeStdioPassphraseLine(t *testing.T) {
	for _, c := range []struct{ name, pass, ending string }{
		{"spaces and non-ASCII", "  pässwörd con espacios ñ ", "\n"},
		{"CRLF", "windows passphrase", "\r\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, dir, v := brokerTestConfig(t)
			if err := v.ChangePassphrase(c.pass); err != nil {
				t.Fatalf("change passphrase: %v", err)
			}
			s := startStdioServe(t, cfg, c.pass+c.ending+hex.EncodeToString(testChannelKey)+c.ending)
			if got := s.verify(s.first); got != readyJSON(t, dir) {
				t.Fatalf("first line = %q", s.first)
			}
			if code, _, stderr := s.stop(); code != 0 || strings.Contains(stderr, c.pass) {
				t.Fatalf("exit=%d stderr=%q", code, stderr)
			}
		})
	}
}

func TestVaultServeStdioIsForPrograms(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	stubVaultTerminal(t, true)
	stdout, stderr, code := runVaultCmd(t, cfg, "serve", "--stdio")
	const want = "engram vault: serve --stdio is meant to be started by a program, with the passphrase on its standard input; in a terminal, run \"engram vault serve\"\n"
	if code != 2 || stdout != "" || stderr != want {
		t.Fatalf("--stdio on a terminal: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stubVaultTerminal(t, false)
	stdout, stderr, code = runVaultCmd(t, cfg, "serve")
	if code != 2 || stdout != "" || stderr != "engram vault: "+vaultNeedsTerminalMsg+"\n" {
		t.Fatalf("serve without a terminal: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	stubVaultTerminal(t, false)
	if _, _, code := runVaultCmd(t, cfg, "serve", "--stdio", "--other"); code != 2 {
		t.Fatalf("serve --stdio --other: exit=%d", code)
	}
}

// A harness reads "sessions" as a list, so no sessions is an empty list, never null.
func TestVaultServeStdioListsNoSessionsAsEmptyList(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	s, _ := startKeyed(t, cfg, testVaultPass)
	want := `{"id":1,"ok":true,"sessions":[]}`
	if got := s.ask(`{"id":1,"op":"grants"}`); got != want {
		t.Fatalf("grants with no sessions -> %q, want %q", got, want)
	}
}

// A line longer than the limit is refused without being buffered whole, and
// the channel keeps working.
func TestVaultServeStdioRefusesOversizedLine(t *testing.T) {
	cfg, _, _ := brokerTestConfig(t)
	s, _ := startKeyed(t, cfg, testVaultPass)
	huge := strings.Repeat("a", 3*vaultStdioMaxLine)
	if got := s.askRaw(huge); !strings.Contains(got, `"ok":false`) || strings.Contains(got, "aaaa") {
		t.Fatalf("oversized line -> %.200q, want one refusal without the text", got)
	}
	want := `{"id":1,"ok":true,"sessions":[]}`
	if got := s.ask(`{"id":1,"op":"grants"}`); got != want {
		t.Fatalf("request after an oversized line -> %q, want %q", got, want)
	}
}
