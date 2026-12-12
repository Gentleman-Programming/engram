package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"

	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

const vaultLoginUsage = `usage: engram vault login <entry> [--show]`

// maxVaultLoginReply bounds the session the broker hands back: cookies and
// one origin's localStorage.
const maxVaultLoginReply = 32 << 20

// vaultLogin asks the broker to log in with a granted web-login in a browser
// of its own and writes the resulting session, as Playwright storage state
// JSON, to stdout. --show makes the broker's browser window visible. A
// refusal or a failed login exits 1 with the reason on stderr.
func vaultLogin(dir string, args []string) int {
	parsed, msg := parseVaultArgs(args, nil, []string{"--show"})
	if msg != "" {
		return vaultUsageError(msg)
	}
	if len(parsed.positional) != 1 {
		return vaultUsageError(vaultLoginUsage)
	}
	token, code := vaultAgentToken()
	if code != 0 {
		return code
	}
	raw, err := json.Marshal(broker.LoginRequest{Entry: parsed.positional[0], Show: parsed.flags["--show"]})
	if err != nil {
		return vaultFail(err.Error())
	}
	// No limit on the wait for the reply headers: the broker bounds a login
	// itself. The reply body is capped below.
	resp, code := vaultBrokerSend(vaultBrokerClient(dir, 0), http.MethodPost, "/v1/login", raw, map[string]string{"Authorization": "Bearer " + token})
	if code != 0 {
		return code
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return vaultBrokerRefusal(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxVaultLoginReply+1))
	if err != nil || len(body) > maxVaultLoginReply || !json.Valid(body) {
		return vaultFail("the broker gave an unreadable answer")
	}
	if n, err := os.Stdout.Write(body); err != nil || n != len(body) {
		return vaultFail("could not write the session to standard output")
	}
	return 0
}
