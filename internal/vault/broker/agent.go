package broker

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// waitDelay bounds how long the broker waits for ssh's output pipes to close
// after ssh exits or is killed. A child of ssh (a ProxyCommand from the
// user's ssh configuration) can keep them open; without this bound the
// request, and with it Close, would never end. Tests shorten it.
var waitDelay = 5 * time.Second

// EntriesResponse is the answer to GET /v1/entries.
type EntriesResponse struct {
	Entries []vault.EntryInfo `json:"entries"`
}

// SSHRequest is the body of POST /v1/ssh.
type SSHRequest struct {
	Entry   string `json:"entry"`
	Command string `json:"command"`
}

// Frame is one line of the POST /v1/ssh response stream. Exactly one field is
// set: Stdout or Stderr for output as it is produced, then a final Exit with
// the remote exit status, or Error if ssh could not be run to the end.
type Frame struct {
	Stdout []byte `json:"stdout,omitempty"`
	Stderr []byte `json:"stderr,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
	Error  string `json:"error,omitempty"`
}

const (
	msgUnauthorized = "missing or unknown session token"
	// msgNotAvailable is the one answer for an entry that is not granted,
	// does not exist or is not of the kind the route uses, so an agent cannot
	// learn which entries exist.
	msgNotAvailable = "entry is not available to this session"
	msgStoredKey    = "ssh targets with a stored key are not supported yet"
	msgAuditSSH     = "the audit log cannot be written; the command was not run"
)

// sessionFor returns the session whose token the request carries. Every
// token is compared in constant time.
func (b *Broker) sessionFor(r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return "", false
	}
	// Only the SHA-256 of each token is kept; every hash is compared.
	sum := sha256.Sum256([]byte(token))
	b.mu.Lock()
	defer b.mu.Unlock()
	found := ""
	for name, h := range b.sessions {
		if subtle.ConstantTimeCompare(h[:], sum[:]) == 1 {
			found = name
		}
	}
	return found, found != ""
}

// grantFor returns the entry as it was when it was granted to session.
func (b *Broker) grantFor(session, entry string) (vault.EntryInfo, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, ok := b.grants[session][entry]
	return info, ok
}

// sameTarget reports whether an entry still has the kind and destination it
// had when it was granted. A grant follows the destination, not the name: an
// entry replaced by another target under the same name is not granted.
func sameTarget(granted, current vault.EntryInfo) bool {
	g, c := granted.Metadata, current.Metadata
	return granted.Kind == current.Kind && g.Host == c.Host && g.Port == c.Port && g.User == c.User &&
		slices.Equal(g.AllowedHosts, c.AllowedHosts) && g.AllowedOrigin == c.AllowedOrigin && g.HeaderTemplate == c.HeaderTemplate &&
		g.LoginPath == c.LoginPath
}

func (b *Broker) listEntries(w http.ResponseWriter, r *http.Request) {
	session, ok := b.sessionFor(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, msgUnauthorized)
		return
	}
	b.mu.Lock()
	granted := maps.Clone(b.grants[session])
	b.mu.Unlock()
	out := EntriesResponse{Entries: []vault.EntryInfo{}}
	for _, name := range slices.Sorted(maps.Keys(granted)) {
		info, err := b.vault.Entry(name)
		if errors.Is(err, vault.ErrEntryNotFound) {
			continue // removed from the vault after it was granted
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, msgVaultRead)
			return
		}
		if !sameTarget(granted[name], info) {
			continue // replaced by another target under the same name
		}
		out.Entries = append(out.Entries, info)
	}
	writeJSON(w, http.StatusOK, out)
}

func (b *Broker) runSSH(w http.ResponseWriter, r *http.Request) {
	body, readErr := readBody(w, r)
	var req SSHRequest
	decodeErr := readErr
	if decodeErr == nil {
		decodeErr = decodeBody(body, &req)
	}
	session, ok := b.sessionFor(r)
	rec := auditRecord{Session: session, Entry: req.Entry, Operation: opSSH, Command: req.Command, Outcome: outcomeDenied}
	if req.Entry != "" && !vault.ValidName(req.Entry) {
		// Not a name any entry can have: refused below like every other
		// entry not granted, and not recorded, so it cannot fill the log.
		rec.Entry, rec.InvalidEntry = "", true
	}
	refuse := func(status int, msg string) {
		_ = b.audit(rec) // the request is refused whether or not the line is written
		writeError(w, status, msg)
	}
	switch {
	case !ok:
		refuse(http.StatusUnauthorized, msgUnauthorized)
		return
	case decodeErr != nil:
		refuse(http.StatusBadRequest, `the request must be JSON: {"entry": "...", "command": "..."}`)
		return
	case req.Command == "":
		refuse(http.StatusBadRequest, "command must not be empty")
		return
	}
	granted, ok := b.grantFor(session, req.Entry)
	if !ok {
		refuse(http.StatusForbidden, msgNotAvailable)
		return
	}
	info, err := b.vault.Entry(req.Entry)
	if err != nil && !errors.Is(err, vault.ErrEntryNotFound) {
		rec.Outcome = outcomeError
		refuse(http.StatusInternalServerError, msgVaultRead)
		return
	}
	if err != nil || info.Kind != vault.KindSSHTarget || !sameTarget(granted, info) {
		refuse(http.StatusForbidden, msgNotAvailable)
		return
	}
	rec.Destination = destination(info)
	if info.HasSecret {
		refuse(http.StatusConflict, msgStoredKey)
		return
	}

	// One line before ssh starts, so a run is on record even if the broker
	// dies or the disk fills while it runs; if it cannot be written, ssh does
	// not run. A second line records the outcome.
	rec.Outcome = outcomeStarted
	if err := b.audit(rec); err != nil {
		writeError(w, http.StatusInternalServerError, msgAuditSSH)
		return
	}

	out := &frameWriter{w: w, rc: http.NewResponseController(w)}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	final := b.stream(r.Context(), out, info, req.Command)
	rec.Outcome = outcomeError
	if final.Exit != nil {
		rec.Outcome = "exit:" + strconv.Itoa(*final.Exit)
	}
	if err := b.audit(rec); err != nil {
		log.Printf("engram vault broker: audit log write failed after an ssh run: %v", err)
	}
	out.write(final)
}

// sshArgs is the complete argument vector for ssh. Only command comes from
// the agent, and it is one argument after "--" and the host, so it cannot
// become an ssh option.
func sshArgs(info vault.EntryInfo, command string) []string {
	args := []string{"-T", "-o", "BatchMode=yes", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", "-o", "PermitLocalCommand=no"}
	if info.Metadata.Port != 0 {
		args = append(args, "-p", strconv.Itoa(info.Metadata.Port))
	}
	return append(args, "-l", info.Metadata.User, "--", info.Metadata.Host, command)
}

// destination is user@host, with :port when the entry has a port; without
// one, ssh picks the port from its own configuration.
func destination(info vault.EntryInfo) string {
	d := info.Metadata.User + "@" + info.Metadata.Host
	if info.Metadata.Port != 0 {
		d += ":" + strconv.Itoa(info.Metadata.Port)
	}
	return d
}

// stream runs ssh with empty standard input, writes its output as frames as
// it is produced, and returns the final frame. Cancelling ctx (the client
// disconnecting or the broker closing) kills ssh. Once ssh has exited or been
// killed, its output is read for at most waitDelay more, so a child that
// keeps the pipes open cannot hold the request forever.
func (b *Broker) stream(ctx context.Context, out *frameWriter, info vault.EntryInfo, command string) Frame {
	cmd := exec.CommandContext(ctx, SSHProgram, sshArgs(info, command)...)
	cmd.Stdout = streamWriter{out: out}
	cmd.Stderr = streamWriter{out: out, stderr: true}
	cmd.WaitDelay = waitDelay
	if err := cmd.Start(); err != nil {
		return Frame{Error: "could not start ssh: " + err.Error()}
	}
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, exec.ErrWaitDelay) {
		return Frame{Error: "ssh failed: " + err.Error()}
	}
	code := cmd.ProcessState.ExitCode()
	if code < 0 || ctx.Err() != nil {
		return Frame{Error: "ssh was stopped before it finished"}
	}
	return Frame{Exit: &code}
}

// frame is a line of a response stream: Frame for ssh, HTTPFrame for http.
type frame interface{ streamFrame() }

func (Frame) streamFrame()     {}
func (HTTPFrame) streamFrame() {}

// frameWriter writes frames one at a time and flushes each, so output
// reaches the agent as it is produced.
type frameWriter struct {
	mu sync.Mutex
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (f *frameWriter) write(fr frame) {
	line, err := json.Marshal(fr)
	if err != nil {
		// Both frame types hold only strings, bytes, ints and bools, so this
		// does not happen; if it does, the stream ends without a final frame.
		log.Printf("engram vault broker: encode a response frame: %v", err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// A failed write means the client is gone; the request context then
	// stops ssh.
	if _, err := f.w.Write(append(line, '\n')); err == nil {
		_ = f.rc.Flush()
	}
}

// streamWriter turns each chunk ssh writes into a stdout or stderr frame.
type streamWriter struct {
	out    *frameWriter
	stderr bool
}

func (s streamWriter) Write(p []byte) (int, error) {
	chunk := append([]byte(nil), p...)
	if s.stderr {
		s.out.write(Frame{Stderr: chunk})
	} else {
		s.out.write(Frame{Stdout: chunk})
	}
	return len(p), nil
}
