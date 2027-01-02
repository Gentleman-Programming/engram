package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	passwordPrefix = "pbkdf2-sha256:600000:"
	saltSize       = 16
	totpSecretSize = 20
)

var errInvalidCredential = errors.New("invalid credential")

// HashPassword returns a salted verifier for storage, not a login token.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errInvalidCredential
	}
	salt := make([]byte, saltSize)
	rand.Read(salt)
	key, err := passwordKey(password, salt)
	if err != nil {
		return "", err
	}
	return passwordPrefix + hex.EncodeToString(salt) + ":" + key, nil
}

func passwordKey(password string, salt []byte) (string, error) {
	key, err := pbkdf2.Key(sha256.New, password, salt, 600_000, sha256.Size)
	if err != nil {
		return "", errInvalidCredential
	}
	return hex.EncodeToString(key), nil
}

// VerifyPassword accepts only the fixed work factor emitted by HashPassword.
func VerifyPassword(password, verifier string) bool {
	body, ok := strings.CutPrefix(verifier, passwordPrefix)
	if !ok || password == "" || len(body) != 2*saltSize+1+2*sha256.Size {
		return false
	}
	saltHex, expected, ok := strings.Cut(body, ":")
	if !ok || len(saltHex) != 2*saltSize {
		return false
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return false
	}
	actual, err := passwordKey(password, salt)
	return err == nil && subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// GenerateTOTPSecret returns raw bytes; encode as Base32 only for provisioning.
func GenerateTOTPSecret() []byte {
	secret := make([]byte, totpSecretSize)
	rand.Read(secret)
	return secret
}

func totpCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errInvalidCredential
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// EncryptTOTPSecret binds a seed to a stable account ID. Use a dedicated key
// independent of session signing and managed token verification.
func EncryptTOTPSecret(key []byte, userID string, secret []byte) ([]byte, error) {
	if strings.TrimSpace(userID) == "" || len(secret) != totpSecretSize {
		return nil, errInvalidCredential
	}
	aead, err := totpCipher(key)
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nil, secret, []byte(userID)), nil
}

// DecryptTOTPSecret authenticates the ciphertext and account before returning the seed.
func DecryptTOTPSecret(key []byte, userID string, sealed []byte) ([]byte, error) {
	aead, err := totpCipher(key)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(userID) == "" || len(sealed) != totpSecretSize+aead.Overhead() {
		return nil, errInvalidCredential
	}
	secret, err := aead.Open(nil, nil, sealed, []byte(userID))
	if err != nil {
		return nil, errInvalidCredential
	}
	return secret, nil
}

// VerifyTOTP checks the current RFC 6238 step. Pass -1 for an unused seed.
// Before granting access, atomically advance this seed's stored step only if
// it is still lower than the returned step.
func VerifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	if len(secret) != totpSecretSize || len(code) != 6 || now.Unix() < 0 {
		return 0, false
	}
	step := now.Unix() / 30
	if step <= lastStep {
		return 0, false
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret) // RFC 6238 authenticator profile.
	mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 0x0f
	value := binary.BigEndian.Uint32(digest[offset:]) & 0x7fffffff
	expected := fmt.Sprintf("%06d", value%1_000_000)
	if subtle.ConstantTimeCompare([]byte(code), []byte(expected)) != 1 {
		return 0, false
	}
	return step, true
}

// GenerateBackupCode returns a display-once code with at least 128 random bits.
func GenerateBackupCode() string {
	return rand.Text()
}

// BackupCodeDigest is the only representation to persist. The store must
// atomically consume the matching digest for the account on successful use.
func BackupCodeDigest(code string) string {
	digest := sha256.Sum256([]byte(code))
	return hex.EncodeToString(digest[:])
}
