package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/vault/broker"
)

const (
	vaultHTTPUsage = `usage: engram vault http <entry> [--method M] [--header "Name: value"]... [--data-stdin] <url>`
)

// vaultHTTP asks the broker to make one HTTPS request with a granted
// http-credential. The response body goes to stdout; "HTTP <status>" and the
// response headers go to stderr. Any HTTP response exits 0, whatever its
// status; a refusal or a failed request exits non-zero with the reason.
func vaultHTTP(dir string, args []string) int {
	parsed, msg := parseVaultArgs(args, []string{"--method", "--header"}, []string{"--data-stdin"})
	if msg != "" {
		return vaultUsageError(msg)
	}
	if len(parsed.positional) != 2 {
		return vaultUsageError(vaultHTTPUsage)
	}
	req := broker.HTTPRequest{Entry: parsed.positional[0], URL: parsed.positional[1], Method: "GET"}
	if m := parsed.last("--method"); m != "" {
		req.Method = strings.ToUpper(m)
	}
	for _, h := range parsed.values["--header"] {
		name, value, ok := strings.Cut(h, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return vaultUsageError(`--header must be "Name: value"`)
		}
		req.Headers = append(req.Headers, broker.HTTPHeader{Name: strings.TrimSpace(name), Value: strings.TrimSpace(value)})
	}
	token, code := vaultAgentToken()
	if code != 0 {
		return code
	}
	if parsed.flags["--data-stdin"] {
		body, err := io.ReadAll(io.LimitReader(os.Stdin, broker.MaxHTTPRequestBody+1))
		if err != nil {
			return vaultFail("read standard input: " + err.Error())
		}
		if len(body) > broker.MaxHTTPRequestBody {
			return vaultFail(fmt.Sprintf("the request body on standard input must be at most %d MiB", broker.MaxHTTPRequestBody>>20))
		}
		req.Body = body
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return vaultFail(err.Error())
	}
	resp, code := vaultBrokerSend(vaultBrokerClient(dir, 0), http.MethodPost, "/v1/http", raw, map[string]string{"Authorization": "Bearer " + token})
	if code != 0 {
		return code
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return vaultBrokerRefusal(resp)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var f broker.HTTPFrame
		if err := dec.Decode(&f); err != nil {
			if errors.Is(err, io.EOF) {
				return vaultFail("the broker closed the connection before the response ended")
			}
			return vaultFail("the broker gave an unreadable answer")
		}
		switch {
		case f.Error != "":
			return vaultFail(f.Error)
		case f.Status != 0:
			fmt.Fprintf(os.Stderr, "HTTP %d\n", f.Status)
			for _, h := range f.Headers {
				fmt.Fprintf(os.Stderr, "%s: %s\n", h.Name, h.Value)
			}
		case f.End && f.Truncated:
			return vaultFail(fmt.Sprintf("the response body was cut at %d MiB", broker.MaxHTTPResponseBody>>20))
		case f.End:
			return 0
		}
		_, _ = os.Stdout.Write(f.Body)
	}
}
