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
)

// FileName is the name of the vault file inside the vault directory.
const FileName = "vault.json"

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

// Metadata is the non-secret description of an entry. Which fields apply
// depends on the kind; see docs/VAULT-DESIGN.md, "Entry kinds".
type Metadata struct {
	Host           string   `json:"host,omitempty"`
	Port           int      `json:"port,omitempty"`
	User           string   `json:"user,omitempty"`
	AllowedHosts   []string `json:"allowed_hosts,omitempty"`
	AllowedOrigin  string   `json:"allowed_origin,omitempty"`
	HeaderTemplate string   `json:"header_template,omitempty"`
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

// Vault is an unlocked vault. It is not safe for concurrent use.
type Vault struct {
	dir     string
	file    fileDoc
	hdr     header
	dataKey []byte
	entries map[string]storedEntry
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
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("vault: set directory mode: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
		return nil, ErrVaultExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("vault: check existing vault: %w", err)
	}

	salt, err := randomBytes(saltSize)
	if err != nil {
		return nil, err
	}
	hdr := header{Version: formatVersion, KDF: kdfName, Iterations: iterations, Salt: salt}
	hdrRaw, err := json.Marshal(hdr)
	if err != nil {
		return nil, fmt.Errorf("vault: encode header: %w", err)
	}
	dataKey, err := randomBytes(keySize)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(hdrRaw)
	v := &Vault{
		dir:     dir,
		file:    fileDoc{Header: hdrRaw, HeaderSHA256: sum[:]},
		hdr:     hdr,
		dataKey: dataKey,
		entries: map[string]storedEntry{},
	}
	if err := v.wrapKey(passphrase); err != nil {
		return nil, err
	}
	if err := v.persist(v.entries); err != nil {
		return nil, err
	}
	return v, nil
}

// Open unlocks the vault in dir. It returns ErrNoVault if there is none,
// ErrWrongPassphrase if the passphrase does not match, and ErrTampered if the
// file fails authentication or asks for weaker key derivation than the default.
func Open(dir, passphrase string) (*Vault, error) {
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoVault
	}
	if err != nil {
		return nil, fmt.Errorf("vault: read: %w", err)
	}
	var f fileDoc
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, ErrTampered
	}
	sum := sha256.Sum256(f.Header)
	if !bytes.Equal(sum[:], f.HeaderSHA256) {
		return nil, ErrTampered
	}
	var hdr header
	if err := json.Unmarshal(f.Header, &hdr); err != nil {
		return nil, ErrTampered
	}
	if hdr.Version != formatVersion {
		return nil, fmt.Errorf("vault: unsupported format version %d", hdr.Version)
	}
	if hdr.KDF != kdfName {
		return nil, fmt.Errorf("vault: unsupported key derivation %q", hdr.KDF)
	}
	if hdr.Iterations < iterations {
		return nil, fmt.Errorf("%w: key derivation iteration count %d is below the minimum %d", ErrTampered, hdr.Iterations, iterations)
	}
	if hdr.Iterations > maxIterations {
		return nil, fmt.Errorf("%w: key derivation iteration count %d is above the maximum %d", ErrTampered, hdr.Iterations, maxIterations)
	}
	if len(hdr.Salt) != saltSize {
		return nil, ErrTampered
	}

	kek, check, err := passphraseKeys(passphrase, hdr)
	if err != nil {
		return nil, err
	}
	defer clear(kek)
	if subtle.ConstantTimeCompare(check, f.KeyCheck) != 1 {
		return nil, ErrWrongPassphrase
	}
	dataKey, err := unseal(kek, f.WrappedKey, f.Header)
	if err != nil {
		return nil, err
	}
	if len(dataKey) != keySize {
		clear(dataKey)
		return nil, ErrTampered
	}
	plain, err := unseal(dataKey, f.Payload, f.Header)
	if err != nil {
		clear(dataKey)
		return nil, err
	}
	defer clear(plain)
	var doc payloadDoc
	if err := json.Unmarshal(plain, &doc); err != nil {
		clear(dataKey)
		return nil, ErrTampered
	}
	entries := make(map[string]storedEntry, len(doc.Entries))
	for _, e := range doc.Entries {
		entries[e.Name] = e
	}
	return &Vault{dir: dir, file: f, hdr: hdr, dataKey: dataKey, entries: entries}, nil
}

// List returns every entry sorted by name, without values.
func (v *Vault) List() []EntryInfo {
	out := make([]EntryInfo, 0, len(v.entries))
	for _, name := range slices.Sorted(maps.Keys(v.entries)) {
		e := v.entries[name]
		out = append(out, EntryInfo{Name: e.Name, Kind: e.Kind, Metadata: e.Metadata.clone(), HasSecret: len(e.Value) > 0})
	}
	return out
}

// Put creates or replaces the entry with e.Name and writes the vault.
func (v *Vault) Put(e Entry) error {
	if !namePattern.MatchString(e.Name) {
		return ErrInvalidName
	}
	if !e.Kind.valid() {
		return ErrInvalidKind
	}
	next := maps.Clone(v.entries)
	next[e.Name] = storedEntry{
		Name:     e.Name,
		Kind:     e.Kind,
		Metadata: e.Metadata.clone(),
		Value:    slices.Clone(e.Secret.value),
	}
	return v.persist(next)
}

// Remove deletes the entry with the given name and writes the vault.
func (v *Vault) Remove(name string) error {
	if !namePattern.MatchString(name) {
		return ErrInvalidName
	}
	if _, ok := v.entries[name]; !ok {
		return ErrEntryNotFound
	}
	next := maps.Clone(v.entries)
	delete(next, name)
	return v.persist(next)
}

// Use lends a copy of the entry's secret value to fn and zeroes that copy when
// fn returns. It returns fn's error. fn must not retain the slice.
func (v *Vault) Use(name string, fn func(secret []byte) error) error {
	e, ok := v.entries[name]
	if !ok {
		return ErrEntryNotFound
	}
	secret := slices.Clone(e.Value)
	defer clear(secret)
	return fn(secret)
}

// ChangePassphrase rewraps the data key under a new passphrase. The payload
// ciphertext is written back unchanged.
func (v *Vault) ChangePassphrase(newPassphrase string) error {
	if newPassphrase == "" {
		return ErrEmptyPassphrase
	}
	prev := v.file
	if err := v.wrapKey(newPassphrase); err != nil {
		v.file = prev
		return err
	}
	if err := writeAtomic(v.dir, v.file); err != nil {
		v.file = prev
		return err
	}
	return nil
}

// wrapKey sets the key check and wrapped data key for passphrase. The header,
// and with it the salt, stays the same for the life of the vault because it is
// the additional authenticated data of the payload too.
func (v *Vault) wrapKey(passphrase string) error {
	kek, check, err := passphraseKeys(passphrase, v.hdr)
	if err != nil {
		return err
	}
	defer clear(kek)
	wrapped, err := seal(kek, v.dataKey, v.file.Header)
	if err != nil {
		return err
	}
	v.file.KeyCheck = check
	v.file.WrappedKey = wrapped
	return nil
}

// persist encrypts entries with a fresh nonce, writes the file and, only on
// success, makes entries the in-memory state.
func (v *Vault) persist(entries map[string]storedEntry) error {
	doc := payloadDoc{Entries: make([]storedEntry, 0, len(entries))}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		doc.Entries = append(doc.Entries, entries[name])
	}
	plain, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("vault: encode entries: %w", err)
	}
	defer clear(plain)
	sealed, err := seal(v.dataKey, plain, v.file.Header)
	if err != nil {
		return err
	}
	f := v.file
	f.Payload = sealed
	if err := writeAtomic(v.dir, f); err != nil {
		return err
	}
	v.file = f
	v.entries = entries
	return nil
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
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("vault: set file mode: %w", err)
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
