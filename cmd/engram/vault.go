package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/vault"
)

// The vault commands are for the human only. Passphrases and secret values are
// read from an interactive terminal with echo off and from nowhere else, so an
// agent that runs engram through a pipe can neither supply nor learn them.
var (
	vaultStdinIsTerminal = func() bool { return vaultIsTerminal(os.Stdin) }
	vaultPrompt          = vaultReadFromTerminal
)

const (
	vaultNeedsTerminalMsg = "this command needs an interactive terminal; secrets are never read from arguments, pipes or environment variables"
	vaultUsageText        = `Usage: engram vault <command> [arguments]

Manage the local vault of credentials and access targets. Passphrases and
secret values are typed only into an interactive terminal with echo off; they
are never read from arguments, pipes or environment variables. The one
exception is "serve --stdio", started by a harness that writes the passphrase
to its standard input.

Commands:
  init                     Create the vault (asks for a new passphrase twice)
  add <name> --kind KIND [options]
                           Add an entry (asks for the passphrase, then the secret)
  list                     List entries: names, kinds and metadata, never values
  remove <name>            Remove an entry
  passphrase               Change the vault passphrase

Broker commands (you run these in a terminal; they ask for the passphrase):
  serve                    Run the broker in this terminal until Ctrl+C; agents can
                           use only what you grant while it runs
  session <name>           Create an agent session and print its token on stdout
  grant <session> <entry>  Let a session use an entry
  revoke <session> <entry> Take a grant back
  grants                   List sessions and their grants (never tokens)

Harness command (started by a program, not in a terminal):
  serve --stdio            Run the broker as a child process: standard input gives
                           the passphrase and a channel key, then one authenticated
                           JSON request per line, each answered with one line;
                           closing standard input stops it (see docs/VAULT.md)

Agent commands (no terminal or passphrase; the session token is read from
ENGRAM_VAULT_SESSION, or from the first line of standard input when that
variable is "-"):
  entries                  List the entries granted to this session, never values
  ssh <entry> -- <command...>
                           Run one command on a granted ssh-target; its output and
                           exit status come back as if ssh ran it here
  http <entry> [--method M] [--header "Name: value"]... [--data-stdin] <url>
                           Make one HTTPS request with a granted http-credential;
                           the broker adds the credential, the body goes to stdout,
                           "HTTP <status>" and the headers to stderr
  login <entry> [--show]   Log in with a granted web-login in the broker's own
                           browser (headless unless --show); the session, never
                           the password, goes to stdout as Playwright storage
                           state JSON

Options for add:
  --kind KIND        ssh-target, http-credential or web-login (required)
  --host H           ssh-target: host name or IP address
  --port N           ssh-target: port
  --user U           ssh-target: login user; web-login: user name
  --allow-host H     http-credential: a host the credential may be sent to (repeatable)
  --header TEMPLATE  http-credential: the header to send, with {secret} where the
                     value goes, e.g. "Authorization: Bearer {secret}"
  --origin URL       web-login: the only origin it may be used on, e.g. https://app.example.com
  --login-path P     web-login: the path of the login page on that origin (default /)
  --secret           ssh-target: also store a secret (asked for in the terminal, one line);
                     http-credential and web-login always ask for their secret
  --replace          Overwrite an existing entry with the same name

Examples:
  engram vault init
  engram vault add vps --kind ssh-target --host 100.64.0.1 --user deploy
  engram vault add github-api --kind http-credential --allow-host api.github.com --header "Authorization: Bearer {secret}"
  engram vault add staging-admin --kind web-login --user qa@example.com --origin https://staging.example.com --login-path /login
  engram vault list
  engram vault serve
  engram vault session deploy-check
  engram vault grant deploy-check vps
  ENGRAM_VAULT_SESSION=<token> engram vault ssh vps -- systemctl status app
  ENGRAM_VAULT_SESSION=<token> engram vault http github-api https://api.github.com/user
  ENGRAM_VAULT_SESSION=<token> engram vault login staging-admin > state.json

The vault lives in <data dir>/vault; ENGRAM_DATA_DIR sets the data directory.
See docs/VAULT.md.
`
)

func cmdVault(cfg store.Config) {
	if code := runVault(filepath.Join(cfg.DataDir, "vault"), os.Args[2:]); code != 0 {
		exitFunc(code)
	}
}

// runVault returns the process exit code. Deferred zeroing in the subcommands
// runs before the caller exits.
func runVault(dir string, args []string) int {
	if len(args) == 0 {
		fmt.Print(vaultUsageText)
		return 0
	}
	for _, a := range args {
		if a == "--" {
			break // what follows is a command for "engram vault ssh"
		}
		if a == "--help" || a == "-h" {
			fmt.Print(vaultUsageText)
			return 0
		}
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help":
		fmt.Print(vaultUsageText)
		return 0
	case "init":
		return vaultInit(dir, rest)
	case "add":
		return vaultAdd(dir, rest)
	case "list":
		return vaultList(dir, rest)
	case "remove":
		return vaultRemove(dir, rest)
	case "passphrase":
		return vaultPassphrase(dir, rest)
	case "serve":
		return vaultServe(dir, rest)
	case "session":
		return vaultSession(dir, rest)
	case "grant":
		return vaultGrant(dir, rest, false)
	case "revoke":
		return vaultGrant(dir, rest, true)
	case "grants":
		return vaultGrants(dir, rest)
	case "entries":
		return vaultEntries(dir, rest)
	case "ssh":
		return vaultSSH(dir, rest)
	case "http":
		return vaultHTTP(dir, rest)
	case "login":
		return vaultLogin(dir, rest)
	default:
		// The word is not repeated: it may be a secret typed in the wrong place.
		fmt.Fprintf(os.Stderr, "engram vault: unknown command (not shown)\n\n%s", vaultUsageText)
		return 2
	}
}

// vaultArgs is the result of parsing a subcommand's arguments by hand.
type vaultArgs struct {
	positional []string
	values     map[string][]string
	flags      map[string]bool
}

// parseVaultArgs never echoes an argument in its errors: a user may paste a
// secret in the wrong place, and the error must not repeat it.
func parseVaultArgs(args []string, valueFlags, boolFlags []string) (vaultArgs, string) {
	out := vaultArgs{values: map[string][]string{}, flags: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			out.positional = append(out.positional, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		switch {
		case containsString(boolFlags, name):
			if hasValue {
				if name == "--secret" {
					return out, "--secret takes no value; the secret is read from the terminal"
				}
				return out, name + " takes no value"
			}
			out.flags[name] = true
		case containsString(valueFlags, name):
			if !hasValue {
				if i+1 >= len(args) {
					return out, name + " needs a value"
				}
				i++
				value = args[i]
			}
			if value == "" {
				// An empty value is not the same as leaving the option out.
				return out, name + " needs a value"
			}
			out.values[name] = append(out.values[name], value)
		default:
			return out, `unknown option (not shown, in case it holds a secret); run "engram vault --help"`
		}
	}
	return out, ""
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (a vaultArgs) last(name string) string {
	v := a.values[name]
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

func vaultUsageError(msg string) int {
	fmt.Fprintf(os.Stderr, "engram vault: %s\n", msg)
	return 2
}

func vaultFail(msg string) int {
	fmt.Fprintf(os.Stderr, "engram vault: %s\n", msg)
	return 1
}

// vaultError prints the user-facing message for a vault error.
func vaultError(err error) int {
	return vaultFail(vaultErrorText(err))
}

// vaultErrorText maps vault errors to their user-facing message.
func vaultErrorText(err error) string {
	switch {
	case errors.Is(err, vault.ErrWrongPassphrase):
		return "wrong passphrase"
	case errors.Is(err, vault.ErrNoVault):
		return `no vault found; run "engram vault init"`
	default:
		return strings.TrimPrefix(err.Error(), "vault: ")
	}
}

const vaultExtraArgMsg = "unexpected extra argument; secret values are never accepted as arguments"

// vaultCheckArgs parses args, enforces the positional count and the terminal
// requirement, in that order, before anything is read.
func vaultCheckArgs(args []string, positional int, valueFlags, boolFlags []string, extraHint string) (vaultArgs, int) {
	parsed, msg := parseVaultArgs(args, valueFlags, boolFlags)
	if msg != "" {
		return parsed, vaultUsageError(msg)
	}
	if len(parsed.positional) > positional {
		return parsed, vaultUsageError(vaultExtraArgMsg + extraHint)
	}
	if len(parsed.positional) < positional {
		return parsed, vaultUsageError(`missing entry name; run "engram vault --help"`)
	}
	if !vaultStdinIsTerminal() {
		return parsed, vaultUsageError(vaultNeedsTerminalMsg)
	}
	return parsed, 0
}

// vaultOpen asks for the passphrase and unlocks the vault.
func vaultOpen(dir string) (*vault.Vault, int) {
	pass, err := vaultPrompt("Vault passphrase: ")
	if err != nil {
		return nil, vaultFail("read from terminal: " + err.Error())
	}
	v, err := vault.Open(dir, string(pass))
	clear(pass)
	if err != nil {
		return nil, vaultError(err)
	}
	return v, 0
}

// vaultMinPassphraseRunes is the shortest new passphrase accepted. A vault
// created before this rule still opens with its shorter passphrase.
const vaultMinPassphraseRunes = 12

// vaultAskNewPassphrase asks for a new passphrase twice.
func vaultAskNewPassphrase() (string, int) {
	first, err := vaultPrompt("New passphrase: ")
	if err != nil {
		return "", vaultFail("read from terminal: " + err.Error())
	}
	defer clear(first)
	second, err := vaultPrompt("Repeat new passphrase: ")
	if err != nil {
		return "", vaultFail("read from terminal: " + err.Error())
	}
	defer clear(second)
	if len(first) == 0 {
		return "", vaultFail("passphrase must not be empty")
	}
	if !bytes.Equal(first, second) {
		return "", vaultFail("passphrases do not match; nothing was changed")
	}
	// Anyone who copies the file can try passphrases offline, so its length
	// is what protects the entries.
	if utf8.RuneCount(first) < vaultMinPassphraseRunes {
		return "", vaultFail(fmt.Sprintf("passphrase must have at least %d characters; several unrelated words work well", vaultMinPassphraseRunes))
	}
	return string(first), 0
}

func vaultInit(dir string, args []string) int {
	if _, code := vaultCheckArgs(args, 0, nil, nil, ""); code != 0 {
		return code
	}
	if _, err := os.Stat(filepath.Join(dir, vault.FileName)); err == nil {
		return vaultFail("a vault already exists in " + dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return vaultFail(err.Error())
	}
	pass, code := vaultAskNewPassphrase()
	if code != 0 {
		return code
	}
	if _, err := vault.Create(dir, pass); err != nil {
		return vaultError(err)
	}
	fmt.Printf("Vault created in %s.\n", dir)
	return 0
}

var vaultKinds = map[string]vault.Kind{
	string(vault.KindSSHTarget):      vault.KindSSHTarget,
	string(vault.KindHTTPCredential): vault.KindHTTPCredential,
	string(vault.KindWebLogin):       vault.KindWebLogin,
}

func vaultAdd(dir string, args []string) int {
	parsed, code := vaultCheckArgs(args, 1,
		[]string{"--kind", "--host", "--port", "--user", "--allow-host", "--header", "--origin", "--login-path"},
		[]string{"--secret", "--replace"},
		" (use --secret to be prompted)")
	if code != 0 {
		return code
	}
	name := parsed.positional[0]
	kindArg := parsed.last("--kind")
	if kindArg == "" {
		return vaultUsageError("add needs --kind (ssh-target, http-credential or web-login)")
	}
	kind, ok := vaultKinds[kindArg]
	if !ok {
		return vaultUsageError("unknown kind; use ssh-target, http-credential or web-login")
	}
	meta := vault.Metadata{
		Host:           parsed.last("--host"),
		User:           parsed.last("--user"),
		AllowedHosts:   parsed.values["--allow-host"],
		HeaderTemplate: parsed.last("--header"),
		AllowedOrigin:  parsed.last("--origin"),
		LoginPath:      parsed.last("--login-path"),
	}
	if p := parsed.last("--port"); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return vaultUsageError("--port must be a number from 1 to 65535")
		}
		meta.Port = port
	}

	v, code := vaultOpen(dir)
	if code != 0 {
		return code
	}
	existing, err := v.List()
	if err != nil {
		return vaultError(err)
	}
	exists := false
	for _, e := range existing {
		if e.Name == name {
			exists = true
			break
		}
	}
	if exists && !parsed.flags["--replace"] {
		return vaultFail(fmt.Sprintf("entry %q already exists; use --replace to overwrite it", name))
	}

	entry := vault.Entry{Name: name, Kind: kind, Metadata: meta}
	if kind != vault.KindSSHTarget || parsed.flags["--secret"] {
		secret, err := vaultPrompt(fmt.Sprintf("Secret value for %q: ", name))
		if err != nil {
			return vaultFail("read from terminal: " + err.Error())
		}
		entry.Secret = vault.NewSecret(secret)
		clear(secret)
	}
	if err := v.Put(entry); err != nil {
		return vaultError(err)
	}
	verb := "Added"
	if exists {
		verb = "Replaced"
	}
	fmt.Printf("%s entry %q (%s).\n", verb, name, kind)
	return 0
}

func vaultList(dir string, args []string) int {
	if _, code := vaultCheckArgs(args, 0, nil, nil, ""); code != 0 {
		return code
	}
	v, code := vaultOpen(dir)
	if code != 0 {
		return code
	}
	entries, err := v.List()
	if err != nil {
		return vaultError(err)
	}
	if len(entries) == 0 {
		fmt.Println("The vault has no entries.")
		return 0
	}
	for _, e := range entries {
		fmt.Println(formatVaultEntry(e))
	}
	return 0
}

// formatVaultEntry renders the non-secret description of an entry.
func formatVaultEntry(e vault.EntryInfo) string {
	var meta []string
	m := e.Metadata
	if m.Host != "" {
		meta = append(meta, "host="+m.Host)
	}
	if m.Port != 0 {
		meta = append(meta, "port="+strconv.Itoa(m.Port))
	}
	if m.User != "" {
		meta = append(meta, "user="+m.User)
	}
	if len(m.AllowedHosts) > 0 {
		meta = append(meta, "allow-host="+strings.Join(m.AllowedHosts, ","))
	}
	if m.HeaderTemplate != "" {
		meta = append(meta, "header="+strconv.Quote(m.HeaderTemplate))
	}
	if m.AllowedOrigin != "" {
		meta = append(meta, "origin="+m.AllowedOrigin)
	}
	if m.LoginPath != "" {
		meta = append(meta, "login-path="+m.LoginPath)
	}
	cols := []string{e.Name, string(e.Kind)}
	if len(meta) > 0 {
		cols = append(cols, strings.Join(meta, " "))
	}
	secret := "secret: no"
	if e.HasSecret {
		secret = "secret: yes"
	}
	return strings.Join(append(cols, secret), "  ")
}

func vaultRemove(dir string, args []string) int {
	parsed, code := vaultCheckArgs(args, 1, nil, nil, "")
	if code != 0 {
		return code
	}
	v, code := vaultOpen(dir)
	if code != 0 {
		return code
	}
	name := parsed.positional[0]
	if err := v.Remove(name); err != nil {
		return vaultError(err)
	}
	fmt.Printf("Removed entry %q.\n", name)
	return 0
}

func vaultPassphrase(dir string, args []string) int {
	if _, code := vaultCheckArgs(args, 0, nil, nil, ""); code != 0 {
		return code
	}
	v, code := vaultOpen(dir)
	if code != 0 {
		return code
	}
	pass, code := vaultAskNewPassphrase()
	if code != 0 {
		return code
	}
	if err := v.ChangePassphrase(pass); err != nil {
		return vaultError(err)
	}
	fmt.Println("Passphrase changed.")
	return 0
}

// vaultReadFromTerminal prints prompt to stderr and reads one line from the
// terminal on stdin with echo off. The terminal state is restored when the
// read ends, fails or is interrupted.
func vaultReadFromTerminal(prompt string) ([]byte, error) {
	fmt.Fprint(os.Stderr, prompt)
	restore, err := vaultDisableEcho(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr)
		return nil, fmt.Errorf("turn off terminal echo: %w", err)
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-interrupted:
			_ = restore()
			fmt.Fprintln(os.Stderr)
			os.Exit(130)
		case <-done:
		}
	}()
	line, readErr := vaultReadLine(os.Stdin)
	close(done)
	signal.Stop(interrupted)
	restoreErr := restore()
	fmt.Fprintln(os.Stderr)
	if readErr != nil {
		clear(line)
		return nil, readErr
	}
	if restoreErr != nil {
		clear(line)
		return nil, fmt.Errorf("restore terminal: %w", restoreErr)
	}
	return line, nil
}

// vaultReadLine reads up to a newline one byte at a time, so no buffered copy
// of the secret is left behind, and zeroes every buffer it outgrows.
func vaultReadLine(r io.Reader) ([]byte, error) {
	buf := make([]byte, 0, 128)
	var one [1]byte
	defer clear(one[:])
	for {
		n, err := r.Read(one[:])
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			if len(buf) == cap(buf) {
				grown := make([]byte, len(buf), 2*cap(buf))
				copy(grown, buf)
				clear(buf)
				buf = grown
			}
			buf = append(buf, one[0])
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return nil, errors.New("input closed")
			}
			break
		}
		if err != nil {
			clear(buf)
			return nil, err
		}
	}
	if n := len(buf); n > 0 && buf[n-1] == '\r' {
		buf[n-1] = 0
		buf = buf[:n-1]
	}
	return buf, nil
}
