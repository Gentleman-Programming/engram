// Package broker serves an unlocked vault to agent sessions. It listens on a
// Unix domain socket in the vault directory and speaks HTTP over it.
//
// Agents authenticate with a session token and can only list and use the
// entries granted to their session; nothing they can call returns a secret
// value. The administrator creates sessions and grants with requests that
// carry a proof of knowing the vault passphrase, and the broker signs its
// answers to them (see vault.Vault.RequestProof and ResponseProof).
// Sessions and grants live only in memory: stopping the broker ends them all.
//
// See docs/VAULT-DESIGN.md, "Broker (first version)".
package broker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

const (
	// SocketName is the broker's Unix domain socket in the vault directory.
	SocketName = "broker.sock"
	// AuditLogName is the append-only audit log in the vault directory.
	AuditLogName = "audit.log"
	// ProofHeader carries the request proof of an administrative request; see
	// ProofHeaderValue.
	ProofHeader = "X-Vault-Proof"
	// ResponseProofHeader carries the hex response proof on every answer to
	// an administrative request whose proof verified.
	ResponseProofHeader = "X-Vault-Response-Proof"

	maxBodySize = 64 << 10
	// maxSocketPath is a safe bound on a Unix socket path on every supported
	// system (the hard limits are 104 to 108 bytes).
	maxSocketPath = 100
	tokenSize     = 32
)

// SSHProgram is the ssh client the broker runs. Tests replace it with a fake.
var SSHProgram = "ssh"

// ErrAlreadyRunning is returned by Start when another broker accepts
// connections on the vault's socket.
var ErrAlreadyRunning = errors.New("vault broker: a broker is already running for this vault")

// Broker serves one open vault. It is safe for concurrent requests.
type Broker struct {
	dir    string
	vault  *vault.Vault
	server *http.Server

	served   chan struct{}
	serveErr error

	closeOnce sync.Once
	closeErr  error
	// life is held for reading by every request, so Close can wait for the
	// requests in flight before it returns.
	life sync.RWMutex
	// started is when this broker started; administrative requests stamped
	// earlier are refused.
	started time.Time
	closed  bool
	// stopping ends when Close starts; it stops a login in progress.
	stopping context.Context
	stop     context.CancelFunc
	// loginSlot holds one token while a login runs: one login at a time.
	loginSlot chan struct{}

	mu       sync.Mutex
	sessions map[string][sha256.Size]byte          // session name -> SHA-256 of its token
	grants   map[string]map[string]vault.EntryInfo // session -> entry -> entry as granted
	used     map[string]int64                      // verified nonces -> their timestamps

	auditMu sync.Mutex
}

// SocketPath returns the path of the broker socket for the vault in dir.
func SocketPath(dir string) string { return filepath.Join(dir, SocketName) }

// Start listens on SocketPath(dir) and serves v until Close. If something
// accepts connections on that path it fails with ErrAlreadyRunning; a socket
// file that nothing accepts on is left over from a broker that died, and is
// replaced.
func Start(dir string, v *vault.Vault) (*Broker, error) {
	l, err := listen(SocketPath(dir))
	if err != nil {
		return nil, err
	}
	// Only now, as the one broker of this vault: no login is running.
	removeStaleProfiles(dir)
	b := &Broker{
		dir:      dir,
		vault:    v,
		served:   make(chan struct{}),
		started:  now(),
		sessions: map[string][sha256.Size]byte{},
		grants:   map[string]map[string]vault.EntryInfo{},
		used:     map[string]int64{},

		loginSlot: make(chan struct{}, 1),
	}
	b.stopping, b.stop = context.WithCancel(context.Background())
	b.server = &http.Server{Handler: b.routes()}
	go func() {
		if err := b.server.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			b.serveErr = err
		}
		close(b.served)
	}()
	return b, nil
}

func listen(path string) (net.Listener, error) {
	if _, err := os.Lstat(path); err == nil {
		if conn, err := net.Dial("unix", path); err == nil {
			_ = conn.Close()
			return nil, ErrAlreadyRunning
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("vault broker: remove stale socket: %w", err)
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		if len(path) > maxSocketPath {
			return nil, fmt.Errorf("vault broker: the vault directory path is too long for a Unix socket: %s is %d bytes, the limit is about %d bytes; set ENGRAM_DATA_DIR to a shorter directory", path, len(path), maxSocketPath)
		}
		return nil, fmt.Errorf("vault broker: listen: %w", err)
	}
	if runtime.GOOS != "windows" {
		// The vault directory is 0700 already; this keeps the socket owner-only
		// even if the directory is opened up later. On Windows the directory's
		// owner-only ACL applies.
		if err := os.Chmod(path, 0o600); err != nil {
			_ = l.Close()
			return nil, fmt.Errorf("vault broker: restrict socket: %w", err)
		}
	}
	return l, nil
}

// Close stops listening, ends every connection (which stops any ssh command
// still running, and any login, whose browser is closed and profile removed), waits for the requests in flight and removes the socket
// file. It does not close the vault. Closing twice is harmless.
func (b *Broker) Close() error {
	b.closeOnce.Do(func() {
		b.stop()
		b.closeErr = b.server.Close()
		<-b.served
		b.life.Lock()
		b.closed = true
		b.life.Unlock()
		if err := os.Remove(SocketPath(b.dir)); err != nil && !errors.Is(err, fs.ErrNotExist) && b.closeErr == nil {
			b.closeErr = fmt.Errorf("vault broker: remove socket: %w", err)
		}
	})
	return b.closeErr
}

// Wait blocks until the broker stops serving. It returns nil after Close and
// the serving error if the broker stopped for another reason.
func (b *Broker) Wait() error {
	<-b.served
	return b.serveErr
}

func (b *Broker) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/entries", b.track(b.listEntries))
	mux.HandleFunc("POST /v1/ssh", b.track(b.runSSH))
	mux.HandleFunc("POST /v1/http", b.track(b.runHTTP))
	mux.HandleFunc("POST /v1/login", b.track(b.runLogin))
	mux.HandleFunc("POST /v1/admin/sessions", b.track(b.admin(opSessionCreate, b.createSession)))
	mux.HandleFunc("POST /v1/admin/grants", b.track(b.admin(opGrantAdd, b.addGrant)))
	mux.HandleFunc("DELETE /v1/admin/grants", b.track(b.admin(opGrantRemove, b.removeGrant)))
	mux.HandleFunc("GET /v1/admin/grants", b.track(b.admin(opGrantsList, b.listGrants)))
	return mux
}

// track holds the broker open for the duration of a request.
func (b *Broker) track(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b.life.RLock()
		defer b.life.RUnlock()
		if b.closed {
			writeError(w, http.StatusServiceUnavailable, "the broker is stopping")
			return
		}
		h(w, r)
	}
}

// ErrorResponse is the body of every refused request.
type ErrorResponse struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		status, raw = http.StatusInternalServerError, []byte(`{"error":"encode response"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(raw, '\n'))
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, ErrorResponse{Error: msg})
}

// readBody reads at most maxBodySize bytes of the request body.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodySize))
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
