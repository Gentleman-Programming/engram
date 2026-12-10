package main

import (
	"bufio"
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

// stdioServe is "engram vault serve --stdio" running in this process with
// pipes for its standard streams, as a harness would start it.
type stdioServe struct {
	t      *testing.T
	in     *os.File      // the harness end of the child's standard input
	out    *bufio.Reader // the harness end of the child's standard output
	rawOut strings.Builder
	done   chan int
	stderr chan string
	first  string
}

// startStdioServe runs the command, writes firstLine (the passphrase line,
// with its line ending) and reads the first line it answers.
func startStdioServe(t *testing.T, cfg store.Config, firstLine string) *stdioServe {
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
	if _, err := io.WriteString(inW, firstLine); err != nil {
		t.Fatalf("write passphrase: %v", err)
	}
	s.first = s.readLine()
	// The command holds its own streams from the start; the test's are back.
	os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
	return s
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

// ask writes one request line and returns the answer line.
func (s *stdioServe) ask(request string) string {
	s.t.Helper()
	if _, err := io.WriteString(s.in, request+"\n"); err != nil {
		s.t.Fatalf("write request: %v", err)
	}
	return s.readLine()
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

func readyLine(t *testing.T, dir string) string {
	t.Helper()
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	socket, _ := json.Marshal(broker.SocketPath(abs))
	dirJSON, _ := json.Marshal(abs)
	return `{"ready":true,"socket":` + string(socket) + `,"dir":` + string(dirJSON) + "}\n"
}

func TestVaultServeStdioReadyLineAndStopOnEOF(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	s := startStdioServe(t, cfg, testVaultPass+"\n")
	if s.first != readyLine(t, dir) {
		t.Fatalf("first line = %q, want %q", s.first, readyLine(t, dir))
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

func TestVaultServeStdioRefusesWithErrorLine(t *testing.T) {
	cfg, dir, v := brokerTestConfig(t)
	cases := []struct {
		name, firstLine, want string
		setup                 func(t *testing.T)
	}{
		{"wrong passphrase", "not the passphrase\n", `{"error":"wrong passphrase"}` + "\n", nil},
		{"missing vault", testVaultPass + "\n", `{"error":"no vault found; run \"engram vault init\""}` + "\n", func(t *testing.T) {
			if err := os.Rename(dir, dir+".moved"); err != nil {
				t.Fatalf("move vault: %v", err)
			}
			t.Cleanup(func() { _ = os.Rename(dir+".moved", dir) })
		}},
		{"broker running", testVaultPass + "\n", `{"error":"a broker is already running for this vault"}` + "\n", func(t *testing.T) {
			startTestBroker(t, dir, v)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.setup != nil {
				c.setup(t)
			}
			s := startStdioServe(t, cfg, c.firstLine)
			code, rest, stderr := s.stop()
			if s.first != c.want || code != 1 || rest != "" {
				t.Fatalf("first=%q exit=%d rest=%q stderr=%q", s.first, code, rest, stderr)
			}
			for _, secret := range []string{testVaultPass, "not the passphrase"} {
				if strings.Contains(s.first+stderr, secret) {
					t.Fatalf("output holds the passphrase")
				}
			}
		})
	}
}

func TestVaultServeStdioAdministersTheBroker(t *testing.T) {
	cfg, dir, _ := brokerTestConfig(t)
	record := cliFakeSSH(t, 0)
	s := startStdioServe(t, cfg, testVaultPass+"\n")

	var session struct {
		ID    int    `json:"id"`
		OK    bool   `json:"ok"`
		Token string `json:"token"`
	}
	answer := s.ask(`{"id":1,"op":"session","name":"agent"}`)
	if err := json.Unmarshal([]byte(answer), &session); err != nil || session.ID != 1 || !session.OK || !tokenLine.MatchString(session.Token+"\n") {
		t.Fatalf("session answer = %q", answer)
	}
	if want := `{"id":1,"ok":true,"token":"` + session.Token + `"}` + "\n"; answer != want {
		t.Fatalf("session answer = %q, want %q", answer, want)
	}
	steps := []struct{ request, want string }{
		{`{"id":2,"op":"grant","session":"agent","entry":"vps"}`, `{"id":2,"ok":true}`},
		{`{"id":3,"op":"grants"}`, `{"id":3,"ok":true,"sessions":[{"name":"agent","entries":["vps"]}]}`},
	}
	for _, step := range steps {
		if got := s.ask(step.request); got != step.want+"\n" {
			t.Fatalf("%s -> %q, want %q", step.request, got, step.want)
		}
	}

	// The agent uses the token through the socket, as with any session.
	t.Setenv("ENGRAM_VAULT_SESSION", session.Token)
	stubVaultTerminal(t, false)
	stdout, stderr, code := runVaultCmd(t, cfg, "ssh", "vps", "--", "uptime")
	if code != 0 || stdout != "out:uptime\n" {
		t.Fatalf("ssh: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("fake ssh did not run: %v", err)
	}

	if got := s.ask(`{"id":4,"op":"revoke","session":"agent","entry":"vps"}`); got != `{"id":4,"ok":true}`+"\n" {
		t.Fatalf("revoke -> %q", got)
	}
	_ = os.Remove(record)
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
		`{"name":"vps","kind":"ssh-target","metadata":{"host":"100.64.0.1","port":2222,"user":"deploy"},"has_secret":false}]}` + "\n"
	if got := s.ask(`{"id":5,"op":"entries"}`); got != want {
		t.Fatalf("entries -> %q\nwant %q", got, want)
	}

	code, _, stderr = s.stop()
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	all := s.rawOut.String() + stderr
	for _, secret := range []string{vaultAPISecret, testVaultPass} {
		if strings.Contains(all, secret) {
			t.Fatalf("serve --stdio output holds a secret or the passphrase")
		}
	}
	if strings.Count(all, session.Token) != 1 {
		t.Fatalf("the token appears outside the session answer")
	}

	// Each change wrote the same audit line as its HTTP counterpart.
	raw, _ := readBrokerAudit(t, dir)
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
	s := startStdioServe(t, cfg, testVaultPass+"\n")
	const badName = "invalid session name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)"
	steps := []struct{ request, want string }{
		{`{"id":1,"op":"session","name":"agent"}`, ""},
		{`{"id":2,"op":"session","name":"agent"}`, `{"id":2,"ok":false,"error":"a session named \"agent\" already exists"}`},
		{`{"id":3,"op":"grant","session":"ghost","entry":"vps"}`, `{"id":3,"ok":false,"error":"no session named \"ghost\""}`},
		{`{"id":4,"op":"grant","session":"agent","entry":"ghost"}`, `{"id":4,"ok":false,"error":"no entry named \"ghost\" in the vault"}`},
		{`{"id":5,"op":"session","name":"bad name!"}`, `{"id":5,"ok":false,"error":"` + badName + `"}`},
		{`{"id":6,"op":"revoke","session":"agent","entry":"vps"}`, `{"id":6,"ok":false,"error":"session \"agent\" has no grant for entry \"vps\""}`},
		{`not json`, `{"id":0,"ok":false,"error":"each request must be one JSON object on one line"}`},
		{`{"id":7,"op":"explode"}`, `{"id":7,"ok":false,"error":"unknown op \"explode\"; use session, grant, revoke, grants or entries"}`},
		{`{"id":8,"op":"grant","session":7}`, `{"id":8,"ok":false,"error":"each request must be one JSON object on one line"}`},
		{`{"id":"x","op":"grants"}`, `{"id":0,"ok":false,"error":"each request must be one JSON object on one line"}`},
		{`{"id":9,"op":"grant","session":"agent","entry":"vps"}`, `{"id":9,"ok":true}`},
	}
	for _, step := range steps {
		got := s.ask(step.request)
		if step.want != "" && got != step.want+"\n" {
			t.Fatalf("%s -> %q, want %q", step.request, got, step.want)
		}
	}

	// Several requests written at once are answered in order, ids echoed.
	if _, err := io.WriteString(s.in, `{"id":12,"op":"grants"}`+"\n"+`{"id":10,"op":"explode"}`+"\n"+`{"id":11,"op":"entries"}`+"\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, id := range []string{`{"id":12,`, `{"id":10,`, `{"id":11,`} {
		if got := s.readLine(); !strings.HasPrefix(got, id) {
			t.Fatalf("answer %q, want it to start with %s", got, id)
		}
	}
	if code, _, stderr := s.stop(); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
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
			s := startStdioServe(t, cfg, c.pass+c.ending)
			if s.first != readyLine(t, dir) {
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
