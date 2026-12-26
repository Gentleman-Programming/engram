// Package vault is an encrypted, passphrase-protected store of credentials and
// access targets. Entry metadata can be listed; secret values are reachable
// only through Vault.Use, which lends a copy to a callback and zeroes it after.
//
// The vault is a single file, FileName, in its own directory. It is local only:
// nothing in this package syncs, exports or uploads it.
package vault

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
)

// FileName is the name of the vault file inside the vault directory.
const FileName = "vault.json"

// LockFileName is the empty file in the vault directory whose operating-system
// lock serializes writers across processes. It is kept, never removed.
const LockFileName = "vault.lock"

var (
	// ErrVaultExists is returned by Create when the directory already holds a vault.
	ErrVaultExists = errors.New("vault: a vault already exists")
	// ErrNoVault is returned by Open when the directory holds no vault.
	ErrNoVault = errors.New("vault: no vault found")
	// ErrWrongPassphrase is returned by Open when the passphrase does not unlock the vault.
	ErrWrongPassphrase = errors.New("vault: wrong passphrase")
	// ErrTampered is returned by Open when the file fails authentication or is malformed.
	ErrTampered = errors.New("vault: file is corrupted or was tampered with")
	// ErrEmptyPassphrase is returned when a passphrase is empty.
	ErrEmptyPassphrase = errors.New("vault: passphrase must not be empty")
	// ErrEntryNotFound is returned when no entry has the given name.
	ErrEntryNotFound = errors.New("vault: entry not found")
	// ErrInvalidName is returned for an entry name outside the allowed form.
	ErrInvalidName = errors.New("vault: invalid entry name (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)")
	// ErrInvalidKind is returned for an unknown entry kind.
	ErrInvalidKind = errors.New("vault: unknown entry kind")
	// ErrClosed is returned by every operation on a Vault after Close.
	ErrClosed = errors.New("vault: the vault is closed")
)

// Kind is the type of a vault entry.
type Kind string

const (
	KindSSHTarget      Kind = "ssh-target"
	KindHTTPCredential Kind = "http-credential"
	KindWebLogin       Kind = "web-login"
)

func (k Kind) valid() bool {
	return k == KindSSHTarget || k == KindHTTPCredential || k == KindWebLogin
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidName reports whether name has the form of an entry name: 1-64
// letters, digits, '.', '_' or '-', starting with a letter or digit.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// Metadata is the non-secret description of an entry. Which fields apply
// depends on the kind; see docs/VAULT-DESIGN.md, "Entry kinds".
type Metadata struct {
	Host           string   `json:"host,omitempty"`
	Port           int      `json:"port,omitempty"`
	User           string   `json:"user,omitempty"`
	AllowedHosts   []string `json:"allowed_hosts,omitempty"`
	AllowedOrigin  string   `json:"allowed_origin,omitempty"`
	HeaderTemplate string   `json:"header_template,omitempty"`
	// LoginPath is the path of a web-login's login page on its allowed
	// origin; empty means "/". Vault files written before it existed have
	// no such key and read as empty.
	LoginPath string `json:"login_path,omitempty"`
}

func (m Metadata) clone() Metadata {
	m.AllowedHosts = slices.Clone(m.AllowedHosts)
	return m
}

// Entry is the input to Put. Secret is optional.
type Entry struct {
	Name     string
	Kind     Kind
	Metadata Metadata
	Secret   Secret
}

// EntryInfo is what List returns: everything about an entry except its value.
type EntryInfo struct {
	Name      string   `json:"name"`
	Kind      Kind     `json:"kind"`
	Metadata  Metadata `json:"metadata"`
	HasSecret bool     `json:"has_secret"`
}

// storedEntry is the plaintext form inside the encrypted payload.
type storedEntry struct {
	Name     string   `json:"name"`
	Kind     Kind     `json:"kind"`
	Metadata Metadata `json:"metadata"`
	Value    []byte   `json:"value,omitempty"`
}

type payloadDoc struct {
	Entries []storedEntry `json:"entries"`
}

// fileDoc is the on-disk layout of FileName.
type fileDoc struct {
	Header       json.RawMessage `json:"header"`
	HeaderSHA256 []byte          `json:"header_sha256"`
	KeyCheck     []byte          `json:"key_check"`
	WrappedKey   []byte          `json:"wrapped_key"`
	Payload      []byte          `json:"payload"`
}

// Vault is an unlocked vault. It keeps only the data key in memory: every
// operation reads and decrypts the file as it is now, so several handles,
// in one process or in several, see each other's changes. Create, Put,
// Remove and ChangePassphrase hold an exclusive cross-process lock on
// LockFileName for the whole read-modify-write, so no update is lost. A Vault
// is safe for concurrent use by multiple goroutines.
type Vault struct {
	mu      *sync.Mutex
	dir     string
	dataKey []byte
}

// Create makes a new vault in dir, creating dir if needed. It fails with
// ErrVaultExists if dir already holds one.
func Create(dir, passphrase string) (*Vault, error) {
	if passphrase == "" {
		return nil, ErrEmptyPassphrase
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("vault: create directory: %w", err)
	}
	if err := restrictToOwner(dir, true); err != nil {
		return nil, fmt.Errorf("vault: restrict directory to its owner: %w", err)
	}
	var v *Vault
	err := withFileLock(dir, func() error {
		if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
			return ErrVaultExists
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("vault: check existing vault: %w", err)
		}
		salt, err := randomBytes(saltSize)
		if err != nil {
			return err
		}
		hdr := header{Version: formatVersion, KDF: kdfName, Iterations: iterations, Salt: salt}
		hdrRaw, err := json.Marshal(hdr)
		if err != nil {
			return fmt.Errorf("vault: encode header: %w", err)
		}
		dataKey, err := randomBytes(keySize)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(hdrRaw)
		f := fileDoc{Header: hdrRaw, HeaderSHA256: sum[:]}
		if err := wrapKey(&f, hdr, dataKey, passphrase); err != nil {
			return err
		}
		if err := writeEntries(dir, f, dataKey, map[string]storedEntry{}); err != nil {
			return err
		}
		v = &Vault{mu: new(sync.Mutex), dir: dir, dataKey: dataKey}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return v, nil
}

// Open unlocks the vault in dir. It returns ErrNoVault if there is none,
// ErrWrongPassphrase if the passphrase does not match, and ErrTampered if the
// file fails authentication or asks for weaker key derivation than the default.
func Open(dir, passphrase string) (*Vault, error) {
	if _, err := os.Stat(filepath.Join(dir, FileName)); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoVault
	}
	var v *Vault
	err := withFileLock(dir, func() error {
		f, err := readFileDoc(dir)
		if err != nil {
			return err
		}
		hdr, err := parseHeader(f)
		if err != nil {
			return err
		}
		kek, check, err := passphraseKeys(passphrase, hdr)
		if err != nil {
			return err
		}
		defer clear(kek)
		if subtle.ConstantTimeCompare(check, f.KeyCheck) != 1 {
			return ErrWrongPassphrase
		}
		dataKey, err := unseal(kek, f.WrappedKey, f.Header)
		if err != nil {
			return err
		}
		if len(dataKey) != keySize {
			clear(dataKey)
			return ErrTampered
		}
		entries, err := decryptEntries(dataKey, f)
		if err != nil {
			clear(dataKey)
			return err
		}
		wipe(entries)
		v = &Vault{mu: new(sync.Mutex), dir: dir, dataKey: dataKey}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return v, nil
}

// List returns every entry sorted by name, without values. It reads the file
// as it is now, so a failure to read or decrypt it is an error, never an
// empty list.
func (v *Vault) List() ([]EntryInfo, error) {
	var out []EntryInfo
	err := v.transact(false, func(_ *fileDoc, entries map[string]storedEntry) error {
		out = make([]EntryInfo, 0, len(entries))
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			e := entries[name]
			out = append(out, EntryInfo{Name: e.Name, Kind: e.Kind, Metadata: e.Metadata.clone(), HasSecret: len(e.Value) > 0})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Entry returns the entry with the given name, without its value. It returns
// ErrEntryNotFound if there is none.
func (v *Vault) Entry(name string) (EntryInfo, error) {
	if !namePattern.MatchString(name) {
		return EntryInfo{}, ErrInvalidName
	}
	var out EntryInfo
	err := v.transact(false, func(_ *fileDoc, entries map[string]storedEntry) error {
		e, ok := entries[name]
		if !ok {
			return ErrEntryNotFound
		}
		out = EntryInfo{Name: e.Name, Kind: e.Kind, Metadata: e.Metadata.clone(), HasSecret: len(e.Value) > 0}
		return nil
	})
	if err != nil {
		return EntryInfo{}, err
	}
	return out, nil
}

// Close zeroes the data key. Every later operation returns ErrClosed. Closing
// twice is harmless.
func (v *Vault) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	clear(v.dataKey)
	v.dataKey = nil
}

// Put creates or replaces the entry with e.Name and writes the vault. It
// returns *InvalidEntryError if the entry is not bound to a valid destination.
func (v *Vault) Put(e Entry) error {
	if !namePattern.MatchString(e.Name) {
		return ErrInvalidName
	}
	if !e.Kind.valid() {
		return ErrInvalidKind
	}
	if err := validateEntry(e); err != nil {
		return err
	}
	return v.transact(true, func(_ *fileDoc, entries map[string]storedEntry) error {
		clear(entries[e.Name].Value)
		entries[e.Name] = storedEntry{
			Name:     e.Name,
			Kind:     e.Kind,
			Metadata: e.Metadata.clone(),
			Value:    slices.Clone(e.Secret.value),
		}
		return nil
	})
}

// Remove deletes the entry with the given name and writes the vault.
func (v *Vault) Remove(name string) error {
	if !namePattern.MatchString(name) {
		return ErrInvalidName
	}
	return v.transact(true, func(_ *fileDoc, entries map[string]storedEntry) error {
		e, ok := entries[name]
		if !ok {
			return ErrEntryNotFound
		}
		clear(e.Value)
		delete(entries, name)
		return nil
	})
}

// Use lends a copy of the entry's secret value to fn and zeroes that copy when
// fn returns. It returns fn's error. fn must not retain the slice. No lock is
// held while fn runs.
func (v *Vault) Use(name string, fn func(secret []byte) error) error {
	var secret []byte
	err := v.transact(false, func(_ *fileDoc, entries map[string]storedEntry) error {
		e, ok := entries[name]
		if !ok {
			return ErrEntryNotFound
		}
		secret = slices.Clone(e.Value)
		return nil
	})
	if err != nil {
		return err
	}
	defer clear(secret)
	return fn(secret)
}

// ChangePassphrase rewraps the data key under a new passphrase. The payload
// ciphertext is written back unchanged.
func (v *Vault) ChangePassphrase(newPassphrase string) error {
	if newPassphrase == "" {
		return ErrEmptyPassphrase
	}
	return v.transact(false, func(f *fileDoc, _ map[string]storedEntry) error {
		// The payload decrypted with f.Header as additional data, so the
		// header is authentic.
		hdr, err := parseHeader(*f)
		if err != nil {
			return err
		}
		if err := wrapKey(f, hdr, v.dataKey, newPassphrase); err != nil {
			return err
		}
		return writeAtomic(v.dir, *f)
	})
}

// transact runs fn on the vault file and entries as they are now, holding the
// in-process mutex and the cross-process file lock, then zeroes every value.
// If write is true and fn succeeds, the entries are encrypted and written
// before the lock is released.
func (v *Vault) transact(write bool, fn func(f *fileDoc, entries map[string]storedEntry) error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.dataKey == nil {
		return ErrClosed
	}
	return withFileLock(v.dir, func() error {
		f, err := readFileDoc(v.dir)
		if err != nil {
			return err
		}
		entries, err := decryptEntries(v.dataKey, f)
		if err != nil {
			return err
		}
		defer wipe(entries)
		if err := fn(&f, entries); err != nil {
			return err
		}
		if !write {
			return nil
		}
		return writeEntries(v.dir, f, v.dataKey, entries)
	})
}

// withFileLock runs fn while holding the exclusive cross-process lock on
// LockFileName in dir. The operating system releases the lock if the process
// dies, so the lock file never goes stale and is never removed.
func withFileLock(dir string, fn func() error) error {
	lock, err := os.OpenFile(filepath.Join(dir, LockFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("vault: open lock file: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := lockFile(lock); err != nil {
		return fmt.Errorf("vault: lock: %w", err)
	}
	defer func() { _ = unlockFile(lock) }()
	return fn()
}

// readFileDoc reads FileName and checks the header checksum.
func readFileDoc(dir string) (fileDoc, error) {
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return fileDoc{}, ErrNoVault
	}
	if err != nil {
		return fileDoc{}, fmt.Errorf("vault: read: %w", err)
	}
	var f fileDoc
	if err := json.Unmarshal(raw, &f); err != nil {
		return fileDoc{}, ErrTampered
	}
	sum := sha256.Sum256(f.Header)
	if !bytes.Equal(sum[:], f.HeaderSHA256) {
		return fileDoc{}, ErrTampered
	}
	return f, nil
}

// parseHeader decodes the header and refuses parameters this version does
// not accept.
func parseHeader(f fileDoc) (header, error) {
	var hdr header
	if err := json.Unmarshal(f.Header, &hdr); err != nil {
		return header{}, ErrTampered
	}
	if hdr.Version != formatVersion {
		return header{}, fmt.Errorf("vault: unsupported format version %d", hdr.Version)
	}
	if hdr.KDF != kdfName {
		return header{}, fmt.Errorf("vault: unsupported key derivation %q", hdr.KDF)
	}
	if hdr.Iterations < iterations {
		return header{}, fmt.Errorf("%w: key derivation iteration count %d is below the minimum %d", ErrTampered, hdr.Iterations, iterations)
	}
	if hdr.Iterations > maxIterations {
		return header{}, fmt.Errorf("%w: key derivation iteration count %d is above the maximum %d", ErrTampered, hdr.Iterations, maxIterations)
	}
	if len(hdr.Salt) != saltSize {
		return header{}, ErrTampered
	}
	return hdr, nil
}

// decryptEntries decrypts the payload of f. The caller must wipe the result.
func decryptEntries(dataKey []byte, f fileDoc) (map[string]storedEntry, error) {
	plain, err := unseal(dataKey, f.Payload, f.Header)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	var doc payloadDoc
	if err := json.Unmarshal(plain, &doc); err != nil {
		return nil, ErrTampered
	}
	entries := make(map[string]storedEntry, len(doc.Entries))
	for _, e := range doc.Entries {
		entries[e.Name] = e
	}
	return entries, nil
}

// wipe zeroes every secret value in entries.
func wipe(entries map[string]storedEntry) {
	for _, e := range entries {
		clear(e.Value)
	}
}

// wrapKey sets the key check and wrapped data key of f for passphrase. The
// header, and with it the salt, stays the same for the life of the vault
// because it is the additional authenticated data of the payload too.
func wrapKey(f *fileDoc, hdr header, dataKey []byte, passphrase string) error {
	kek, check, err := passphraseKeys(passphrase, hdr)
	if err != nil {
		return err
	}
	defer clear(kek)
	wrapped, err := seal(kek, dataKey, f.Header)
	if err != nil {
		return err
	}
	f.KeyCheck = check
	f.WrappedKey = wrapped
	return nil
}

// writeEntries encrypts entries with a fresh nonce into the payload of f and
// writes the file.
func writeEntries(dir string, f fileDoc, dataKey []byte, entries map[string]storedEntry) error {
	doc := payloadDoc{Entries: make([]storedEntry, 0, len(entries))}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		doc.Entries = append(doc.Entries, entries[name])
	}
	plain, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("vault: encode entries: %w", err)
	}
	defer clear(plain)
	sealed, err := seal(dataKey, plain, f.Header)
	if err != nil {
		return err
	}
	f.Payload = sealed
	return writeAtomic(dir, f)
}

// writeAtomic writes f to a temporary file in dir, syncs it and renames it over
// FileName, so a crash leaves either the old or the new vault.
func writeAtomic(dir string, f fileDoc) error {
	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("vault: encode file: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".vault-*.tmp")
	if err != nil {
		return fmt.Errorf("vault: create temporary file: %w", err)
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := restrictToOwner(tmpName, false); err != nil {
		return fmt.Errorf("vault: restrict file to its owner: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("vault: write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("vault: sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("vault: close: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, FileName)); err != nil {
		return fmt.Errorf("vault: replace file: %w", err)
	}
	ok = true
	return nil
}
