package broker

import (
	"net/http"
	"testing"
	"time"
)

// Regression (verifier probe): a relay keeps copies of the human's session
// and grant requests and replays them against a broker restarted within the
// one-minute window. The new broker must refuse both, or stopping the broker
// would not turn everything off.
func TestReplayAcrossRestartIsRefused(t *testing.T) {
	// The clock seam stamps the held requests strictly before the second
	// broker's start, whatever the resolution of the system clock.
	t0 := time.Now()
	setClock(t, t0)
	dir, v := newVault(t)
	first, err := Start(dir, v)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := &testEnv{dir: dir, vault: v, broker: first, client: socketClient(SocketPath(dir))}
	type held struct {
		method, path string
		body         []byte
		header       map[string]string
	}
	hold := func(method, path, body string) held {
		return held{method, path, []byte(body), signed(v, newNonce(t), now().UnixNano(), method, path, []byte(body))}
	}
	setClock(t, t0.Add(time.Second))
	requests := []held{
		hold("POST", "/v1/admin/sessions", `{"name":"deploy"}`),
		hold("POST", "/v1/admin/grants", `{"session":"deploy","entry":"vps"}`),
	}
	for _, h := range requests {
		if r := e.do(t, h.method, h.path, h.body, h.header); r.status/100 != 2 {
			t.Fatalf("original %s %s: %d %s", h.method, h.path, r.status, r.body)
		}
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	setClock(t, t0.Add(2*time.Second))
	second, err := Start(dir, v)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })
	e = &testEnv{dir: dir, vault: v, broker: second, client: socketClient(SocketPath(dir))}
	for _, h := range requests {
		r := e.do(t, h.method, h.path, h.body, h.header)
		if r.status != http.StatusUnauthorized {
			t.Errorf("replayed %s %s on the restarted broker: %d %s", h.method, h.path, r.status, r.body)
		}
		assertNoResponseProof(t, "replay "+h.path, r)
	}
	if got := e.grants(t); len(got.Sessions) != 0 {
		t.Fatalf("restarted broker has sessions %+v, want none", got.Sessions)
	}
}

// A broker refuses a request stamped before it started, even inside the
// window and with an unknown nonce, and accepts one stamped at its start.
func TestRequestStampedBeforeStartIsRefused(t *testing.T) {
	start := time.Now().Add(time.Hour)
	setClock(t, start)
	e := newEnv(t)
	setClock(t, start.Add(10*time.Second))

	body := []byte(`{"name":"early"}`)
	early := start.Add(-time.Nanosecond).UnixNano()
	if r := e.do(t, "POST", "/v1/admin/sessions", body, signed(e.vault, newNonce(t), early, "POST", "/v1/admin/sessions", body)); r.status != http.StatusUnauthorized {
		t.Fatalf("request stamped before start: %d %s", r.status, r.body)
	}
	body = []byte(`{"name":"ontime"}`)
	n := newNonce(t)
	r := e.do(t, "POST", "/v1/admin/sessions", body, signed(e.vault, n, start.UnixNano(), "POST", "/v1/admin/sessions", body))
	if r.status != http.StatusCreated {
		t.Fatalf("request stamped at start: %d %s", r.status, r.body)
	}
	assertResponseProof(t, e.vault, n, r)
	if got := e.grants(t); len(got.Sessions) != 1 || got.Sessions[0].Name != "ontime" {
		t.Fatalf("sessions = %+v, want only ontime", got.Sessions)
	}
	_, lines := readAudit(t, e.dir)
	if lines[0].Operation != "session-create" || lines[0].Outcome != "denied" {
		t.Fatalf("first audit line = %+v, want the refused early request", lines[0])
	}
}
