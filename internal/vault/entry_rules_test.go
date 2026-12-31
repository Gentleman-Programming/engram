package vault

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func validHTTPEntry() Entry {
	return Entry{
		Name: "api",
		Kind: KindHTTPCredential,
		Metadata: Metadata{
			AllowedHosts:   []string{"api.example.com", "staging.example.com:8443"},
			HeaderTemplate: "Authorization: Bearer " + SecretPlaceholder,
		},
		Secret: NewSecret([]byte(testValue)),
	}
}

func validWebLoginEntry() Entry {
	return Entry{
		Name:     "login",
		Kind:     KindWebLogin,
		Metadata: Metadata{User: "qa", AllowedOrigin: "https://app.example.com"},
		Secret:   NewSecret([]byte(testValue)),
	}
}

func validSSHEntry() Entry {
	return Entry{
		Name:     "vps",
		Kind:     KindSSHTarget,
		Metadata: Metadata{Host: "100.1.2.3", Port: 22, User: "deco"},
	}
}

func TestPutAcceptsValidEntryOfEachKind(t *testing.T) {
	accepted := map[string]Entry{
		"ssh-target": validSSHEntry(),
		"ssh-target without port, with key": func() Entry {
			e := validSSHEntry()
			e.Name, e.Metadata.Port, e.Secret = "vps-key", 0, NewSecret([]byte(testValue))
			return e
		}(),
		"http-credential": validHTTPEntry(),
		"web-login":       validWebLoginEntry(),
		"web-login with port": func() Entry {
			e := validWebLoginEntry()
			e.Name, e.Metadata.AllowedOrigin = "login-port", "https://app.example.com:8443"
			return e
		}(),
		"web-login on http localhost": func() Entry {
			e := validWebLoginEntry()
			e.Name, e.Metadata.AllowedOrigin = "login-local", "http://localhost:3000"
			return e
		}(),
		"web-login on http 127.0.0.1": func() Entry {
			e := validWebLoginEntry()
			e.Name, e.Metadata.AllowedOrigin = "login-loop", "http://127.0.0.1"
			return e
		}(),
	}
	v, err := Create(filepath.Join(t.TempDir(), "vault"), testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for name, e := range accepted {
		if err := v.Put(e); err != nil {
			t.Errorf("Put %s: %v", name, err)
		}
	}
	if got := len(mustList(t, v)); got != len(accepted) {
		t.Fatalf("List has %d entries, want %d", got, len(accepted))
	}
}

func TestPutRejectsInvalidEntry(t *testing.T) {
	// value is the offending input; the error text must never contain it.
	cases := []struct {
		name  string
		entry Entry
		field string
		value string
	}{
		{"ssh without host", with(validSSHEntry(), func(m *Metadata) { m.Host = "" }), "host", ""},
		{"ssh without user", with(validSSHEntry(), func(m *Metadata) { m.User = "" }), "user", ""},
		{"ssh negative port", with(validSSHEntry(), func(m *Metadata) { m.Port = -1 }), "port", ""},
		{"ssh port too high", with(validSSHEntry(), func(m *Metadata) { m.Port = 65536 }), "port", ""},
		{"ssh with header template", with(validSSHEntry(), func(m *Metadata) { m.HeaderTemplate = "sk-live-hidden" }), "header_template", "sk-live-hidden"},
		{"ssh with allowed hosts", with(validSSHEntry(), func(m *Metadata) { m.AllowedHosts = []string{"sk-live-hidden"} }), "allowed_hosts", "sk-live-hidden"},
		{"ssh with allowed origin", with(validSSHEntry(), func(m *Metadata) { m.AllowedOrigin = "https://sk-live-hidden" }), "allowed_origin", "sk-live-hidden"},

		{"http without secret", func() Entry { e := validHTTPEntry(); e.Secret = Secret{}; return e }(), "secret", ""},
		{"http without allowed hosts", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = nil }), "allowed_hosts", ""},
		{"http empty allowed host", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{""} }), "allowed_hosts", ""},
		{"http host with scheme", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"https://evil-scheme.example.com"} }), "allowed_hosts", "evil-scheme.example.com"},
		{"http host with path", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"evil-path.example.com/v1"} }), "allowed_hosts", "evil-path.example.com"},
		{"http host wildcard", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"*.evil-wild.example.com"} }), "allowed_hosts", "evil-wild.example.com"},
		{"http host whitespace", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"evil space.example.com"} }), "allowed_hosts", "evil space"},
		{"http host user info", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"me@evil-user.example.com"} }), "allowed_hosts", "evil-user.example.com"},
		{"http host bad port", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"evil-port.example.com:70000"} }), "allowed_hosts", "evil-port.example.com"},
		{"http host empty port", with(validHTTPEntry(), func(m *Metadata) { m.AllowedHosts = []string{"evil-port.example.com:"} }), "allowed_hosts", "evil-port.example.com"},
		{"http template without placeholder", with(validHTTPEntry(), func(m *Metadata) { m.HeaderTemplate = "Authorization: Bearer sk-live-hidden" }), "header_template", "sk-live-hidden"},
		{"http template placeholder twice", with(validHTTPEntry(), func(m *Metadata) {
			m.HeaderTemplate = "X-A: " + SecretPlaceholder + " sk-live-hidden " + SecretPlaceholder
		}), "header_template", "sk-live-hidden"},
		{"http with user", with(validHTTPEntry(), func(m *Metadata) { m.User = "sk-live-hidden" }), "user", "sk-live-hidden"},
		{"http with host", with(validHTTPEntry(), func(m *Metadata) { m.Host = "sk-live-hidden" }), "host", "sk-live-hidden"},

		{"web without secret", func() Entry { e := validWebLoginEntry(); e.Secret = Secret{}; return e }(), "secret", ""},
		{"web without user", with(validWebLoginEntry(), func(m *Metadata) { m.User = "" }), "user", ""},
		{"web without origin", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "" }), "allowed_origin", ""},
		{"web origin with path", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "https://evil-path.example.com/login" }), "allowed_origin", "evil-path.example.com"},
		{"web origin trailing slash", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "https://evil-slash.example.com/" }), "allowed_origin", "evil-slash.example.com"},
		{"web origin with query", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "https://evil-query.example.com?a=1" }), "allowed_origin", "evil-query.example.com"},
		{"web origin with user info", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "https://me:pw@evil-user.example.com" }), "allowed_origin", "evil-user.example.com"},
		{"web origin http remote", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "http://evil-plain.example.com" }), "allowed_origin", "evil-plain.example.com"},
		{"web origin other scheme", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "ftp://evil-ftp.example.com" }), "allowed_origin", "evil-ftp.example.com"},
		{"web origin bare host", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "evil-bare.example.com" }), "allowed_origin", "evil-bare.example.com"},
		{"web origin bad port", with(validWebLoginEntry(), func(m *Metadata) { m.AllowedOrigin = "https://evil-port.example.com:0" }), "allowed_origin", "evil-port.example.com"},
		{"web with header template", with(validWebLoginEntry(), func(m *Metadata) { m.HeaderTemplate = "sk-live-hidden" }), "header_template", "sk-live-hidden"},
		{"web with port", with(validWebLoginEntry(), func(m *Metadata) { m.Port = 443 }), "port", ""},
	}

	dir := filepath.Join(t.TempDir(), "vault")
	v, err := Create(dir, testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := v.Put(tc.entry)
			var invalid *InvalidEntryError
			if !errors.As(err, &invalid) {
				t.Fatalf("Put: err = %v, want *InvalidEntryError", err)
			}
			if invalid.Field != tc.field {
				t.Fatalf("Field = %q, want %q (err %v)", invalid.Field, tc.field, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.field) {
				t.Fatalf("error %q does not name the field %q", msg, tc.field)
			}
			if tc.value != "" && strings.Contains(msg, tc.value) {
				t.Fatalf("error %q contains the offending value", msg)
			}
			assertNoLeak(t, msg)
		})
	}
	if got := mustList(t, v); len(got) != 0 {
		t.Fatalf("rejected entries were stored: %+v", got)
	}
}

func with(e Entry, change func(m *Metadata)) Entry {
	e.Metadata = e.Metadata.clone()
	change(&e.Metadata)
	return e
}
