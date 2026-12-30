package auth_test

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
)

func TestCredentialPassword(t *testing.T) {
	const password = " example password "
	first, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	second, err := auth.HashPassword(password)
	if err != nil || first == second {
		t.Fatal("expected independently salted verifiers")
	}
	const prefix = "pbkdf2-sha256:600000:"
	saltHex, keyHex, ok := strings.Cut(strings.TrimPrefix(first, prefix), ":")
	salt, err := hex.DecodeString(saltHex)
	if !ok || err != nil || len(salt) != 16 {
		t.Fatal("invalid password salt")
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, 600000, 32)
	if err != nil || keyHex != hex.EncodeToString(key) {
		t.Fatal("incorrect PBKDF2 verifier")
	}
	if !auth.VerifyPassword(password, first) || auth.VerifyPassword(strings.TrimSpace(password), first) {
		t.Fatal("expected exact password match only")
	}
	if hash, err := auth.HashPassword(""); err == nil || hash != "" {
		t.Fatal("hashed empty password")
	}
	for _, invalid := range []string{"", first[1:], first + "00", prefix + "zz:" + keyHex, prefix + saltHex + ":zz", strings.Replace(first, "600000", "1", 1)} {
		if auth.VerifyPassword(password, invalid) {
			t.Fatal("accepted malformed verifier")
		}
	}
}

func TestCredentialTOTPSeed(t *testing.T) {
	seed := auth.GenerateTOTPSecret()
	if len(seed) != 20 || bytes.Equal(seed, auth.GenerateTOTPSecret()) {
		t.Fatal("expected independent 160-bit secrets")
	}
	key := bytes.Repeat([]byte{1}, 32)
	sealed, err := auth.EncryptTOTPSecret(key, "alice", seed)
	if err != nil || bytes.Contains(sealed, seed) {
		t.Fatal("seed not encrypted")
	}
	second, err := auth.EncryptTOTPSecret(key, "alice", seed)
	if err != nil || bytes.Equal(sealed, second) {
		t.Fatal("expected randomized encryption")
	}
	got, err := auth.DecryptTOTPSecret(key, "alice", sealed)
	if err != nil || !bytes.Equal(got, seed) {
		t.Fatal("seed did not round trip")
	}
	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 1
	for _, tt := range []struct {
		name string
		key  []byte
		user string
		data []byte
	}{
		{"wrong key", make([]byte, 32), "alice", sealed},
		{"wrong identity", key, "bob", sealed},
		{"tampered", key, "alice", tampered},
		{"truncated", key, "alice", sealed[:1]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if plain, err := auth.DecryptTOTPSecret(tt.key, tt.user, tt.data); err == nil || plain != nil {
				t.Fatal("returned unauthenticated seed")
			}
		})
	}
	for _, tt := range []struct {
		name string
		key  []byte
		user string
		seed []byte
	}{
		{"short key", key[:16], "alice", seed},
		{"missing identity", key, "", seed},
		{"short secret", key, "alice", seed[:1]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if data, err := auth.EncryptTOTPSecret(tt.key, tt.user, tt.seed); err == nil || data != nil {
				t.Fatal("accepted invalid encryption inputs")
			}
		})
	}
}

func TestCredentialTOTP(t *testing.T) {
	// RFC 6238 Appendix B, SHA-1 column reduced to six decimal digits.
	seed := []byte("12345678901234567890")
	for _, tt := range []struct {
		unix int64
		code string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		now := time.Unix(tt.unix, 0)
		t.Run(now.UTC().Format(time.RFC3339), func(t *testing.T) {
			want := tt.unix / 30
			step, ok := auth.VerifyTOTP(seed, tt.code, now, want-1)
			if !ok || step != want {
				t.Fatal("RFC vector failed")
			}
			for _, last := range []int64{want, want + 1} {
				if _, ok := auth.VerifyTOTP(seed, tt.code, now, last); ok {
					t.Fatal("accepted replay or rollback")
				}
			}
		})
	}
	for _, invalid := range []string{"287083", "28708", "0287082", "287082 ", "28708x"} {
		if _, ok := auth.VerifyTOTP(seed, invalid, time.Unix(59, 0), 0); ok {
			t.Fatal("accepted wrong or malformed code")
		}
	}
	if _, ok := auth.VerifyTOTP(seed, "287082", time.Unix(60, 0), 0); ok {
		t.Fatal("accepted expired code")
	}
}

func TestCredentialBackupCode(t *testing.T) {
	code := auth.GenerateBackupCode()
	if len(code) < 26 || code == auth.GenerateBackupCode() {
		t.Fatal("expected independent high-entropy codes")
	}
	want := sha256.Sum256([]byte(code))
	if auth.BackupCodeDigest(code) != hex.EncodeToString(want[:]) {
		t.Fatal("expected SHA-256 digest for storage")
	}
}
