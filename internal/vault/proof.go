package vault

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"strconv"
)

// proofInfo separates the administrative proof key from every other use of
// the data key.
const proofInfo = "engram vault admin proof v1"

// Labels that keep request and response proofs apart, so one can never be
// presented as the other.
const (
	requestLabel  = "req"
	responseLabel = "resp"
)

// RequestProof proves that the caller unlocked this vault (knows its
// passphrase) and binds that proof to one request: HMAC-SHA256 over "req",
// the nonce, the Unix timestamp in nanoseconds as decimal text, the method,
// the path and the
// body, each length-prefixed, keyed by a key derived from the data key.
// It returns nil after Close.
func (v *Vault) RequestProof(nonce []byte, unixNano int64, method, path string, body []byte) []byte {
	return v.mac(requestLabel, nonce, []byte(strconv.FormatInt(unixNano, 10)), []byte(method), []byte(path), body)
}

// VerifyRequestProof reports, in constant time, whether proof is the
// RequestProof of the same fields. It returns false after Close.
func (v *Vault) VerifyRequestProof(nonce []byte, unixNano int64, method, path string, body, proof []byte) bool {
	return verify(v.RequestProof(nonce, unixNano, method, path, body), proof)
}

// ResponseProof proves that a response to the request carrying nonce comes
// from a holder of this vault's key: HMAC-SHA256 over "resp", the nonce, the
// status code as decimal text and the exact body bytes. It returns nil after
// Close.
func (v *Vault) ResponseProof(nonce []byte, status int, body []byte) []byte {
	return v.mac(responseLabel, nonce, []byte(strconv.Itoa(status)), body)
}

// VerifyResponseProof reports, in constant time, whether proof is the
// ResponseProof of the same fields. It returns false after Close.
func (v *Vault) VerifyResponseProof(nonce []byte, status int, body, proof []byte) bool {
	return verify(v.ResponseProof(nonce, status, body), proof)
}

func verify(want, got []byte) bool {
	return want != nil && hmac.Equal(want, got)
}

// mac computes HMAC-SHA256 over label and fields, each prefixed with its
// length, with the proof key. The proof key never leaves this function.
func (v *Vault) mac(label string, fields ...[]byte) []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.dataKey == nil {
		return nil
	}
	key, err := hkdf.Key(sha256.New, v.dataKey, nil, proofInfo, keySize)
	if err != nil {
		return nil
	}
	defer clear(key)
	m := hmac.New(sha256.New, key)
	for _, field := range append([][]byte{[]byte(label)}, fields...) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		m.Write(n[:])
		m.Write(field)
	}
	return m.Sum(nil)
}
