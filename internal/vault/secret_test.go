package vault

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretRedactsEveryFormattingPath(t *testing.T) {
	s := NewSecret([]byte(testValue))
	e := Entry{Name: "prod-api", Kind: KindHTTPCredential, Secret: s}

	outputs := map[string]string{
		"%v":        fmt.Sprintf("%v", s),
		"%+v":       fmt.Sprintf("%+v", s),
		"%s":        fmt.Sprintf("%s", s),
		"%#v":       fmt.Sprintf("%#v", s),
		"%q":        fmt.Sprintf("%q", s),
		"%x":        fmt.Sprintf("%x", s),
		"Println":   fmt.Sprintln(s),
		"pointer":   fmt.Sprintf("%v", &s),
		"entry %+v": fmt.Sprintf("%+v", e),
		"entry %#v": fmt.Sprintf("%#v", e),
		"String":    s.String(),
		"GoString":  s.GoString(),
	}
	for name, out := range outputs {
		if !strings.Contains(out, redacted) {
			t.Errorf("%s = %q, want it to contain %s", name, out, redacted)
		}
		if strings.Contains(out, testValue) || strings.Contains(out, fmt.Sprintf("%x", testValue)) {
			t.Errorf("%s leaks the value: %q", name, out)
		}
	}
	if got := fmt.Sprintf("%v", s); got != redacted {
		t.Errorf("%%v = %q, want exactly %s", got, redacted)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("using", "secret", s)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("using", "secret", s)
	if strings.Contains(buf.String(), testValue) || strings.Count(buf.String(), redacted) != 2 {
		t.Errorf("slog output = %q, want two redactions and no value", buf.String())
	}

	for name, v := range map[string]any{"secret": s, "entry": e} {
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal %s: %v", name, err)
		}
		if strings.Contains(string(out), testValue) || !strings.Contains(string(out), redacted) {
			t.Errorf("json %s = %s, want redacted", name, out)
		}
	}
}

func TestNewSecretCopiesInput(t *testing.T) {
	in := []byte(testValue)
	s := NewSecret(in)
	in[0] = 'X'
	_, v := newVaultWithEntry(t)
	e := Entry{
		Name:     "copy",
		Kind:     KindHTTPCredential,
		Metadata: Metadata{AllowedHosts: []string{"api.example.com"}, HeaderTemplate: "Authorization: Bearer " + SecretPlaceholder},
		Secret:   s,
	}
	if err := v.Put(e); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := useValue(t, v, "copy"); got != testValue {
		t.Fatalf("secret changed when the caller's slice changed: %q", got)
	}
}
