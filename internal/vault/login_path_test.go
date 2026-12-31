package vault

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebLoginPathIsOptionalAndValidated(t *testing.T) {
	v, err := Create(filepath.Join(t.TempDir(), "vault"), testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, path := range []string{"", "/", "/login", "/auth/sign-in", "/a.b/c_d-e", "/caf%C3%A9/%20x", "/login?next=/home", "/sign-in?next=%2Fhome&tenant=a", "/" + strings.Repeat("a", 2047)} {
		e := with(validWebLoginEntry(), func(m *Metadata) { m.LoginPath = path })
		if err := v.Put(e); err != nil {
			t.Errorf("Put with login_path %q: %v", path, err)
			continue
		}
		info, err := v.Entry(e.Name)
		if err != nil || info.Metadata.LoginPath != path {
			t.Errorf("login_path %q stored as %q (%v)", path, info.Metadata.LoginPath, err)
		}
	}
	for _, path := range []string{
		"login", "//evil-host.example.com/login", "/\\evil-host.example.com", "https://evil-host.example.com/login",
		"/a/../admin", "/..", "/a/..", "/login\r\nX: y", "/login\n", "/login\x00", "/login\x7f",
		"/" + strings.Repeat("a", 2048), "/login#top", "/login?next=/home#top", "/a%2fb?x=1", "/a/../b?x=1", "/login?x=\u202e", "/a%2fevil-host", "/a%2Fb", "/a%5cb", "/a%5Cb",
		"/login\u2028", "/login\u2029", "/login\u202e", "/login\u2066", "/login\u200f", "/login\u0085", "/login\xff",
	} {
		e := with(validWebLoginEntry(), func(m *Metadata) { m.LoginPath = path })
		err := v.Put(e)
		var invalid *InvalidEntryError
		if !errors.As(err, &invalid) || invalid.Field != "login_path" {
			t.Errorf("login_path %q: err = %v, want an invalid login_path", path, err)
			continue
		}
		if strings.Contains(err.Error(), "evil-host") {
			t.Errorf("error %q repeats the value", err)
		}
	}
	for _, kind := range []Entry{validSSHEntry(), validHTTPEntry()} {
		e := with(kind, func(m *Metadata) { m.LoginPath = "/login" })
		var invalid *InvalidEntryError
		if err := v.Put(e); !errors.As(err, &invalid) || invalid.Field != "login_path" {
			t.Errorf("%s with login_path: err = %v", kind.Kind, err)
		}
	}
}

// A vault written before login_path existed has no such key in its
// entries; it must open and list exactly as before.
func TestVaultWrittenBeforeLoginPathStillWorks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vault")
	v, err := Create(dir, testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	old := `{"entries":[` +
		`{"name":"app","kind":"web-login","metadata":{"user":"qa","allowed_origin":"https://app.example.com"},"value":"` + base64.StdEncoding.EncodeToString([]byte(testValue)) + `"},` +
		`{"name":"vps","kind":"ssh-target","metadata":{"host":"100.1.2.3","port":22,"user":"deco"}}]}`
	_, f := readDisk(t, dir)
	sealed, err := seal(v.dataKey, []byte(old), f.Header)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	f.Payload = sealed
	raw, _ := json.Marshal(f)
	writeRaw(t, dir, raw)
	v.Close()

	reopened, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got := mustList(t, reopened)
	want := []EntryInfo{
		{Name: "app", Kind: KindWebLogin, Metadata: Metadata{User: "qa", AllowedOrigin: "https://app.example.com"}, HasSecret: true},
		{Name: "vps", Kind: KindSSHTarget, Metadata: Metadata{Host: "100.1.2.3", Port: 22, User: "deco"}},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("List = %s\nwant   %s", gotJSON, wantJSON)
	}
	if strings.Contains(string(gotJSON), "login_path") {
		t.Fatalf("an entry without a login path lists one: %s", gotJSON)
	}
	if useValue(t, reopened, "app") != testValue {
		t.Fatalf("the old entry's value changed")
	}
}
