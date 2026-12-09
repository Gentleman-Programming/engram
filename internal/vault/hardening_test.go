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
	decimal := strings.Trim(fmt.Sprint([]byte(testValue)), "[]")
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
