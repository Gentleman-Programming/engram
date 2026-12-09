package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	testPass  = "correct horse battery staple"
	testValue = "s3cr3t-value-0123456789"
)

// TestMain lowers the KDF cost so the suite runs fast. The production default
// is still exercised by TestOpenRejectsLoweredIterations.
func TestMain(m *testing.M) {
	iterations = 1000
	os.Exit(m.Run())
}

// diskFile mirrors the on-disk layout so tests can inspect and tamper with it.
type diskFile struct {
	Header       json.RawMessage `json:"header"`
	HeaderSHA256 []byte          `json:"header_sha256"`
	KeyCheck     []byte          `json:"key_check"`
	WrappedKey   []byte          `json:"wrapped_key"`
	Payload      []byte          `json:"payload"`
}

func readDisk(t *testing.T, dir string) (raw []byte, f diskFile) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("read vault file: %v", err)
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse vault file: %v", err)
	}
	return raw, f
}

func writeRaw(t *testing.T, dir string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, FileName), raw, 0o600); err != nil {
		t.Fatalf("write vault file: %v", err)
	}
}

func newVaultWithEntry(t *testing.T) (string, *Vault) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "vault")
	v, err := Create(dir, testPass)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	err = v.Put(Entry{
		Name: "prod-api",
		Kind: KindHTTPCredential,
		Metadata: Metadata{
			AllowedHosts:   []string{"api.example.com"},
			HeaderTemplate: "Authorization: Bearer {secret}",
		},
		Secret: NewSecret([]byte(testValue)),
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return dir, v
}

func useValue(t *testing.T, v *Vault, name string) string {
	t.Helper()
	var got string
	if err := v.Use(name, func(secret []byte) error {
		got = string(secret)
		return nil
	}); err != nil {
		t.Fatalf("Use(%q): %v", name, err)
	}
	return got
}

func TestCreateOpenRoundTrip(t *testing.T) {
	dir, v := newVaultWithEntry(t)
	if err := v.Put(Entry{
		Name:     "vps",
		Kind:     KindSSHTarget,
		Metadata: Metadata{Host: "100.1.2.3", Port: 22, User: "deco"},
	}); err != nil {
		t.Fatalf("Put ssh-target: %v", err)
	}

	reopened, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := useValue(t, reopened, "prod-api"); got != testValue {
		t.Fatalf("Use after reopen = %q, want stored value", got)
	}
	want := []EntryInfo{
		{Name: "prod-api", Kind: KindHTTPCredential, Metadata: Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "Authorization: Bearer {secret}"}, HasSecret: true},
		{Name: "vps", Kind: KindSSHTarget, Metadata: Metadata{Host: "100.1.2.3", Port: 22, User: "deco"}},
	}
	got := mustList(t, reopened)
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("List after reopen:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestCreateOverExistingVaultFails(t *testing.T) {
	dir, _ := newVaultWithEntry(t)
	before, _ := readDisk(t, dir)

	_, err := Create(dir, "another passphrase")
	if !errors.Is(err, ErrVaultExists) {
		t.Fatalf("Create over existing: err = %v, want ErrVaultExists", err)
	}
	after, _ := readDisk(t, dir)
	if !bytes.Equal(before, after) {
		t.Fatal("Create over existing vault changed the file")
	}
}

func TestOpenMissingVault(t *testing.T) {
	_, err := Open(t.TempDir(), testPass)
	if !errors.Is(err, ErrNoVault) {
		t.Fatalf("Open missing: err = %v, want ErrNoVault", err)
	}
}

func TestOpenWrongPassphrase(t *testing.T) {
	dir, _ := newVaultWithEntry(t)
	v, err := Open(dir, "wrong passphrase")
	if !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("Open wrong passphrase: err = %v, want ErrWrongPassphrase", err)
	}
	if errors.Is(err, ErrTampered) {
		t.Fatal("wrong passphrase must not be reported as tampering")
	}
	if v != nil {
		t.Fatal("Open with wrong passphrase returned a vault")
	}
	assertNoLeak(t, err.Error())
}

func TestOpenTamperedFile(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(f *diskFile)
	}{
		{"payload", func(f *diskFile) { f.Payload[len(f.Payload)-1] ^= 0x01 }},
		{"wrapped key", func(f *diskFile) { f.WrappedKey[len(f.WrappedKey)-1] ^= 0x01 }},
		{"header", func(f *diskFile) {
			// Change the salt inside the header while keeping it valid JSON.
			i := bytes.Index(f.Header, []byte(`"salt":"`)) + len(`"salt":"`)
			if f.Header[i] == 'A' {
				f.Header[i] = 'B'
			} else {
				f.Header[i] = 'A'
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := newVaultWithEntry(t)
			_, f := readDisk(t, dir)
			tc.tamper(&f)
			raw, err := json.Marshal(f)
			if err != nil {
				t.Fatalf("marshal tampered file: %v", err)
			}
			writeRaw(t, dir, raw)

			v, err := Open(dir, testPass)
			if !errors.Is(err, ErrTampered) {
				t.Fatalf("Open tampered %s: err = %v, want ErrTampered", tc.name, err)
			}
			if errors.Is(err, ErrWrongPassphrase) {
				t.Fatalf("tampered %s reported as wrong passphrase", tc.name)
			}
			if v != nil {
				t.Fatal("Open of tampered file returned a vault")
			}
			assertNoLeak(t, err.Error())
		})
	}
}

func TestOpenRejectsLoweredIterations(t *testing.T) {
	// The vault below was written with the lowered test cost. With the
	// production default restored, Open must refuse it as a downgrade.
	dir, _ := newVaultWithEntry(t)
	saved := iterations
	iterations = defaultIterations
	t.Cleanup(func() { iterations = saved })

	_, err := Open(dir, testPass)
	if !errors.Is(err, ErrTampered) {
		t.Fatalf("Open lowered-iteration vault: err = %v, want ErrTampered", err)
	}
	if !strings.Contains(err.Error(), "iteration") {
		t.Fatalf("downgrade error should name the iteration count: %v", err)
	}
}

func TestProductionDefaults(t *testing.T) {
	if defaultIterations != 600000 {
		t.Fatalf("defaultIterations = %d, want 600000", defaultIterations)
	}
	dir, _ := newVaultWithEntry(t)
	_, f := readDisk(t, dir)
	var h struct {
		Version    int    `json:"version"`
		KDF        string `json:"kdf"`
		Iterations int    `json:"iterations"`
		Salt       []byte `json:"salt"`
	}
	if err := json.Unmarshal(f.Header, &h); err != nil {
		t.Fatalf("parse header: %v", err)
	}
	if h.Version != 1 || h.KDF != "pbkdf2-sha256" || h.Iterations != iterations || len(h.Salt) != 16 {
		t.Fatalf("header = %+v, want version 1, pbkdf2-sha256, %d iterations, 16-byte salt", h, iterations)
	}
	// 12-byte nonce + 32-byte data key + 16-byte GCM tag.
	if len(f.WrappedKey) != 12+32+16 {
		t.Fatalf("wrapped key length = %d, want 60", len(f.WrappedKey))
	}
}

func TestFileHoldsNoPlaintext(t *testing.T) {
	dir, _ := newVaultWithEntry(t)
	raw, _ := readDisk(t, dir)
	for _, needle := range []string{testValue, testPass, "prod-api", "api.example.com"} {
		if bytes.Contains(raw, []byte(needle)) {
			t.Fatalf("vault file contains plaintext %q", needle)
		}
		b64 := base64.StdEncoding.EncodeToString([]byte(needle))
		if bytes.Contains(raw, []byte(b64[:len(b64)-4])) {
			t.Fatalf("vault file contains base64 of %q", needle)
		}
	}
}

func TestSameContentEncryptsDifferently(t *testing.T) {
	dir, v := newVaultWithEntry(t)
	_, first := readDisk(t, dir)
	if err := v.Put(Entry{
		Name: "prod-api",
		Kind: KindHTTPCredential,
		Metadata: Metadata{
			AllowedHosts:   []string{"api.example.com"},
			HeaderTemplate: "Authorization: Bearer {secret}",
		},
		Secret: NewSecret([]byte(testValue)),
	}); err != nil {
		t.Fatalf("Put same content: %v", err)
	}
	_, second := readDisk(t, dir)
	if bytes.Equal(first.Payload, second.Payload) {
		t.Fatal("two writes of the same content produced identical payload ciphertext")
	}
	if bytes.Equal(first.Payload[:12], second.Payload[:12]) {
		t.Fatal("payload nonce was reused")
	}
}

func TestListExposesNoValue(t *testing.T) {
	_, v := newVaultWithEntry(t)
	list := mustList(t, v)
	if len(list) != 1 || list[0].Name != "prod-api" || list[0].Kind != KindHTTPCredential || !list[0].HasSecret {
		t.Fatalf("List = %+v", list)
	}
	out, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	if strings.Contains(string(out), testValue) {
		t.Fatalf("List output contains the secret value: %s", out)
	}
}

func TestPutReplacesAndRemoveDeletes(t *testing.T) {
	dir, v := newVaultWithEntry(t)
	if err := v.Put(Entry{
		Name:     "prod-api",
		Kind:     KindHTTPCredential,
		Metadata: Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "Authorization: Bearer {secret}"},
		Secret:   NewSecret([]byte("rotated")),
	}); err != nil {
		t.Fatalf("Put replace: %v", err)
	}
	if got := useValue(t, v, "prod-api"); got != "rotated" {
		t.Fatalf("Use after replace = %q, want rotated", got)
	}
	if err := v.Remove("prod-api"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := v.Remove("prod-api"); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("Remove missing: err = %v, want ErrEntryNotFound", err)
	}
	if err := v.Use("prod-api", func([]byte) error { return nil }); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("Use removed: err = %v, want ErrEntryNotFound", err)
	}
	reopened, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := mustList(t, reopened); len(got) != 0 {
		t.Fatalf("List after remove and reopen = %+v, want empty", got)
	}
}

func TestUseZeroesHandedCopy(t *testing.T) {
	_, v := newVaultWithEntry(t)
	var handed []byte
	sentinel := errors.New("callback error")
	err := v.Use("prod-api", func(secret []byte) error {
		if string(secret) != testValue {
			t.Fatalf("callback got %q, want stored value", secret)
		}
		handed = secret
		secret[0] = 'X' // mutating the copy must not change the stored value
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Use returned %v, want the callback error", err)
	}
	if !bytes.Equal(handed, make([]byte, len(testValue))) {
		t.Fatalf("copy handed to the callback was not zeroed: %q", handed)
	}
	if got := useValue(t, v, "prod-api"); got != testValue {
		t.Fatalf("stored value changed through the copy: %q", got)
	}
}

func TestChangePassphrase(t *testing.T) {
	dir, v := newVaultWithEntry(t)
	_, before := readDisk(t, dir)

	const newPass = "a brand new passphrase"
	if err := v.ChangePassphrase(newPass); err != nil {
		t.Fatalf("ChangePassphrase: %v", err)
	}
	raw, after := readDisk(t, dir)
	if !bytes.Equal(before.Payload, after.Payload) {
		t.Fatal("ChangePassphrase re-encrypted the payload")
	}
	if bytes.Equal(before.WrappedKey, after.WrappedKey) {
		t.Fatal("ChangePassphrase did not rewrap the data key")
	}
	if bytes.Contains(raw, []byte(newPass)) {
		t.Fatal("vault file contains the new passphrase")
	}
	if _, err := Open(dir, testPass); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("Open with old passphrase: err = %v, want ErrWrongPassphrase", err)
	}
	reopened, err := Open(dir, newPass)
	if err != nil {
		t.Fatalf("Open with new passphrase: %v", err)
	}
	if got := useValue(t, reopened, "prod-api"); got != testValue {
		t.Fatalf("Use after passphrase change = %q", got)
	}
}

func TestEmptyPassphraseRejected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vault")
	if _, err := Create(dir, ""); !errors.Is(err, ErrEmptyPassphrase) {
		t.Fatalf("Create empty passphrase: err = %v, want ErrEmptyPassphrase", err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Create with empty passphrase wrote a file: %v", err)
	}
	_, v := newVaultWithEntry(t)
	if err := v.ChangePassphrase(""); !errors.Is(err, ErrEmptyPassphrase) {
		t.Fatalf("ChangePassphrase empty: err = %v, want ErrEmptyPassphrase", err)
	}
}

func TestFileAndDirectoryModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	dir, _ := newVaultWithEntry(t)
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("file mode = %o, want 600", got)
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := di.Mode().Perm(); got != 0o700 {
		t.Fatalf("directory mode = %o, want 700", got)
	}
}

func TestNoTemporaryFilesLeft(t *testing.T) {
	dir, _ := newVaultWithEntry(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != FileName || entries[1].Name() != LockFileName {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("vault directory = %v, want only %s and %s", names, FileName, LockFileName)
	}
}

func TestEntryValidation(t *testing.T) {
	dir, v := newVaultWithEntry(t)

	badNames := []string{"", "has space", "slash/name", "-leading-dash", ".hidden", "ñandú", strings.Repeat("a", 65)}
	for _, name := range badNames {
		err := v.Put(Entry{Name: name, Kind: KindSSHTarget})
		if !errors.Is(err, ErrInvalidName) {
			t.Errorf("Put name %q: err = %v, want ErrInvalidName", name, err)
		}
	}
	for _, name := range []string{"a", "prod_api.v2-eu", strings.Repeat("a", 64)} {
		if err := v.Put(Entry{Name: name, Kind: KindSSHTarget, Metadata: Metadata{Host: "10.0.0.1", User: "deco"}}); err != nil {
			t.Errorf("Put valid name %q: %v", name, err)
		}
	}
	for _, kind := range []Kind{"", "ftp", "SSH-TARGET"} {
		err := v.Put(Entry{Name: "ok", Kind: kind, Secret: NewSecret([]byte(testValue))})
		if !errors.Is(err, ErrInvalidKind) {
			t.Errorf("Put kind %q: err = %v, want ErrInvalidKind", kind, err)
		}
		if err != nil && strings.Contains(err.Error(), testValue) {
			t.Errorf("validation error leaks the value: %v", err)
		}
	}
	if err := v.Put(Entry{Name: "login", Kind: KindWebLogin, Metadata: Metadata{AllowedOrigin: "https://app.example.com", User: "qa"}, Secret: NewSecret([]byte(testValue))}); err != nil {
		t.Errorf("Put web-login: %v", err)
	}
	if err := v.Remove("bad name"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("Remove invalid name: err = %v, want ErrInvalidName", err)
	}
	// Rejected writes leave the previously valid entries untouched.
	reopened, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := useValue(t, reopened, "prod-api"); got != testValue {
		t.Fatalf("existing entry changed: %q", got)
	}
}

func assertNoLeak(t *testing.T, msg string) {
	t.Helper()
	for _, needle := range []string{testValue, testPass} {
		if strings.Contains(msg, needle) {
			t.Fatalf("error message leaks %q: %s", needle, msg)
		}
	}
}
