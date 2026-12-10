package vault

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SecretPlaceholder marks where an http-credential header template takes the
// secret value. A template must contain it exactly once.
const SecretPlaceholder = "{secret}"

// InvalidEntryError reports an entry that Put refuses. It names the field
// and the rule it breaks, never the field's value.
type InvalidEntryError struct {
	Field  string
	Reason string
}

func (e *InvalidEntryError) Error() string {
	return "vault: invalid entry: " + e.Field + ": " + e.Reason
}

func invalid(field, reason string) error {
	return &InvalidEntryError{Field: field, Reason: reason}
}

// validateEntry binds every entry to a destination and keeps metadata free of
// places where a secret could sit unnoticed: List returns metadata to the
// agent, so a field the kind does not use must stay empty.
func validateEntry(e Entry) error {
	m := e.Metadata
	hasSecret := len(e.Secret.value) > 0
	switch e.Kind {
	case KindSSHTarget:
		if err := onlyFields(m, "host", "port", "user"); err != nil {
			return err
		}
		if m.Host == "" {
			return invalid("host", "required")
		}
		if !validSSHHost(m.Host) {
			return invalid("host", "must be a bare host name or address: no user, port, option or whitespace")
		}
		if m.User == "" {
			return invalid("user", "required")
		}
		if !validSSHUser(m.User) {
			return invalid("user", "must not start with - or contain @, :, whitespace or control characters")
		}
		if m.Port != 0 && !validPort(m.Port) {
			return invalid("port", "must be between 1 and 65535")
		}
	case KindHTTPCredential:
		if err := onlyFields(m, "allowed_hosts", "header_template"); err != nil {
			return err
		}
		if !hasSecret {
			return invalid("secret", "required")
		}
		if len(m.AllowedHosts) == 0 {
			return invalid("allowed_hosts", "at least one host is required")
		}
		for _, h := range m.AllowedHosts {
			if !validBareHost(h) {
				return invalid("allowed_hosts", "each entry must be a bare host name with an optional port: no scheme, path, wildcard or whitespace")
			}
		}
		if strings.Count(m.HeaderTemplate, SecretPlaceholder) != 1 {
			return invalid("header_template", "must contain "+SecretPlaceholder+" exactly once")
		}
		if !validHeaderTemplate(m.HeaderTemplate) {
			return invalid("header_template", "must be \"Name: value\" on one line, with "+SecretPlaceholder+" in the value")
		}
	case KindWebLogin:
		if err := onlyFields(m, "user", "allowed_origin", "login_path"); err != nil {
			return err
		}
		if !hasSecret {
			return invalid("secret", "required")
		}
		if m.User == "" {
			return invalid("user", "required")
		}
		if hasControl(m.User) {
			return invalid("user", "must not contain control characters")
		}
		if !validOrigin(m.AllowedOrigin) {
			return invalid("allowed_origin", "must be https://host or https://host:port (http only for localhost and 127.0.0.1)")
		}
		if m.LoginPath != "" && !validLoginPath(m.LoginPath) {
			return invalid("login_path", "must be a path on the allowed origin starting with /, at most 2048 bytes: no scheme, host, query, fragment, backslash, encoded slash, .. segment or control characters")
		}
	}
	return nil
}

// maxLoginPath bounds a web-login's login path.
const maxLoginPath = 2048

// validLoginPath accepts a path that stays on the origin it is appended to.
// "//host", "/\host" and their percent-encoded forms are read by browsers or
// servers as another host or path, and a ".." segment could climb out of a
// path the user meant. A login path is a path: no query or fragment. Control,
// line-separator and bidirectional-override characters are refused so the
// path reads in a listing as it is.
func validLoginPath(p string) bool {
	if len(p) > maxLoginPath || !utf8.ValidString(p) || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") ||
		strings.ContainsAny(p, "\\#") || strings.ContainsFunc(p, hiddenRune) {
		return false
	}
	// A query is allowed (a login page often takes one); the rules below
	// are about where the path leads, so they apply to the part before it.
	path, _, _ := strings.Cut(p, "?")
	low := strings.ToLower(path)
	if strings.Contains(low, "%2f") || strings.Contains(low, "%5c") {
		return false
	}
	for _, seg := range strings.Split(low, "/") {
		if seg == ".." || seg == "%2e%2e" || seg == ".%2e" || seg == "%2e." {
			return false
		}
	}
	return true
}

// hiddenRune reports a control character (C0, DEL, C1), a line or paragraph
// separator, or a bidirectional mark, embedding, override or isolate.
func hiddenRune(r rune) bool {
	switch {
	case unicode.IsControl(r), r == 0x2028, r == 0x2029, r == 0x061C, r == 0x200E, r == 0x200F,
		r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// onlyFields refuses any metadata field the kind does not use.
func onlyFields(m Metadata, used ...string) error {
	set := []struct {
		field string
		set   bool
	}{
		{"host", m.Host != ""},
		{"port", m.Port != 0},
		{"user", m.User != ""},
		{"allowed_hosts", len(m.AllowedHosts) > 0},
		{"allowed_origin", m.AllowedOrigin != ""},
		{"header_template", m.HeaderTemplate != ""},
		{"login_path", m.LoginPath != ""},
	}
	for _, f := range set {
		if f.set && !slices.Contains(used, f.field) {
			return invalid(f.field, "not used by this kind")
		}
	}
	return nil
}

func validPort(p int) bool { return p >= 1 && p <= 65535 }

// validPortText accepts the decimal form of a valid port and nothing else.
func validPortText(s string) bool {
	if s == "" || strings.TrimLeft(s, "0123456789") != "" {
		return false
	}
	p, err := strconv.Atoi(s)
	return err == nil && validPort(p)
}

// hasControl reports an ASCII control character, which could split a header
// or a command line where the value is later used.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// validSSHHost accepts a bare host name or IPv4 address. A leading "-" would
// be read as an ssh option, and "user@host" or "host:port" belong in their
// own fields.
func validSSHHost(h string) bool {
	return validBareHost(h) && !strings.HasPrefix(h, "-") && !strings.Contains(h, ":")
}

// validSSHUser refuses anything that ssh could read as an option or as part
// of the destination.
func validSSHUser(u string) bool {
	return !strings.HasPrefix(u, "-") && !hasControl(u) && !strings.ContainsAny(u, "@: ")
}

// validHeaderTemplate accepts one header line, "Name: value", whose name is
// made of token characters and whose value holds the placeholder.
func validHeaderTemplate(t string) bool {
	name, value, found := strings.Cut(t, ":")
	if !found || name == "" || hasControl(t) {
		return false
	}
	for _, r := range name {
		letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !letter && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return strings.Contains(value, SecretPlaceholder)
}

// validBareHost accepts "host" or "host:port".
func validBareHost(h string) bool {
	if h == "" || hasControl(h) || strings.ContainsAny(h, "/\\*?#@ \t\r\n") {
		return false
	}
	u, err := url.Parse("//" + h)
	if err != nil || u.Host != h || u.Hostname() == "" {
		return false
	}
	if strings.HasSuffix(h, ":") {
		return false
	}
	return u.Port() == "" || validPortText(u.Port())
}

// validOrigin accepts exactly "https://host" or "https://host:port", and the
// same with http:// for localhost and 127.0.0.1.
func validOrigin(o string) bool {
	u, err := url.Parse(o)
	if err != nil || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return false
	}
	if o != u.Scheme+"://"+u.Host {
		return false
	}
	if strings.ContainsAny(u.Host, "*\\ \t\r\n") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() != "" && !validPortText(u.Port()) {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	}
	return false
}
