package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

const (
	vaultStdioTerminalMsg = `serve --stdio is meant to be started by a program, with the passphrase on its standard input; in a terminal, run "engram vault serve"`
	vaultStdioBadRequest  = "each request must be one JSON object on one line"
	vaultStdioBadKey      = "the channel key must be 64 lowercase hex characters (32 random bytes)"
	vaultStdioNotAuth     = "the request is not authenticated with the channel key"
	vaultStdioBadID       = "the request id must be an integer greater than every id already used on this channel"
	vaultStdioBadHash     = "token_sha256 must be the SHA-256 of the session token, as 64 lowercase hex characters"

	// Labels that make a request mac and a reply mac different values.
	vaultStdioReqLabel  = "engram-vault-stdio req\n"
	vaultStdioRespLabel = "engram-vault-stdio resp\n"
)

// vaultStdioRequest is one request a harness writes to "engram vault serve
// --stdio", as the JSON part of a "<mac> <json>" line.
type vaultStdioRequest struct {
	ID          int64  `json:"id"`
	Op          string `json:"op"`
	Name        string `json:"name"`
	Session     string `json:"session"`
	Entry       string `json:"entry"`
	TokenSHA256 string `json:"token_sha256"`
}

// vaultStdioReply is the one answer to each request. No reply ever holds a
// session token.
type vaultStdioReply struct {
	ID       int64  `json:"id"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	Sessions any    `json:"sessions,omitempty"`
	Entries  any    `json:"entries,omitempty"`
}

// vaultStdioChannel writes "<mac> <json>" lines with the channel key and
// checks the lines the harness writes.
type vaultStdioChannel struct {
	key    []byte
	out    io.Writer
	lastID int64
}

func (c *vaultStdioChannel) mac(label string, payload []byte) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte(label))
	m.Write(payload)
	return m.Sum(nil)
}

// send writes v as one authenticated line.
func (c *vaultStdioChannel) send(v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	line := hex.EncodeToString(c.mac(vaultStdioRespLabel, payload)) + " " + string(payload) + "\n"
	_, err := io.WriteString(c.out, line)
	return err
}

// open returns the JSON of an authenticated line, or false.
func (c *vaultStdioChannel) open(line []byte) ([]byte, bool) {
	const macLen = 2 * sha256.Size
	if len(line) <= macLen || line[macLen] != ' ' {
		return nil, false
	}
	got, err := hex.DecodeString(string(line[:macLen]))
	if err != nil {
		return nil, false
	}
	payload := line[macLen+1:]
	return payload, hmac.Equal(got, c.mac(vaultStdioReqLabel, payload))
}

// parseLowerHex32 decodes exactly 64 lowercase hex characters.
func parseLowerHex32(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 64 {
		return out, false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return out, false
		}
	}
	_, err := hex.Decode(out[:], []byte(s))
	return out, err == nil
}

// vaultServeStdio is "engram vault serve --stdio": the broker started as a
// child process by a harness. Line 1 of standard input is the passphrase
// (the only place it is read from a pipe) and line 2 a channel key the
// harness chose. Every later line in both directions is authenticated with
// that key, because another process of the same user may be able to reach
// the pipe. Closing standard input stops the broker. See docs/VAULT.md.
func vaultServeStdio(dir string, parsed vaultArgs) int {
	if len(parsed.positional) != 0 {
		return vaultUsageError("usage: engram vault serve [--stdio]")
	}
	if vaultStdinIsTerminal() {
		return vaultUsageError(vaultStdioTerminalMsg)
	}
	// The streams are taken once: standard output carries only protocol lines.
	in, out, human := os.Stdin, os.Stdout, os.Stderr
	vaultHardenProcess(human)
	bare := func(msg string) int {
		raw, _ := json.Marshal(map[string]string{"error": msg})
		_, _ = fmt.Fprintf(out, "%s\n", raw)
		return 1
	}

	pass, err := vaultReadLine(in)
	if err != nil {
		return bare("read the passphrase from standard input: " + err.Error())
	}
	defer clear(pass)
	keyLine, err := vaultReadLine(in)
	if err != nil {
		return bare("read the channel key from standard input: " + err.Error())
	}
	key, ok := parseLowerHex32(string(keyLine))
	clear(keyLine)
	if !ok {
		return bare(vaultStdioBadKey)
	}
	ch := &vaultStdioChannel{key: key[:], out: out}
	defer clear(key[:])
	fail := func(msg string) int {
		_ = ch.send(map[string]string{"error": msg})
		return 1
	}

	v, err := vault.Open(dir, string(pass))
	clear(pass)
	if err != nil {
		return fail(vaultErrorText(err))
	}
	defer v.Close()
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fail(err.Error())
	}
	b, msg := vaultStartBroker(dir, v)
	if msg != "" {
		return fail(msg)
	}
	ready := struct {
		Ready  bool   `json:"ready"`
		Socket string `json:"socket"`
		Dir    string `json:"dir"`
	}{true, broker.SocketPath(abs), abs}
	if err := ch.send(ready); err != nil {
		_ = b.Close()
		_, _ = fmt.Fprintf(human, "engram vault: write to standard output: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(human, "engram vault: broker listening on %s; it stops when standard input closes\n", ready.Socket)

	stop := make(chan error, 2)
	go func() { stop <- b.Wait() }()
	go func() {
		if err := ch.loop(bufio.NewReaderSize(in, vaultStdioMaxLine), b, v); err != nil {
			_, _ = fmt.Fprintf(human, "engram vault: %v\n", err)
		}
		stop <- nil
	}()
	waitErr := vaultWaitForStop(stop)
	closeErr := b.Close()
	if waitErr != nil {
		_, _ = fmt.Fprintf(human, "engram vault: the broker stopped: %v\n", waitErr)
		return 1
	}
	if closeErr != nil {
		_, _ = fmt.Fprintf(human, "engram vault: %s\n", closeErr)
		return 1
	}
	return 0
}

// loop answers requests until standard input ends. It returns nil at end of
// input, or the error that ended it.
func (c *vaultStdioChannel) loop(in *bufio.Reader, b *broker.Broker, v *vault.Vault) error {
	for {
		line, readErr := in.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			// Longer than any real request: drop the rest of the line
			// without keeping it, and refuse it like any other line that
			// does not verify.
			for errors.Is(readErr, bufio.ErrBufferFull) {
				_, readErr = in.ReadSlice('\n')
			}
			b.RecordRefusedStdioRequest()
			if err := c.send(vaultStdioReply{Error: vaultStdioNotAuth}); err != nil {
				return fmt.Errorf("write to standard output: %w", err)
			}
		} else if len(line) > 0 { // every line gets one answer, a blank one included
			line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			if err := c.send(c.answer(line, b, v)); err != nil {
				return fmt.Errorf("write to standard output: %w", err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read standard input: %w", readErr)
		}
	}
}

// vaultStdioMaxLine bounds one request line. A line is read before its mac
// can be checked, and another process of the same user may reach the pipe, so
// an unbounded line would let it grow the broker's memory.
const vaultStdioMaxLine = 64 << 10

func (c *vaultStdioChannel) answer(line []byte, b *broker.Broker, v *vault.Vault) vaultStdioReply {
	payload, ok := c.open(line)
	if !ok {
		b.RecordRefusedStdioRequest()
		return vaultStdioReply{Error: vaultStdioNotAuth}
	}
	// The id is read on its own first, so a request with a bad field still
	// gets its id back. Ids only go up, so a line cannot be replayed.
	var head struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		return vaultStdioReply{Error: vaultStdioBadRequest}
	}
	id, err := strconv.ParseInt(string(head.ID), 10, 64)
	if err != nil || id <= c.lastID {
		b.RecordRefusedStdioRequest()
		return vaultStdioReply{Error: vaultStdioBadID}
	}
	c.lastID = id
	var req vaultStdioRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return vaultStdioReply{ID: id, Error: vaultStdioBadRequest}
	}
	reply := vaultStdioReply{ID: id}
	switch req.Op {
	case "session":
		hash, ok := parseLowerHex32(req.TokenSHA256)
		if !ok {
			err = errors.New(vaultStdioBadHash)
		} else {
			err = b.CreateSessionWithTokenHash(req.Name, hash)
		}
	case "grant":
		err = b.AddGrant(req.Session, req.Entry)
	case "revoke":
		err = b.RemoveGrant(req.Session, req.Entry)
	case "grants":
		var g broker.GrantsResponse
		if g, err = b.Grants(); err == nil {
			// An empty list, never null: the harness reads a list.
			reply.Sessions = append([]broker.SessionGrants{}, g.Sessions...)
		}
	case "entries":
		var list []vault.EntryInfo
		if list, err = v.List(); err == nil {
			reply.Entries = append([]vault.EntryInfo{}, list...)
		} else {
			err = errors.New("the vault could not be read")
		}
	default:
		err = fmt.Errorf("unknown op %q; use session, grant, revoke, grants or entries", req.Op)
	}
	if err != nil {
		return vaultStdioReply{ID: id, Error: err.Error()}
	}
	reply.OK = true
	return reply
}
