package broker

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// SessionRequest is the body of POST /v1/admin/sessions.
type SessionRequest struct {
	Name string `json:"name"`
}

// SessionResponse is the answer to POST /v1/admin/sessions.
type SessionResponse struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

// GrantRequest is the body of POST and DELETE /v1/admin/grants, and the
// answer to both.
type GrantRequest struct {
	Session string `json:"session"`
	Entry   string `json:"entry"`
}

// SessionGrants is one session in GrantsResponse. Changed lists the granted
// entries whose kind or destination differs from when they were granted;
// those grants no longer work until the entry is granted again.
type SessionGrants struct {
	Name    string   `json:"name"`
	Entries []string `json:"entries"`
	Changed []string `json:"changed,omitempty"`
}

// GrantsResponse is the answer to GET /v1/admin/grants. It never holds tokens.
type GrantsResponse struct {
	Sessions []SessionGrants `json:"sessions"`
}

const (
	// NonceSize is the length of the random nonce in an administrative request.
	NonceSize = 16
	// proofWindow is how far a request's timestamp may be from the broker's
	// clock, in either direction.
	proofWindow = 60 * time.Second

	msgNotAuthorized = "administrative request not authorized: the proof is missing, invalid, reused or outside the one-minute window"
	msgAuditAdmin    = "the audit log cannot be written; nothing was changed"
	msgVaultRead     = "the vault could not be read"

	msgBadSessionName = "invalid session name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)"
)

// now is the broker's clock. Tests move it.
var now = time.Now

// ProofHeaderValue formats the ProofHeader value of an administrative
// request: "<nonce hex>:<unix nanoseconds>:<proof hex>", where proof is
// vault.Vault.RequestProof of the same nonce and timestamp.
func ProofHeaderValue(nonce []byte, unixNano int64, proof []byte) string {
	return hex.EncodeToString(nonce) + ":" + strconv.FormatInt(unixNano, 10) + ":" + hex.EncodeToString(proof)
}

// adminHandler handles an authenticated administrative request and returns
// the status and the value to send as JSON.
type adminHandler func(r *http.Request, body []byte) (int, any)

// admin checks the request's proof before h runs, and signs h's response
// with a response proof bound to the request's nonce, so the caller can tell
// the broker that holds the vault from something that took its socket. A
// request whose proof does not verify is refused, recorded, gets no response
// proof and changes nothing.
func (b *Broker) admin(operation string, h adminHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := readBody(w, r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "request body is too large or unreadable")
			return
		}
		nonce, ok := b.checkProof(r, body)
		if !ok {
			_ = b.audit(auditRecord{Operation: operation, Outcome: outcomeDenied})
			writeError(w, http.StatusUnauthorized, msgNotAuthorized)
			return
		}
		status, v := h(r, body)
		raw, err := json.Marshal(v)
		if err != nil {
			status, raw = http.StatusInternalServerError, []byte(`{"error":"encode response"}`)
		}
		raw = append(raw, '\n')
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(ResponseProofHeader, hex.EncodeToString(b.vault.ResponseProof(nonce, status, raw)))
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}
}

// checkProof accepts a request whose timestamp is within proofWindow of the
// broker's clock, whose proof verifies and whose nonce was not used. The
// timestamp is checked before any HMAC work. A nonce is remembered only after
// its proof verified, atomically with the check, and forgotten once its
// timestamp is outside the window, so unauthenticated callers add nothing to
// the broker's memory.
func (b *Broker) checkProof(r *http.Request, body []byte) ([]byte, bool) {
	parts := strings.Split(r.Header.Get(ProofHeader), ":")
	if len(parts) != 3 {
		return nil, false
	}
	nonce, err := hex.DecodeString(parts[0])
	if err != nil || len(nonce) != NonceSize {
		return nil, false
	}
	ts, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, false
	}
	proof, err := hex.DecodeString(parts[2])
	if err != nil {
		return nil, false
	}
	stamped := time.Unix(0, ts)
	// Used nonces live only in this broker's memory, so a request held back,
	// or already delivered to an earlier broker on this vault, could be
	// replayed against a broker restarted within the window. A broker never
	// accepts a request stamped before it started; stopping the broker then
	// really ends every session and grant.
	if stamped.Before(b.started) {
		return nil, false
	}
	current := now()
	if d := current.Sub(stamped); d > proofWindow || d < -proofWindow {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	oldest := current.Add(-proofWindow).UnixNano()
	for n, seen := range b.used {
		if seen < oldest {
			delete(b.used, n)
		}
	}
	key := string(nonce)
	if _, used := b.used[key]; used {
		return nil, false
	}
	if !b.vault.VerifyRequestProof(nonce, ts, r.Method, r.URL.Path, body, proof) {
		return nil, false
	}
	b.used[key] = ts
	return nonce, true
}

// usedNonces reports how many nonces the broker remembers.
func (b *Broker) usedNonces() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.used)
}

func decodeBody(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func failure(status int, msg string) (int, any) {
	return status, ErrorResponse{Error: msg}
}

// AdminError is a refused administrative operation. Message is the text for
// the human; Status is the HTTP status the socket API answers with.
type AdminError struct {
	Status  int
	Message string
}

func (e *AdminError) Error() string { return e.Message }

func adminErr(status int, msg string) *AdminError {
	return &AdminError{Status: status, Message: msg}
}

// adminReply turns the result of an administrative operation into the HTTP
// status and body.
func adminReply(status int, v any, err error) (int, any) {
	var ae *AdminError
	if errors.As(err, &ae) {
		return failure(ae.Status, ae.Message)
	}
	if err != nil {
		return failure(http.StatusInternalServerError, err.Error())
	}
	return status, v
}

// The administrative operations below are shared by the socket API, which
// checks a proof first, and by "engram vault serve --stdio", whose channel is
// the parent process's pipe. Both write the same audit lines.

// CreateSession creates a session with a new random token and returns the
// token; this is the only time the broker has it, since it keeps only the
// token's SHA-256. It is refused, and nothing is created, if the audit line
// cannot be written.
func (b *Broker) CreateSession(name string) (SessionResponse, error) {
	if !vault.ValidName(name) {
		return SessionResponse{}, adminErr(http.StatusBadRequest, msgBadSessionName)
	}
	token, err := randomHex(tokenSize)
	if err != nil {
		return SessionResponse{}, adminErr(http.StatusInternalServerError, "could not create a token")
	}
	if err := b.CreateSessionWithTokenHash(name, sha256.Sum256([]byte(token))); err != nil {
		return SessionResponse{}, err
	}
	return SessionResponse{Name: name, Token: token}, nil
}

// CreateSessionWithTokenHash creates a session whose token the caller chose
// and keeps; the broker receives only its SHA-256. An agent authenticates
// with the token itself. It is refused, and nothing is created, if the audit
// line cannot be written.
func (b *Broker) CreateSessionWithTokenHash(name string, tokenHash [sha256.Size]byte) error {
	if !vault.ValidName(name) {
		return adminErr(http.StatusBadRequest, msgBadSessionName)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.sessions[name]; exists {
		return adminErr(http.StatusConflict, fmt.Sprintf("a session named %q already exists", name))
	}
	for _, h := range b.sessions {
		if subtle.ConstantTimeCompare(h[:], tokenHash[:]) == 1 {
			return adminErr(http.StatusConflict, "another session already uses this token")
		}
	}
	if err := b.audit(auditRecord{Session: name, Operation: opSessionCreate, Outcome: outcomeOK}); err != nil {
		return adminErr(http.StatusInternalServerError, msgAuditAdmin)
	}
	b.sessions[name] = tokenHash
	b.grants[name] = map[string]vault.EntryInfo{}
	return nil
}

// RecordRefusedStdioRequest writes the audit line for a request on the
// harness channel that was refused because it was not authenticated or
// reused an id. Nothing from the request is recorded: it is untrusted.
func (b *Broker) RecordRefusedStdioRequest() {
	if err := b.audit(auditRecord{Operation: opStdioRequest, Outcome: outcomeDenied}); err != nil {
		log.Printf("engram vault broker: audit log write failed for a refused stdio request: %v", err)
	}
}

// AddGrant lets a session use an entry, bound to the entry's kind and
// destination as they are now. It is refused, and nothing changes, if the
// audit line cannot be written.
func (b *Broker) AddGrant(session, entry string) error {
	if !b.hasSession(session) {
		return adminErr(http.StatusNotFound, fmt.Sprintf("no session named %q", session))
	}
	info, err := b.vault.Entry(entry)
	if err != nil {
		if errors.Is(err, vault.ErrEntryNotFound) || errors.Is(err, vault.ErrInvalidName) {
			return adminErr(http.StatusNotFound, fmt.Sprintf("no entry named %q in the vault", entry))
		}
		return adminErr(http.StatusInternalServerError, msgVaultRead)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	granted, exists := b.grants[session]
	if !exists {
		return adminErr(http.StatusNotFound, fmt.Sprintf("no session named %q", session))
	}
	if err := b.audit(auditRecord{Session: session, Entry: entry, Operation: opGrantAdd, Outcome: outcomeOK}); err != nil {
		return adminErr(http.StatusInternalServerError, msgAuditAdmin)
	}
	// The grant is bound to the entry as it is now, so a different target
	// later stored under the same name is not covered by it.
	granted[entry] = info
	return nil
}

// RemoveGrant takes a grant back. It always removes the grant, even when the
// audit line cannot be written.
func (b *Broker) RemoveGrant(session, entry string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	granted, exists := b.grants[session]
	if !exists {
		return adminErr(http.StatusNotFound, fmt.Sprintf("no session named %q", session))
	}
	if _, ok := granted[entry]; !ok {
		return adminErr(http.StatusNotFound, fmt.Sprintf("session %q has no grant for entry %q", session, entry))
	}
	// Taking access away never waits on the audit log: a revoke that failed
	// for that reason would leave the access on.
	delete(granted, entry)
	if err := b.audit(auditRecord{Session: session, Entry: entry, Operation: opGrantRemove, Outcome: outcomeOK}); err != nil {
		log.Printf("engram vault broker: audit log write failed for a revoke (the grant was removed): %v", err)
	}
	return nil
}

// Grants lists every session and its grants, marking those whose entry
// changed since it was granted. It never holds tokens.
func (b *Broker) Grants() (GrantsResponse, error) {
	b.mu.Lock()
	grants := make(map[string]map[string]vault.EntryInfo, len(b.sessions))
	for name := range b.sessions {
		grants[name] = maps.Clone(b.grants[name])
	}
	b.mu.Unlock()
	out := GrantsResponse{Sessions: make([]SessionGrants, 0, len(grants))}
	for _, name := range slices.Sorted(maps.Keys(grants)) {
		s := SessionGrants{Name: name, Entries: []string{}}
		for _, entry := range slices.Sorted(maps.Keys(grants[name])) {
			s.Entries = append(s.Entries, entry)
			current, err := b.vault.Entry(entry)
			if err != nil && !errors.Is(err, vault.ErrEntryNotFound) {
				return GrantsResponse{}, adminErr(http.StatusInternalServerError, msgVaultRead)
			}
			if err == nil && !sameTarget(grants[name][entry], current) {
				s.Changed = append(s.Changed, entry)
			}
		}
		out.Sessions = append(out.Sessions, s)
	}
	return out, nil
}

func (b *Broker) createSession(_ *http.Request, body []byte) (int, any) {
	var req SessionRequest
	if err := decodeBody(body, &req); err != nil {
		return failure(http.StatusBadRequest, `the request must be JSON: {"name": "..."}`)
	}
	resp, err := b.CreateSession(req.Name)
	return adminReply(http.StatusCreated, resp, err)
}

func (b *Broker) addGrant(_ *http.Request, body []byte) (int, any) {
	var req GrantRequest
	if err := decodeBody(body, &req); err != nil {
		return failure(http.StatusBadRequest, `the request must be JSON: {"session": "...", "entry": "..."}`)
	}
	return adminReply(http.StatusOK, req, b.AddGrant(req.Session, req.Entry))
}

func (b *Broker) removeGrant(_ *http.Request, body []byte) (int, any) {
	var req GrantRequest
	if err := decodeBody(body, &req); err != nil {
		return failure(http.StatusBadRequest, `the request must be JSON: {"session": "...", "entry": "..."}`)
	}
	return adminReply(http.StatusOK, req, b.RemoveGrant(req.Session, req.Entry))
}

func (b *Broker) listGrants(_ *http.Request, _ []byte) (int, any) {
	out, err := b.Grants()
	return adminReply(http.StatusOK, out, err)
}

func (b *Broker) hasSession(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.sessions[name]
	return ok
}
