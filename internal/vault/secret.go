package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
)

const redacted = "[REDACTED]"

// Secret holds a secret value. It redacts itself on every formatting,
// logging and JSON path, and exposes no accessor: the value is reachable only
// through Vault.Use.
type Secret struct {
	value []byte
}

// NewSecret returns a Secret holding a copy of b.
func NewSecret(b []byte) Secret {
	if len(b) == 0 {
		return Secret{}
	}
	return Secret{value: append([]byte(nil), b...)}
}

// String implements fmt.Stringer.
func (Secret) String() string { return redacted }

// GoString implements fmt.GoStringer.
func (Secret) GoString() string { return redacted }

// Format implements fmt.Formatter so every verb (%v, %+v, %#v, %s, %q, %x...)
// prints the redaction marker.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue implements slog.LogValuer.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON implements json.Marshaler.
func (Secret) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// An unlocked Vault holds the data key and every secret value in unexported
// fields, which fmt and slog would print through reflection. These methods
// make a Vault print as a redacted placeholder, by value or by pointer.

// String implements fmt.Stringer.
func (Vault) String() string { return redacted }

// GoString implements fmt.GoStringer (%#v).
func (Vault) GoString() string { return redacted }

// Format implements fmt.Formatter so every verb and flag is redacted.
func (Vault) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue implements slog.LogValuer.
func (Vault) LogValue() slog.Value { return slog.StringValue(redacted) }
