package vault

import (
	"errors"
	"path/filepath"
	"testing"
)

const testTS int64 = 1765280000

func TestRequestProofVerifiesOnlyForTheSameFields(t *testing.T) {
	_, v := newVaultWithEntry(t)
	nonce := []byte("0123456789abcdef")
	body := []byte(`{"session":"agent","entry":"vps"}`)
	proof := v.RequestProof(nonce, testTS, "POST", "/v1/admin/grants", body)
	if len(proof) != 32 {
		t.Fatalf("proof is %d bytes, want 32", len(proof))
	}
	if !v.VerifyRequestProof(nonce, testTS, "POST", "/v1/admin/grants", body, proof) {
		t.Fatalf("proof does not verify for the same fields")
	}

	cases := map[string]func() bool{
		"nonce": func() bool {
			return v.VerifyRequestProof([]byte("another nonce..."), testTS, "POST", "/v1/admin/grants", body, proof)
		},
		"timestamp": func() bool { return v.VerifyRequestProof(nonce, testTS+1, "POST", "/v1/admin/grants", body, proof) },
		"method":    func() bool { return v.VerifyRequestProof(nonce, testTS, "DELETE", "/v1/admin/grants", body, proof) },
		"path":      func() bool { return v.VerifyRequestProof(nonce, testTS, "POST", "/v1/admin/sessions", body, proof) },
		"body": func() bool {
			return v.VerifyRequestProof(nonce, testTS, "POST", "/v1/admin/grants", []byte(`{"session":"agent","entry":"db"}`), proof)
		},
		// Length prefixes keep field boundaries: moving bytes between
		// adjacent fields must not give the same proof.
		"boundary": func() bool {
			return v.VerifyRequestProof(nonce, testTS, "POST", "/v1/admin/grant", append([]byte("s"), body...), proof)
		},
		"truncated proof": func() bool {
			return v.VerifyRequestProof(nonce, testTS, "POST", "/v1/admin/grants", body, proof[:31])
		},
		// A response proof over the same bytes is not a request proof.
		"used as response": func() bool { return v.VerifyResponseProof(nonce, 200, body, proof) },
	}
	for name, verify := range cases {
		if verify() {
			t.Errorf("proof still verifies after changing the %s", name)
		}
	}
}

func TestResponseProofVerifiesOnlyForTheSameFields(t *testing.T) {
	_, v := newVaultWithEntry(t)
	nonce := []byte("0123456789abcdef")
	body := []byte(`{"session":"agent","entry":"vps"}` + "\n")
	proof := v.ResponseProof(nonce, 200, body)
	if len(proof) != 32 || !v.VerifyResponseProof(nonce, 200, body, proof) {
		t.Fatalf("response proof does not verify for the same fields")
	}
	cases := map[string]func() bool{
		"nonce":  func() bool { return v.VerifyResponseProof([]byte("another nonce..."), 200, body, proof) },
		"status": func() bool { return v.VerifyResponseProof(nonce, 404, body, proof) },
		"body":   func() bool { return v.VerifyResponseProof(nonce, 200, body[1:], proof) },
		"used as request": func() bool {
			return v.VerifyRequestProof(nonce, 200, "", "", body, proof)
		},
	}
	for name, verify := range cases {
		if verify() {
			t.Errorf("response proof still verifies after changing the %s", name)
		}
	}
}

func TestProofDiffersBetweenVaults(t *testing.T) {
	_, a := newVaultWithEntry(t)
	b, err := Create(filepath.Join(t.TempDir(), "other"), testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	nonce := []byte("nonce")
	proof := a.RequestProof(nonce, testTS, "GET", "/v1/admin/grants", nil)
	if b.VerifyRequestProof(nonce, testTS, "GET", "/v1/admin/grants", nil, proof) {
		t.Fatalf("a request proof from one vault verifies on another vault with the same passphrase")
	}
	resp := a.ResponseProof(nonce, 200, nil)
	if b.VerifyResponseProof(nonce, 200, nil, resp) {
		t.Fatalf("a response proof from one vault verifies on another vault")
	}

	// Two handles on the same vault file share the data key.
	same, err := Open(a.dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !same.VerifyRequestProof(nonce, testTS, "GET", "/v1/admin/grants", nil, proof) || !same.VerifyResponseProof(nonce, 200, nil, resp) {
		t.Fatalf("a proof does not verify on another handle of the same vault")
	}
}

func TestCloseZeroesKeyAndStopsEveryOperation(t *testing.T) {
	_, v := newVaultWithEntry(t)
	key := v.dataKey
	v.Close()
	for i, b := range key {
		if b != 0 {
			t.Fatalf("data key byte %d is not zero after Close", i)
		}
	}
	v.Close() // closing twice is harmless

	if _, err := v.List(); !errors.Is(err, ErrClosed) {
		t.Errorf("List after Close: err = %v, want ErrClosed", err)
	}
	if _, err := v.Entry("prod-api"); !errors.Is(err, ErrClosed) {
		t.Errorf("Entry after Close: err = %v, want ErrClosed", err)
	}
	if err := v.Put(sshEntry("new")); !errors.Is(err, ErrClosed) {
		t.Errorf("Put after Close: err = %v, want ErrClosed", err)
	}
	if err := v.Remove("prod-api"); !errors.Is(err, ErrClosed) {
		t.Errorf("Remove after Close: err = %v, want ErrClosed", err)
	}
	called := false
	if err := v.Use("prod-api", func([]byte) error { called = true; return nil }); !errors.Is(err, ErrClosed) || called {
		t.Errorf("Use after Close: err = %v, called = %v; want ErrClosed and no call", err, called)
	}
	if err := v.ChangePassphrase("new passphrase"); !errors.Is(err, ErrClosed) {
		t.Errorf("ChangePassphrase after Close: err = %v, want ErrClosed", err)
	}
	if p := v.RequestProof([]byte("n"), testTS, "GET", "/", nil); p != nil {
		t.Errorf("RequestProof after Close = %x, want nil", p)
	}
	if p := v.ResponseProof([]byte("n"), 200, nil); p != nil {
		t.Errorf("ResponseProof after Close = %x, want nil", p)
	}
	if v.VerifyRequestProof([]byte("n"), testTS, "GET", "/", nil, make([]byte, 32)) || v.VerifyResponseProof([]byte("n"), 200, nil, make([]byte, 32)) {
		t.Errorf("a proof verifies after Close")
	}
}

func TestEntryReturnsMetadataWithoutValue(t *testing.T) {
	_, v := newVaultWithEntry(t)
	if err := v.Put(Entry{Name: "vps", Kind: KindSSHTarget, Metadata: Metadata{Host: "10.0.0.1", Port: 2222, User: "deco"}}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := v.Entry("vps")
	if err != nil {
		t.Fatalf("Entry: %v", err)
	}
	want := EntryInfo{Name: "vps", Kind: KindSSHTarget, Metadata: Metadata{Host: "10.0.0.1", Port: 2222, User: "deco"}}
	if got.Name != want.Name || got.Kind != want.Kind || got.Metadata.Host != want.Metadata.Host ||
		got.Metadata.Port != want.Metadata.Port || got.Metadata.User != want.Metadata.User || got.HasSecret {
		t.Fatalf("Entry = %+v, want %+v", got, want)
	}
	api, err := v.Entry("prod-api")
	if err != nil || !api.HasSecret || api.Kind != KindHTTPCredential {
		t.Fatalf("Entry(prod-api) = %+v, %v", api, err)
	}
	if _, err := v.Entry("missing"); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("Entry(missing): err = %v, want ErrEntryNotFound", err)
	}
	if _, err := v.Entry("-bad name"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("Entry(invalid): err = %v, want ErrInvalidName", err)
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"a", "vps-1", "agent.session_2", "A0"} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "-a", ".a", "a b", "a/b", "ä"} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true", bad)
		}
	}
}
