package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
)

const (
	formatVersion     = 1
	kdfName           = "pbkdf2-sha256"
	defaultIterations = 600000
	// maxIterations bounds the cost a vault file can demand, so a planted
	// file cannot make Open hang in the key derivation.
	maxIterations = 10 * defaultIterations
	saltSize      = 16
	keySize       = 32 // AES-256
)

// iterations is the PBKDF2 cost used for new vaults and the minimum accepted
// when opening one. Tests lower it for speed; production never changes it.
var iterations = defaultIterations

// passphraseCheckLabel is authenticated with a passphrase-derived key so a
// wrong passphrase can be told apart from a tampered file.
var passphraseCheckLabel = []byte("engram vault passphrase check v1")

// header is the plaintext part of the vault file. Its exact bytes are the
// additional authenticated data of both encryptions.
type header struct {
	Version    int    `json:"version"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       []byte `json:"salt"`
}

// passphraseKeys derives the key-encryption key and the passphrase-check value.
// The caller must clear the returned key.
func passphraseKeys(passphrase string, h header) (kek, check []byte, err error) {
	derived, err := pbkdf2.Key(sha256.New, passphrase, h.Salt, h.Iterations, 2*keySize)
	if err != nil {
		return nil, nil, fmt.Errorf("vault: derive key: %w", err)
	}
	kek = derived[:keySize]
	mac := hmac.New(sha256.New, derived[keySize:])
	mac.Write(passphraseCheckLabel)
	check = mac.Sum(nil)
	clear(derived[keySize:])
	return kek, check, nil
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("vault: random: %w", err)
	}
	return b, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("vault: cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// seal encrypts plaintext with a fresh random nonce and returns nonce||ciphertext.
func seal(key, plaintext, aad []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(gcm.NonceSize())
	if err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, aad), nil
}

// unseal reverses seal. Any failure is reported as ErrTampered.
func unseal(key, sealed, aad []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return nil, ErrTampered
	}
	nonce, ciphertext := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrTampered
	}
	return plaintext, nil
}
