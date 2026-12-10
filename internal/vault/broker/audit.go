package broker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"unicode/utf8"
)

// Audit outcomes and operations.
const (
	outcomeDenied = "denied"
	outcomeError  = "error"
	outcomeOK     = "ok"
	// outcomeStarted is the line written before an ssh run or an http
	// request starts.
	outcomeStarted = "started"
	// outcomeEntryInvalid is a granted entry the broker cannot use as stored.
	outcomeEntryInvalid = "entry_invalid"

	opSSH           = "ssh"
	opHTTP          = "http"
	opSessionCreate = "session-create"
	opGrantAdd      = "grant-add"
	opGrantRemove   = "grant-remove"
	opGrantsList    = "grants-list"
	// opStdioRequest is a request on the harness's stdio channel that was
	// refused before it could be read: no or wrong mac, or a reused id.
	opStdioRequest = "stdio-request"

	// maxDeniedCommand bounds the command recorded for a refused request, so
	// an unauthenticated caller cannot fill the log with large lines.
	maxDeniedCommand = 256
)

// auditRecord is one line of the audit log. It never holds a token, a proof,
// the passphrase or a secret value.
type auditRecord struct {
	Time        string `json:"time"`
	Session     string `json:"session"`
	Entry       string `json:"entry"`
	Operation   string `json:"operation"`
	Destination string `json:"destination,omitempty"`
	Command     string `json:"command,omitempty"`
	Truncated   bool   `json:"command_truncated,omitempty"`
	// InvalidEntry marks a request whose entry name was not a valid name; the
	// name itself is not recorded.
	InvalidEntry bool   `json:"entry_invalid,omitempty"`
	Outcome      string `json:"outcome"`
}

// openAudit opens the audit log for appending, creating it owner-only. On
// Windows the file inherits the vault directory's owner-only ACL.
func (b *Broker) openAudit() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(b.dir, AuditLogName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// writeAudit appends rec to f as one JSON line, stamped with the current time.
func (b *Broker) writeAudit(f *os.File, rec auditRecord) error {
	rec.Time = now().UTC().Format(time.RFC3339)
	if rec.Outcome == outcomeDenied && len(rec.Command) > maxDeniedCommand {
		cut := maxDeniedCommand
		for cut > 0 && !utf8.RuneStart(rec.Command[cut]) {
			cut--
		}
		rec.Command, rec.Truncated = rec.Command[:cut], true
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b.auditMu.Lock()
	defer b.auditMu.Unlock()
	_, err = f.Write(append(line, '\n'))
	return err
}

// audit appends one line to the audit log.
func (b *Broker) audit(rec auditRecord) error {
	f, err := b.openAudit()
	if err != nil {
		return err
	}
	if err := b.writeAudit(f, rec); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
