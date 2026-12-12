package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/vault"
	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

// Commands that run or talk to the vault broker. serve, session, grant,
// revoke and grants are for the human: they need a terminal and the vault
// passphrase. entries and ssh are for the agent: they need only the session
// token in ENGRAM_VAULT_SESSION and never see a passphrase or a secret.

const (
	vaultSessionEnv  = "ENGRAM_VAULT_SESSION"
	vaultNoBrokerMsg = `no broker is running; start one with "engram vault serve"`
	vaultSSHUsage    = "usage: engram vault ssh <entry> -- <command...>"
)

// vaultWaitForStop blocks until SIGINT or SIGTERM, or until the broker stops
// serving on its own (stopped receives its error). Tests replace it.
var vaultWaitForStop = func(stopped <-chan error) error {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case <-sig:
		return nil
	case err := <-stopped:
		return err
	}
}

func vaultServe(dir string, args []string) int {
	if parsed, msg := parseVaultArgs(args, nil, []string{"--stdio"}); msg == "" && parsed.flags["--stdio"] {
		return vaultServeStdio(dir, parsed)
	}
	if _, code := vaultCheckArgs(args, 0, nil, nil, ""); code != 0 {
		return code
	}
	vaultHardenProcess(os.Stderr)
	v, code := vaultOpen(dir)
	if code != 0 {
		return code
	}
	defer v.Close()
	b, msg := vaultStartBroker(dir, v)
	if msg != "" {
		return vaultFail(msg)
	}
	fmt.Fprintf(os.Stderr, "engram vault: broker listening on %s\n", broker.SocketPath(dir))
	stopped := make(chan error, 1)
	go func() { stopped <- b.Wait() }()
	waitErr := vaultWaitForStop(stopped)
	closeErr := b.Close()
	if waitErr != nil {
		return vaultFail("the broker stopped: " + waitErr.Error())
	}
	if closeErr != nil {
		return vaultFail(strings.TrimPrefix(closeErr.Error(), "vault broker: "))
	}
	return 0
}

// vaultStartBroker starts the broker on an open vault, or returns the
// message that says why it could not.
func vaultStartBroker(dir string, v *vault.Vault) (*broker.Broker, string) {
	b, err := broker.Start(dir, v)
	if errors.Is(err, broker.ErrAlreadyRunning) {
		return nil, "a broker is already running for this vault"
	}
	if err != nil {
		return nil, strings.TrimPrefix(err.Error(), "vault broker: ")
	}
	return b, ""
}

// vaultCheckNames parses a human broker command that takes exactly the given
// positional names and no options, checks each name with vault.ValidName,
// then requires a terminal. An invalid name is never repeated, since it may
// be a secret pasted in the wrong place; the message names its position and
// the rule. A name that passes ValidName may be echoed later: it is at most
// 64 letters, digits, '.', '_' or '-', so it cannot carry arbitrary text.
func vaultCheckNames(args []string, labels []string, usage string) ([]string, int) {
	parsed, msg := parseVaultArgs(args, nil, nil)
	if msg != "" {
		return nil, vaultUsageError(msg)
	}
	if len(parsed.positional) != len(labels) {
		return nil, vaultUsageError("usage: " + usage)
	}
	for i, name := range parsed.positional {
		if !vault.ValidName(name) {
			return nil, vaultUsageError("invalid " + labels[i] + " (1-64 characters: letters, digits, '.', '_', '-'; must start with a letter or digit)")
		}
	}
	if !vaultStdinIsTerminal() {
		return nil, vaultUsageError(vaultNeedsTerminalMsg)
	}
	return parsed.positional, 0
}

// vaultBrokerReplyTimeout bounds the wait for reply headers in the admin
// commands and "engram vault entries". A variable so tests can shorten it.
var vaultBrokerReplyTimeout = 10 * time.Second

// vaultBrokerClient talks HTTP over the broker's Unix socket. A non-zero
// replyTimeout bounds the wait for the reply headers; "engram vault ssh"
// passes zero because a command may run for as long as it needs.
func vaultBrokerClient(dir string, replyTimeout time.Duration) *http.Client {
	path := broker.SocketPath(dir)
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		ResponseHeaderTimeout: replyTimeout,
	}}
}

// vaultBrokerSend sends one request. A failure to connect is reported as "no
// broker is running"; the returned code is non-zero when no reply arrived.
func vaultBrokerSend(client *http.Client, method, path string, body []byte, header map[string]string) (*http.Response, int) {
	resp, err := vaultBrokerDo(client, method, path, body, header)
	if err != nil {
		if vaultIsDialError(err) {
			return nil, vaultFail(vaultNoBrokerMsg)
		}
		return nil, vaultFail("talk to the broker: " + err.Error())
	}
	return resp, 0
}

func vaultBrokerDo(client *http.Client, method, path string, body []byte, header map[string]string) (*http.Response, error) {
	req, err := http.NewRequest(method, "http://engram-vault"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

func vaultIsDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// vaultBrokerRefusal prints the broker's message for a refused request.
func vaultBrokerRefusal(resp *http.Response) int {
	var e broker.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || e.Error == "" {
		return vaultFail(fmt.Sprintf("the broker answered %s", resp.Status))
	}
	return vaultFail(e.Error)
}

const (
	vaultImpostorMsg      = "the reply did not come from the broker that holds this vault; stop the broker, check the vault directory, and start it again"
	vaultNoReplyMsg       = `no reply from the broker; the change may or may not have been applied. Check with "engram vault grants".`
	vaultUnverified401Msg = `a reply said the request was not authorized, but it could not be verified; the change may or may not have been applied. Check with "engram vault grants". A real refusal means the proof did not verify or the clocks of this command and the broker differ by more than a minute.`
	vaultUnauthorizedMsg  = "the broker refused the request as not authorized: the proof did not verify, or the clocks of this command and the broker differ by more than a minute"
)

// vaultAdmin sends one administrative request. It checks that a broker
// accepts connections before asking for the passphrase, unlocks the vault
// locally, and sends a proof bound to this request; the passphrase is never
// sent. The reply is trusted only if it carries a valid response proof for
// this request's nonce, over its exact status and body, so something that
// took the broker's socket cannot report a change that did not happen. On
// success it decodes the answer into out.
func vaultAdmin(dir, method, path string, body, out any) int {
	conn, err := net.Dial("unix", broker.SocketPath(dir))
	if err != nil {
		return vaultFail(vaultNoBrokerMsg)
	}
	_ = conn.Close()

	v, code := vaultOpen(dir)
	if code != 0 {
		return code
	}
	defer v.Close()
	var raw []byte
	if body != nil {
		if raw, err = json.Marshal(body); err != nil {
			return vaultFail(err.Error())
		}
	}
	nonce := make([]byte, broker.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return vaultFail("create a nonce: " + err.Error())
	}
	ts := time.Now().UnixNano()
	header := map[string]string{broker.ProofHeader: broker.ProofHeaderValue(nonce, ts, v.RequestProof(nonce, ts, method, path, raw))}

	// Once the request may have left, a missing or incomplete reply does not
	// mean nothing happened: something holding the socket may have kept the
	// request or delivered it.
	resp, err := vaultBrokerDo(vaultBrokerClient(dir, vaultBrokerReplyTimeout), method, path, raw, header)
	if err != nil {
		if vaultIsDialError(err) {
			return vaultFail(vaultNoBrokerMsg)
		}
		return vaultFail(vaultNoReplyMsg)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return vaultFail(vaultNoReplyMsg)
	}
	proofHex, signed := resp.Header[http.CanonicalHeaderKey(broker.ResponseProofHeader)]
	if !signed && resp.StatusCode == http.StatusUnauthorized {
		// The broker does not sign refusals of unauthenticated requests, so
		// this body cannot be trusted and is not printed. For a change, the
		// 401 may come from something that delivered the request anyway.
		if method != http.MethodGet {
			return vaultFail(vaultUnverified401Msg)
		}
		return vaultFail(vaultUnauthorizedMsg)
	}
	proof, err := hex.DecodeString(strings.Join(proofHex, ""))
	if !signed || err != nil || !v.VerifyResponseProof(nonce, resp.StatusCode, answer, proof) {
		return vaultFail(vaultImpostorMsg)
	}
	if resp.StatusCode/100 != 2 {
		var e broker.ErrorResponse
		if err := json.Unmarshal(answer, &e); err != nil || e.Error == "" {
			return vaultFail(fmt.Sprintf("the broker answered %s", resp.Status))
		}
		return vaultFail(e.Error)
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return vaultFail("the broker gave an unreadable answer")
	}
	return 0
}

func vaultSession(dir string, args []string) int {
	names, code := vaultCheckNames(args, []string{"session name"}, "engram vault session <name>")
	if code != 0 {
		return code
	}
	var s broker.SessionResponse
	if code := vaultAdmin(dir, http.MethodPost, "/v1/admin/sessions", broker.SessionRequest{Name: names[0]}, &s); code != 0 {
		return code
	}
	fmt.Println(s.Token)
	fmt.Fprintf(os.Stderr, "engram vault: created session %q; give the token above to the agent as %s. It can use only the entries you grant to this session.\n", s.Name, vaultSessionEnv)
	return 0
}

func vaultGrant(dir string, args []string, revoke bool) int {
	usage, method, done := "engram vault grant <session> <entry>", http.MethodPost, "Granted %q to session %q.\n"
	if revoke {
		usage, method, done = "engram vault revoke <session> <entry>", http.MethodDelete, "Revoked %q from session %q.\n"
	}
	names, code := vaultCheckNames(args, []string{"session name", "entry name"}, usage)
	if code != 0 {
		return code
	}
	var g broker.GrantRequest
	if code := vaultAdmin(dir, method, "/v1/admin/grants", broker.GrantRequest{Session: names[0], Entry: names[1]}, &g); code != 0 {
		return code
	}
	fmt.Printf(done, g.Entry, g.Session)
	return 0
}

func vaultGrants(dir string, args []string) int {
	if _, code := vaultCheckNames(args, nil, "engram vault grants"); code != 0 {
		return code
	}
	var g broker.GrantsResponse
	if code := vaultAdmin(dir, http.MethodGet, "/v1/admin/grants", nil, &g); code != 0 {
		return code
	}
	if len(g.Sessions) == 0 {
		fmt.Println("No sessions.")
		return 0
	}
	for _, s := range g.Sessions {
		names := make([]string, len(s.Entries))
		for i, e := range s.Entries {
			names[i] = e
			if slices.Contains(s.Changed, e) {
				names[i] = e + " (entry changed; grant again)"
			}
		}
		entries := strings.Join(names, ", ")
		if entries == "" {
			entries = "(no grants)"
		}
		fmt.Printf("%s  %s\n", s.Name, entries)
	}
	return 0
}

// vaultAgentToken returns the session token the agent was given.
func vaultAgentToken() (string, int) {
	token := os.Getenv(vaultSessionEnv)
	if token == "-" {
		return vaultAgentTokenFromStdin()
	}
	if token == "" {
		return "", vaultUsageError(vaultSessionEnv + ` is not set; it must hold a session token from "engram vault session <name>"`)
	}
	return token, 0
}

// vaultAgentTokenFromStdin reads the token as the first line of standard
// input, one byte at a time so that what follows stays there for the command.
// A harness uses it to keep the token out of the command's environment, which
// other processes of the same user can read.
func vaultAgentTokenFromStdin() (string, int) {
	const maxLine = 256
	// One byte of room past the limit, so the buffer is never reallocated and
	// the deferred clear reaches every byte that was read.
	line := make([]byte, 0, maxLine+1)
	defer clear(line[:cap(line)])
	one := make([]byte, 1)
	for len(line) <= maxLine {
		if n, err := os.Stdin.Read(one); n == 0 || err != nil {
			break
		}
		if one[0] == '\n' {
			if token := strings.TrimSuffix(string(line), "\r"); token != "" {
				return token, 0
			}
			break
		}
		line = append(line, one[0])
	}
	return "", vaultUsageError(vaultSessionEnv + ` is "-" but standard input does not start with a session token line`)
}

func vaultEntries(dir string, args []string) int {
	if len(args) != 0 {
		return vaultUsageError("usage: engram vault entries")
	}
	token, code := vaultAgentToken()
	if code != 0 {
		return code
	}
	resp, err := vaultBrokerDo(vaultBrokerClient(dir, vaultBrokerReplyTimeout), http.MethodGet, "/v1/entries", nil, map[string]string{"Authorization": "Bearer " + token})
	if err != nil {
		if vaultIsDialError(err) {
			return vaultFail(vaultNoBrokerMsg)
		}
		return vaultFail("the broker did not answer")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return vaultBrokerRefusal(resp)
	}
	var out broker.EntriesResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return vaultFail("the broker gave an unreadable answer")
	}
	if len(out.Entries) == 0 {
		fmt.Println("No entries are granted to this session.")
		return 0
	}
	for _, e := range out.Entries {
		fmt.Println(formatVaultEntry(e))
	}
	return 0
}

// vaultSSH runs a command on a granted ssh target through the broker, copies
// its output to stdout and stderr as it arrives, and returns the remote exit
// status.
func vaultSSH(dir string, args []string) int {
	if len(args) < 3 || args[1] != "--" || strings.HasPrefix(args[0], "-") {
		return vaultUsageError(vaultSSHUsage)
	}
	entry, command := args[0], strings.Join(args[2:], " ")
	token, code := vaultAgentToken()
	if code != 0 {
		return code
	}
	body, err := json.Marshal(broker.SSHRequest{Entry: entry, Command: command})
	if err != nil {
		return vaultFail(err.Error())
	}
	resp, code := vaultBrokerSend(vaultBrokerClient(dir, 0), http.MethodPost, "/v1/ssh", body, map[string]string{"Authorization": "Bearer " + token})
	if code != 0 {
		return code
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return vaultBrokerRefusal(resp)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var f broker.Frame
		if err := dec.Decode(&f); err != nil {
			if errors.Is(err, io.EOF) {
				return vaultFail("the broker closed the connection before the command finished")
			}
			return vaultFail("the broker gave an unreadable answer")
		}
		switch {
		case f.Exit != nil:
			return *f.Exit
		case f.Error != "":
			return vaultFail(f.Error)
		}
		_, _ = os.Stdout.Write(f.Stdout)
		_, _ = os.Stderr.Write(f.Stderr)
	}
}
