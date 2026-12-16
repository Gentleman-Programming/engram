package vault

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// An unlocked Vault holds the data key and every secret in unexported fields,
// which fmt and slog would otherwise print through reflection.
func TestVaultRedactsWhenFormatted(t *testing.T) {
	_, v := newVaultWithEntry(t)
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("opened", "vault", v, "value", *v)
	decimal := strings.Trim(fmt.Sprintf("%d", []byte(testValue)), "[]")
	outputs := map[string]string{
		"%v":        fmt.Sprintf("%v", v),
		"%+v":       fmt.Sprintf("%+v", v),
		"%#v":       fmt.Sprintf("%#v", v),
		"%s":        fmt.Sprintf("%s", v),
		"value %v":  fmt.Sprintf("%v", *v),
		"value %+v": fmt.Sprintf("%+v", *v),
		"value %#v": fmt.Sprintf("%#v", *v),
		"slog":      buf.String(),
	}
	for name, out := range outputs {
		if strings.Contains(out, decimal) || strings.Contains(out, testValue) {
			t.Errorf("%s of Vault leaks the secret value: %s", name, out)
		}
		if !strings.Contains(out, redacted) {
			t.Errorf("%s of Vault = %q, want it to contain %q", name, out, redacted)
		}
	}
}

// The header checksum is unkeyed, so this test recomputes it: only the GCM
// additional authenticated data can then detect the changed header bytes.
func TestHeaderBytesAreAuthenticated(t *testing.T) {
	dir, _ := newVaultWithEntry(t)
	_, f := readDisk(t, dir)
	f.Header = append([]byte(" "), f.Header...) // same values, different bytes
	sum := sha256.Sum256(f.Header)
	f.HeaderSHA256 = sum[:]
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	writeRaw(t, dir, raw)
	if _, err := Open(dir, testPass); !errors.Is(err, ErrTampered) {
		t.Fatalf("err = %v, want ErrTampered", err)
	}
}

// A planted file must not be able to make Open spend unbounded time in the
// key derivation.
func TestOpenRejectsExcessiveIterations(t *testing.T) {
	dir, _ := newVaultWithEntry(t)
	_, f := readDisk(t, dir)
	var hdr header
	if err := json.Unmarshal(f.Header, &hdr); err != nil {
		t.Fatalf("parse header: %v", err)
	}
	hdr.Iterations = maxIterations + 1
	var err error
	if f.Header, err = json.Marshal(hdr); err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	sum := sha256.Sum256(f.Header)
	f.HeaderSHA256 = sum[:]
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	writeRaw(t, dir, raw)

	start := time.Now()
	_, err = Open(dir, testPass)
	if !errors.Is(err, ErrTampered) {
		t.Fatalf("err = %v, want ErrTampered", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Open took %v; the count must be rejected before deriving a key", elapsed)
	}
}

func mustList(t *testing.T, v *Vault) []EntryInfo {
	t.Helper()
	entries, err := v.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return entries
}

// List reads the file each time, so a file that can no longer be read must
// surface as an error and not as an empty vault.
func TestListReportsUnreadableVault(t *testing.T) {
	dir, v := newVaultWithEntry(t)
	writeRaw(t, dir, []byte("not a vault"))
	if entries, err := v.List(); err == nil {
		t.Fatalf("List = %v, nil; want an error", entries)
	}
}

func TestPutRejectsUnsafeDestinationMetadata(t *testing.T) {
	_, v := newVaultWithEntry(t)
	sec := NewSecret([]byte("x"))
	httpEntry := func(tpl string) Entry {
		return Entry{Name: "h", Kind: KindHTTPCredential, Secret: sec,
			Metadata: Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: tpl}}
	}
	sshEntry := func(host, user string) Entry {
		return Entry{Name: "s", Kind: KindSSHTarget, Metadata: Metadata{Host: host, User: user}}
	}
	for name, e := range map[string]Entry{
		"ssh host with user info":  sshEntry("root:hunter2@10.0.0.1", "root"),
		"ssh host starting with -": sshEntry("-oProxyCommand=calc", "root"),
		"ssh host with newline":    sshEntry("10.0.0.1\nx", "root"),
		"ssh host with port":       sshEntry("10.0.0.1:22", "root"),
		"ssh user starting with -": sshEntry("10.0.0.1", "-oProxyCommand=calc"),
		"ssh user with newline":    sshEntry("10.0.0.1", "root\nx"),
		"ssh user with host":       sshEntry("10.0.0.1", "root@other"),
		"header with CRLF":         httpEntry("X-Key: {secret}\r\nAuthorization: Bearer literal"),
		"header with NUL":          httpEntry("X-Key: {secret}\x00"),
		"header without a name":    httpEntry(SecretPlaceholder),
		"placeholder in the name":  httpEntry(SecretPlaceholder + ": x"),
		"web login user with newline": {Name: "w", Kind: KindWebLogin, Secret: sec,
			Metadata: Metadata{User: "qa\nx", AllowedOrigin: "https://app.example.com"}},
	} {
		var invalidErr *InvalidEntryError
		if err := v.Put(e); !errors.As(err, &invalidErr) {
			t.Errorf("%s: Put = %v, want *InvalidEntryError", name, err)
		}
	}
	for _, e := range mustList(t, v) {
		if e.Name == "h" || e.Name == "s" || e.Name == "w" {
			t.Errorf("rejected entry %q was stored", e.Name)
		}
	}
}
