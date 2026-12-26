package broker

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

func TestValidAdminRequestGetsAResponseProof(t *testing.T) {
	e := newEnv(t)
	raw := []byte(`{"name":"agent"}`)
	n := newNonce(t)
	r := e.do(t, "POST", "/v1/admin/sessions", raw, signed(e.vault, n, now().UnixNano(), "POST", "/v1/admin/sessions", raw))
	if r.status != http.StatusCreated {
		t.Fatalf("valid request: %d %s", r.status, r.body)
	}
	assertResponseProof(t, e.vault, n, r)
	// Refusals to an authenticated request are signed too.
	r2 := e.admin(t, e.vault, "POST", "/v1/admin/sessions", SessionRequest{Name: "agent"})
	if r2.status != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", r2.status, r2.body)
	}
	// The response proof is bound to the request's nonce.
	proof, _ := hex.DecodeString(r.header.Get(ResponseProofHeader))
	if e.vault.VerifyResponseProof(newNonce(t), r.status, []byte(r.body), proof) {
		t.Fatalf("response proof verifies for another nonce")
	}
}

func TestAdminRequestsWithoutAValidProofAreRefused(t *testing.T) {
	e := newEnv(t)
	at := time.Now().Add(2 * time.Minute)
	setClock(t, at)
	ts := at.UnixNano()
	other, err := vault.Create(filepath.Join(shortTempDir(t), "other"), testPass)
	if err != nil {
		t.Fatalf("create other vault: %v", err)
	}
	const path = "/v1/admin/sessions"
	body := []byte(`{"name":"intruder"}`)

	// A captured valid request, replayed by a relay.
	reused := newNonce(t)
	replay := signed(e.vault, reused, ts, "POST", path, body)
	if r := e.do(t, "POST", path, body, replay); r.status != http.StatusCreated {
		t.Fatalf("valid proof refused: %d %s", r.status, r.body)
	}

	cases := map[string]map[string]string{
		"missing":          nil,
		"malformed":        {ProofHeader: "not-hex"},
		"two fields":       {ProofHeader: hex.EncodeToString(newNonce(t)) + ":" + hex.EncodeToString(e.vault.RequestProof(newNonce(t), ts, "POST", path, body))},
		"short nonce":      func() map[string]string { n := []byte("short"); return signed(e.vault, n, ts, "POST", path, body) }(),
		"no proof":         {ProofHeader: ProofHeaderValue(newNonce(t), ts, nil)},
		"wrong proof":      proofHeader(newNonce(t), ts, make([]byte, 32)),
		"replayed request": replay,
		"stale timestamp":  signed(e.vault, newNonce(t), ts-int64(61*time.Second), "POST", path, body),
		"future timestamp": signed(e.vault, newNonce(t), ts+int64(61*time.Second), "POST", path, body),
		"other body":       signed(e.vault, newNonce(t), ts, "POST", path, []byte(`{"name":"else"}`)),
		"other method":     signed(e.vault, newNonce(t), ts, "GET", path, body),
		"other path":       signed(e.vault, newNonce(t), ts, "POST", "/v1/admin/grants", body),
		"other vault":      signed(other, newNonce(t), ts, "POST", path, body),
	}
	for name, header := range cases {
		r := e.do(t, "POST", path, body, header)
		if r.status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401 (%s)", name, r.status, r.body)
		}
		assertNoResponseProof(t, name, r)
	}

	// Inside the window, in either direction, a fresh request is accepted.
	for _, skew := range []int64{-60, 60} {
		raw := []byte(fmt.Sprintf(`{"name":"skew%d"}`, skew+100))
		if r := e.do(t, "POST", path, raw, signed(e.vault, newNonce(t), ts+skew*int64(time.Second), "POST", path, raw)); r.status != http.StatusCreated {
			t.Fatalf("timestamp %+d s refused: %d %s", skew, r.status, r.body)
		}
	}

	// Grant and revoke are refused the same way and change nothing.
	e.session(t, "agent")
	e.grant(t, "agent", "vps-port")
	for _, method := range []string{"POST", "DELETE"} {
		raw := []byte(`{"session":"agent","entry":"vps"}`)
		if method == "DELETE" {
			raw = []byte(`{"session":"agent","entry":"vps-port"}`)
		}
		r := e.do(t, method, "/v1/admin/grants", raw, signed(other, newNonce(t), ts, method, "/v1/admin/grants", raw))
		if r.status != http.StatusUnauthorized {
			t.Fatalf("%s grants with another vault's proof: %d", method, r.status)
		}
		assertNoResponseProof(t, method+" grants", r)
	}
	if r := e.do(t, "GET", "/v1/admin/grants", nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("list grants without proof: %d", r.status)
	}

	want := GrantsResponse{Sessions: []SessionGrants{
		{Name: "agent", Entries: []string{"vps-port"}},
		{Name: "intruder", Entries: []string{}},
		{Name: "skew160", Entries: []string{}},
		{Name: "skew40", Entries: []string{}},
	}}
	if got := e.grants(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("sessions after refused requests = %+v, want %+v", got, want)
	}
}

// The broker remembers a nonce only after its proof verified, and forgets it
// once its timestamp is outside the window; the old request then still fails
// on its timestamp.
func TestNoncesAreForgottenAfterTheWindow(t *testing.T) {
	e := newEnv(t)
	at := time.Now().Add(2 * time.Minute)
	setClock(t, at)
	raw := []byte(`{"name":"first"}`)
	captured := signed(e.vault, newNonce(t), at.UnixNano(), "POST", "/v1/admin/sessions", raw)
	if r := e.do(t, "POST", "/v1/admin/sessions", raw, captured); r.status != http.StatusCreated {
		t.Fatalf("valid request: %d %s", r.status, r.body)
	}
	if n := e.broker.usedNonces(); n != 1 {
		t.Fatalf("remembered nonces = %d, want 1", n)
	}

	setClock(t, at.Add(61*time.Second))
	if r := e.do(t, "POST", "/v1/admin/sessions", raw, captured); r.status != http.StatusUnauthorized {
		t.Fatalf("old request after the window: %d %s", r.status, r.body)
	}
	e.session(t, "second")
	if n := e.broker.usedNonces(); n != 1 {
		t.Fatalf("remembered nonces = %d, want only the new one", n)
	}
}

// Unauthenticated callers can add nothing to the broker's memory, so a flood
// of them cannot make the human's next request fail.
func TestFloodOfInvalidAdminRequestsChangesNothing(t *testing.T) {
	e := newEnv(t)
	ts := now().UnixNano()
	body := []byte(`{"name":"x"}`)
	for i := 0; i < 200; i++ {
		var h map[string]string
		switch i % 4 {
		case 1:
			h = proofHeader(newNonce(t), ts, make([]byte, 32))
		case 2:
			h = map[string]string{ProofHeader: "garbage"}
		case 3:
			h = signed(e.vault, newNonce(t), ts-int64(time.Hour), "POST", "/v1/admin/sessions", body)
		}
		if r := e.do(t, "POST", "/v1/admin/sessions", body, h); r.status != http.StatusUnauthorized {
			t.Fatalf("invalid request %d: %d", i, r.status)
		}
	}
	if n := e.broker.usedNonces(); n != 0 {
		t.Fatalf("invalid requests left %d nonces in memory", n)
	}
	e.session(t, "agent")
}

func TestAdminSessionAndGrantErrors(t *testing.T) {
	e := newEnv(t)
	e.session(t, "agent")

	cases := []struct {
		name, method, path string
		body               any
		status             int
		message            string
	}{
		{"duplicate session", "POST", "/v1/admin/sessions", SessionRequest{Name: "agent"}, http.StatusConflict, `a session named "agent" already exists`},
		{"invalid session name", "POST", "/v1/admin/sessions", SessionRequest{Name: "-x y"}, http.StatusBadRequest, "invalid session name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)"},
		{"grant unknown session", "POST", "/v1/admin/grants", GrantRequest{Session: "ghost", Entry: "vps"}, http.StatusNotFound, `no session named "ghost"`},
		{"grant unknown entry", "POST", "/v1/admin/grants", GrantRequest{Session: "agent", Entry: "ghost"}, http.StatusNotFound, `no entry named "ghost" in the vault`},
		{"revoke unknown session", "DELETE", "/v1/admin/grants", GrantRequest{Session: "ghost", Entry: "vps"}, http.StatusNotFound, `no session named "ghost"`},
		{"revoke missing grant", "DELETE", "/v1/admin/grants", GrantRequest{Session: "agent", Entry: "vps"}, http.StatusNotFound, `session "agent" has no grant for entry "vps"`},
	}
	for _, tc := range cases {
		r := e.admin(t, e.vault, tc.method, tc.path, tc.body)
		var got ErrorResponse
		_ = json.Unmarshal([]byte(r.body), &got)
		if r.status != tc.status || got.Error != tc.message {
			t.Errorf("%s: %d %q, want %d %q", tc.name, r.status, got.Error, tc.status, tc.message)
		}
	}
}

func TestGrantsListNamesSessionsAndEntriesNeverTokens(t *testing.T) {
	e := newEnv(t)
	alice := e.session(t, "alice")
	bob := e.session(t, "bob")
	e.grant(t, "bob", "vps")
	e.grant(t, "bob", "api")
	e.grant(t, "bob", "api") // granting twice keeps one grant

	r := e.admin(t, e.vault, "GET", "/v1/admin/grants", nil)

	want := `{"sessions":[{"name":"alice","entries":[]},{"name":"bob","entries":["api","vps"]}]}` + "\n"
	if r.status != http.StatusOK || r.body != want {
		t.Fatalf("grants: %d %q\nwant %q", r.status, r.body, want)
	}
	if strings.Contains(r.body, alice) || strings.Contains(r.body, bob) {
		t.Fatalf("grants list contains a token")
	}
}
