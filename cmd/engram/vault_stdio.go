package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

const (
	vaultStdioTerminalMsg = `serve --stdio is meant to be started by a program, with the passphrase on its standard input; in a terminal, run "engram vault serve"`
	vaultStdioBadRequest  = "each request must be one JSON object on one line"
)

// vaultStdioRequest is one line a harness writes to "engram vault serve
// --stdio" after the passphrase.
type vaultStdioRequest struct {
	ID      json.Number `json:"id"`
	Op      string      `json:"op"`
	Name    string      `json:"name"`
	Session string      `json:"session"`
	Entry   string      `json:"entry"`
}

// vaultStdioReply is the one line answered for each request. Exactly one of
// Error, Token, Sessions and Entries is set, or none for grant and revoke.
type vaultStdioReply struct {
	ID       json.Number `json:"id"`
	OK       bool        `json:"ok"`
	Error    string      `json:"error,omitempty"`
	Token    string      `json:"token,omitempty"`
	Sessions any         `json:"sessions,omitempty"`
	Entries  any         `json:"entries,omitempty"`
}

// vaultServeStdio is "engram vault serve --stdio": the broker started as a
// child process by a harness. The first line of standard input is the
// passphrase; this is the only command that reads it from a pipe, because
// the pipe belongs to the parent process that asked the human for it. After
// the ready line, each input line is one administrative request and each
// output line its answer, in order. These requests carry no proof: only the
// parent holds the pipe. Closing standard input stops the broker.
func vaultServeStdio(dir string, parsed vaultArgs) int {
	if len(parsed.positional) != 0 {
		return vaultUsageError("usage: engram vault serve [--stdio]")
	}
	if vaultStdinIsTerminal() {
		return vaultUsageError(vaultStdioTerminalMsg)
	}
	// The streams are taken once: standard output carries only protocol lines.
	in, out, human := os.Stdin, os.Stdout, os.Stderr
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	fail := func(msg string) int {
		_ = enc.Encode(map[string]string{"error": msg})
		return 1
	}

	pass, err := vaultReadLine(in)
	if err != nil {
		return fail("read the passphrase from standard input: " + err.Error())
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
	if err := enc.Encode(ready); err != nil {
		_ = b.Close()
		fmt.Fprintf(human, "engram vault: write to standard output: %v\n", err)
		return 1
	}
	fmt.Fprintf(human, "engram vault: broker listening on %s; it stops when standard input closes\n", ready.Socket)

	stop := make(chan error, 2)
	go func() { stop <- b.Wait() }()
	go func() {
		if err := vaultStdioLoop(bufio.NewReader(in), enc, b, v); err != nil {
			fmt.Fprintf(human, "engram vault: %v\n", err)
		}
		stop <- nil
	}()
	waitErr := vaultWaitForStop(stop)
	closeErr := b.Close()
	if waitErr != nil {
		fmt.Fprintf(human, "engram vault: the broker stopped: %v\n", waitErr)
		return 1
	}
	if closeErr != nil {
		fmt.Fprintf(human, "engram vault: %s\n", closeErr)
		return 1
	}
	return 0
}

// vaultStdioLoop answers requests until standard input ends. It returns nil
// at end of input, or the error that ended it.
func vaultStdioLoop(in *bufio.Reader, enc *json.Encoder, b *broker.Broker, v *vault.Vault) error {
	for {
		line, readErr := in.ReadBytes('\n')
		if len(line) > 0 { // every line gets one answer, a blank one included
			if err := enc.Encode(vaultStdioAnswer(line, b, v)); err != nil {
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

func vaultStdioAnswer(line []byte, b *broker.Broker, v *vault.Vault) vaultStdioReply {
	// The id is read on its own first, so a request with a bad field still
	// gets its id back.
	var head struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return vaultStdioReply{Error: vaultStdioBadRequest}
	}
	var req vaultStdioRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return vaultStdioReply{ID: head.ID, Error: vaultStdioBadRequest}
	}
	reply := vaultStdioReply{ID: req.ID}
	var err error
	switch req.Op {
	case "session":
		var s broker.SessionResponse
		if s, err = b.CreateSession(req.Name); err == nil {
			reply.Token = s.Token
		}
	case "grant":
		err = b.AddGrant(req.Session, req.Entry)
	case "revoke":
		err = b.RemoveGrant(req.Session, req.Entry)
	case "grants":
		var g broker.GrantsResponse
		if g, err = b.Grants(); err == nil {
			reply.Sessions = g.Sessions
		}
	case "entries":
		var list []vault.EntryInfo
		if list, err = v.List(); err == nil {
			reply.Entries = list
		} else {
			err = errors.New("the vault could not be read")
		}
	default:
		err = fmt.Errorf("unknown op %q; use session, grant, revoke, grants or entries", req.Op)
	}
	if err != nil {
		return vaultStdioReply{ID: req.ID, Error: err.Error()}
	}
	reply.OK = true
	return reply
}
