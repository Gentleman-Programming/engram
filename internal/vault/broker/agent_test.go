package broker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

var fixedSSHOptions = []string{"-T", "-o", "BatchMode=yes", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", "-o", "PermitLocalCommand=no"}

func TestAgentEndpointsRequireAKnownToken(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)
	sshBody, _ := json.Marshal(SSHRequest{Entry: "vps", Command: "uptime"})
	headers := map[string]map[string]string{
		"no header":     nil,
		"unknown token": bearer(strings.Repeat("ab", 32)),
		"empty bearer":  bearer(""),
		"other scheme":  {"Authorization": "Basic " + token},
		"token mangled": bearer(token[:63] + "x"),
	}
	for name, h := range headers {
		for _, ep := range []struct{ method, path string }{{"GET", "/v1/entries"}, {"POST", "/v1/ssh"}} {
			r := e.do(t, ep.method, ep.path, sshBody, h)
			if r.status != http.StatusUnauthorized {
				t.Errorf("%s %s with %s: status %d, want 401 (%s)", ep.method, ep.path, name, r.status, r.body)
			}
			if strings.Contains(r.body, "vps") || strings.Contains(r.body, "100.64") {
				t.Errorf("%s %s with %s leaks entry data: %s", ep.method, ep.path, name, r.body)
			}
		}
	}
	assertNotStarted(t, record)
}

func TestNewSessionHasNothingGranted(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	record := fakeSSH(t, 0)

	r := e.do(t, "GET", "/v1/entries", nil, bearer(token))
	if r.status != http.StatusOK || r.body != `{"entries":[]}`+"\n" {
		t.Fatalf("entries of a new session: %d %q", r.status, r.body)
	}
	for _, entry := range []string{"vps", "vps-port", "keyed", "api", "missing", ""} {
		r := e.ssh(t, token, entry, "uptime")
		if r.status != http.StatusForbidden || r.body != notAvailable {
			t.Errorf("ssh %q without a grant: %d %q", entry, r.status, r.body)
		}
	}
	assertNotStarted(t, record)
}

// An agent must not learn which entries exist or what kind they are: an
// ungranted entry, a missing entry and a granted entry of another kind give
// byte-identical responses.
func TestRefusalsAreIndistinguishable(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "api")
	e.grant(t, "agent", "vps")
	if err := e.vault.Remove("vps"); err != nil { // granted, then removed
		t.Fatalf("remove: %v", err)
	}
	record := fakeSSH(t, 0)

	rawResponse := func(entry string) string {
		raw, _ := json.Marshal(SSHRequest{Entry: entry, Command: "id"})
		req, _ := http.NewRequest("POST", "http://vault/v1/ssh", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("ssh %s: %v", entry, err)
		}
		defer func() { _ = resp.Body.Close() }()
		var b strings.Builder
		resp.Header.Del("Date")
		_ = resp.Header.Write(&b)
		var body [512]byte
		n, _ := resp.Body.Read(body[:])
		return fmt.Sprintf("%d\n%s\n%s", resp.StatusCode, b.String(), body[:n])
	}
	ungranted := rawResponse("vps-port")
	for name, entry := range map[string]string{"missing": "no-such-entry", "wrong kind": "api", "granted but removed": "vps"} {
		if got := rawResponse(entry); got != ungranted {
			t.Errorf("%s response differs from ungranted:\n%s\nvs\n%s", name, got, ungranted)
		}
	}
	if !strings.HasPrefix(ungranted, "403\n") {
		t.Fatalf("ungranted response = %q, want 403", ungranted)
	}
	assertNotStarted(t, record)
}

func TestGrantedSSHRunsTheFixedArgumentVector(t *testing.T) {
	cases := []struct {
		entry string
		want  []string
	}{
		{"vps", append(append([]string{}, fixedSSHOptions...), "-l", "deploy", "--", "100.64.0.1", "uptime -p")},
		{"vps-port", append(append([]string{}, fixedSSHOptions...), "-p", "2222", "-l", "admin", "--", "db.example.com", "uptime -p")},
	}
	for _, tc := range cases {
		t.Run(tc.entry, func(t *testing.T) {
			e := newEnv(t)
			token := e.session(t, "agent")
			e.grant(t, "agent", tc.entry)
			record := fakeSSH(t, 0)

			r := e.ssh(t, token, tc.entry, "uptime -p")

			if r.status != http.StatusOK {
				t.Fatalf("ssh: %d %s", r.status, r.body)
			}
			if got := recordedArgs(t, record); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv = %q\nwant   %q", got, tc.want)
			}
			s := decodeStream(t, r.body)
			if s.stdout != "out:uptime -p\n" || s.stderr != "err:uptime -p\n" || s.exit == nil || *s.exit != 0 || s.err != "" {
				t.Fatalf("stream = %+v (exit %v)", s, s.exit)
			}
			if s.frames < 3 {
				t.Fatalf("got %d frames, want stdout, stderr and exit frames", s.frames)
			}
		})
	}
}

func TestRemoteExitStatusIsPassedThrough(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	fakeSSH(t, 7)

	r := e.ssh(t, token, "vps", "false")

	s := decodeStream(t, r.body)
	if r.status != http.StatusOK || s.exit == nil || *s.exit != 7 {
		t.Fatalf("status %d stream %+v, want exit 7", r.status, s)
	}
}

func TestSSHStartFailureIsAnErrorFrame(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	old := SSHProgram
	SSHProgram = "engram-no-such-ssh-client"
	t.Cleanup(func() { SSHProgram = old })

	r := e.ssh(t, token, "vps", "uptime")

	s := decodeStream(t, r.body)
	if r.status != http.StatusOK || s.exit != nil || !strings.HasPrefix(s.err, "could not start ssh: ") {
		t.Fatalf("status %d stream %+v, want an error frame", r.status, s)
	}
	_, lines := readAudit(t, e.dir)
	if last := lines[len(lines)-1]; last.Outcome != "error" {
		t.Fatalf("audit outcome = %q, want error", last.Outcome)
	}
}

func TestCommandCannotBecomeAnOption(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)
	command := "-oProxyCommand=touch /tmp/pwned; echo \"double\" 'single' $(id)\nsecond line -p 1 -l root"

	r := e.ssh(t, token, "vps", command)

	if r.status != http.StatusOK {
		t.Fatalf("ssh: %d %s", r.status, r.body)
	}
	want := append(append([]string{}, fixedSSHOptions...), "-l", "deploy", "--", "100.64.0.1", command)
	if got := recordedArgs(t, record); !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %q\nwant   %q", got, want)
	}
}

func TestEmptyCommandIsBadRequest(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "vps")
	record := fakeSSH(t, 0)

	r := e.ssh(t, token, "vps", "")
	if r.status != http.StatusBadRequest || r.body != `{"error":"command must not be empty"}`+"\n" {
		t.Fatalf("empty command: %d %q", r.status, r.body)
	}
	r = e.do(t, "POST", "/v1/ssh", []byte("not json"), bearer(token))
	if r.status != http.StatusBadRequest {
		t.Fatalf("malformed body: %d %q", r.status, r.body)
	}
	assertNotStarted(t, record)
}

func TestSSHTargetWithStoredKeyIsRefused(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	e.grant(t, "agent", "keyed")
	record := fakeSSH(t, 0)

	r := e.ssh(t, token, "keyed", "uptime")

	if r.status != http.StatusConflict || r.body != storedKeyBody {
		t.Fatalf("keyed target: %d %q", r.status, r.body)
	}
	assertNotStarted(t, record)
}

func TestRevokeAndSessionIsolation(t *testing.T) {
	e := newEnv(t)
	alice := e.session(t, "alice")
	bob := e.session(t, "bob")
	e.grant(t, "alice", "vps")
	fakeSSH(t, 0)

	if r := e.ssh(t, alice, "vps", "id"); r.status != http.StatusOK {
		t.Fatalf("granted ssh: %d %s", r.status, r.body)
	}
	if r := e.ssh(t, bob, "vps", "id"); r.status != http.StatusForbidden || r.body != notAvailable {
		t.Fatalf("other session used alice's grant: %d %s", r.status, r.body)
	}
	if r := e.do(t, "GET", "/v1/entries", nil, bearer(bob)); r.body != `{"entries":[]}`+"\n" {
		t.Fatalf("bob sees alice's grant: %s", r.body)
	}

	r := e.admin(t, e.vault, "DELETE", "/v1/admin/grants", GrantRequest{Session: "alice", Entry: "vps"})
	if r.status != http.StatusOK {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if r := e.ssh(t, alice, "vps", "id"); r.status != http.StatusForbidden || r.body != notAvailable {
		t.Fatalf("ssh after revoke: %d %s", r.status, r.body)
	}
}

func TestEntriesListsGrantedExistingEntriesWithoutValues(t *testing.T) {
	e := newEnv(t)
	token := e.session(t, "agent")
	for _, name := range []string{"vps-port", "api", "keyed", "vps"} {
		e.grant(t, "agent", name)
	}
	if err := e.vault.Remove("vps"); err != nil {
		t.Fatalf("remove: %v", err)
	}

	r := e.do(t, "GET", "/v1/entries", nil, bearer(token))

	if r.status != http.StatusOK {
		t.Fatalf("entries: %d %s", r.status, r.body)
	}
	var got EntriesResponse
	if err := json.Unmarshal([]byte(r.body), &got); err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []vault.EntryInfo{
		{Name: "api", Kind: vault.KindHTTPCredential, Metadata: vault.Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "Authorization: Bearer {secret}"}, HasSecret: true},
		{Name: "keyed", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "k.example.com", User: "root"}, HasSecret: true},
		{Name: "vps-port", Kind: vault.KindSSHTarget, Metadata: vault.Metadata{Host: "db.example.com", Port: 2222, User: "admin"}},
	}
	if !reflect.DeepEqual(got.Entries, want) {
		t.Fatalf("entries = %+v\nwant %+v", got.Entries, want)
	}
	if strings.Contains(r.body, apiSecret) || strings.Contains(r.body, keySecret) {
		t.Fatalf("entries response contains a secret value")
	}
}

func TestParallelSSHRequestsAcrossSessions(t *testing.T) {
	e := newEnv(t)
	tokens := map[string]string{"alice": e.session(t, "alice"), "bob": e.session(t, "bob")}
	e.grant(t, "alice", "vps")
	e.grant(t, "bob", "vps-port")
	fakeSSH(t, 0)
	t.Setenv(fakeSSHRecordEnv, "")

	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 16; i++ {
		for session, entry := range map[string]string{"alice": "vps", "bob": "vps-port"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				command := fmt.Sprintf("echo %s-%d", session, i)
				raw, _ := json.Marshal(SSHRequest{Entry: entry, Command: command})
				req, _ := http.NewRequest("POST", "http://vault/v1/ssh", strings.NewReader(string(raw)))
				req.Header.Set("Authorization", "Bearer "+tokens[session])
				resp, err := e.client.Do(req)
				if err != nil {
					errs <- err.Error()
					return
				}
				defer func() { _ = resp.Body.Close() }()
				var out, errOut string
				var exit *int
				dec := json.NewDecoder(resp.Body)
				for {
					var f Frame
					if err := dec.Decode(&f); err != nil {
						break
					}
					out += string(f.Stdout)
					errOut += string(f.Stderr)
					if f.Exit != nil {
						exit = f.Exit
					}
				}
				if resp.StatusCode != http.StatusOK || out != "out:"+command+"\n" || errOut != "err:"+command+"\n" || exit == nil || *exit != 0 {
					errs <- fmt.Sprintf("%s: status %d stdout %q stderr %q", command, resp.StatusCode, out, errOut)
				}
				// The other session's entry stays refused under load.
				other := map[string]string{"alice": "vps-port", "bob": "vps"}[session]
				raw, _ = json.Marshal(SSHRequest{Entry: other, Command: command})
				req, _ = http.NewRequest("POST", "http://vault/v1/ssh", strings.NewReader(string(raw)))
				req.Header.Set("Authorization", "Bearer "+tokens[session])
				resp2, err := e.client.Do(req)
				if err != nil {
					errs <- err.Error()
					return
				}
				_ = resp2.Body.Close()
				if resp2.StatusCode != http.StatusForbidden {
					errs <- fmt.Sprintf("%s on %s: status %d, want 403", session, other, resp2.StatusCode)
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
	_, lines := readAudit(t, e.dir)
	ran := 0
	for _, l := range lines {
		if l.Operation == "ssh" && l.Outcome == "exit:0" {
			ran++
		}
	}
	if ran != 32 {
		t.Fatalf("audit has %d successful runs, want 32", ran)
	}
}
