package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// BrowserEnv names the environment variable of the broker process that sets
// the browser used for web logins. It is a setting of the human who starts
// the broker; nothing an agent sends chooses the program.
const BrowserEnv = "ENGRAM_VAULT_BROWSER"

// maxCDPMessage bounds one DevTools protocol message from the browser.
const maxCDPMessage = 32 << 20

var (
	// browserPath finds the browser to run. Tests replace it with a fake.
	browserPath = findBrowser
	// onBrowserStart, when set, is told the process id and profile directory
	// of every browser the broker starts. Tests set it; nothing else does.
	onBrowserStart func(pid int, profile string)
	// browserCloseWait bounds the wait for the browser to exit after it was
	// asked to close; then it is killed. Tests shorten it.
	browserCloseWait = 3 * time.Second
	// profileRemoveWait bounds the retries to remove the profile directory:
	// on Windows its files stay locked for a moment after the browser exits.
	profileRemoveWait = 5 * time.Second

	errBrowserGone = errors.New("the browser closed the DevTools pipe")
)

// findBrowser returns the browser named by BrowserEnv when it is set, else
// the first installed Chrome, Edge or Chromium in the usual places for this
// system, then, on Linux, on PATH.
func findBrowser() (string, bool) {
	if p := os.Getenv(BrowserEnv); p != "" {
		return p, isFile(p)
	}
	for _, p := range browserCandidates() {
		if isFile(p) {
			return p, true
		}
	}
	if runtime.GOOS == "linux" {
		for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "microsoft-edge-stable"} {
			if p, err := exec.LookPath(name); err == nil {
				return p, true
			}
		}
	}
	return "", false
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func browserCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		var out []string
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
			if base == "" {
				continue
			}
			out = append(out,
				filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(base, "Chromium", "Application", "chrome.exe"))
		}
		return out
	case "darwin":
		var out []string
		for _, base := range []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")} {
			out = append(out,
				filepath.Join(base, "Google Chrome.app", "Contents", "MacOS", "Google Chrome"),
				filepath.Join(base, "Microsoft Edge.app", "Contents", "MacOS", "Microsoft Edge"),
				filepath.Join(base, "Chromium.app", "Contents", "MacOS", "Chromium"))
		}
		return out
	default:
		return []string{"/usr/bin/google-chrome", "/usr/bin/google-chrome-stable", "/usr/bin/chromium", "/usr/bin/chromium-browser",
			"/usr/bin/microsoft-edge", "/usr/bin/microsoft-edge-stable", "/snap/bin/chromium"}
	}
}

// browserArgs is the complete argument vector after the program. Nothing in
// it comes from the agent. The DevTools protocol goes over the pipe named by
// pipeFlags; no debugging port is opened.
func browserArgs(profile string, show bool, pipeFlags []string) []string {
	args := []string{"--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check", "--disable-extensions",
		"--disable-sync", "--disable-background-networking", "--disable-component-update", "--no-pings"}
	if !show {
		args = append(args, "--headless=new")
	}
	if runtime.GOOS == "darwin" {
		// Without it Chrome asks the macOS Keychain for a key to encrypt the
		// throwaway profile, which can wait on a system prompt.
		args = append(args, "--use-mock-keychain")
	}
	args = append(args, pipeFlags...)
	return append(args, "about:blank")
}

// browser is a running browser driven over its DevTools pipe.
type browser struct {
	cmd    *exec.Cmd
	cdp    *cdpConn
	pipes  []io.Closer
	exited chan struct{}
}

// launchBrowser starts the browser with a profile in profile and connects to
// its DevTools pipe. Its output is discarded: it can echo page console text.
func launchBrowser(path, profile string, show bool) (*browser, error) {
	cmd := exec.Command(path)
	flags, toBrowser, fromBrowser, closeChildEnds, err := debugPipes(cmd)
	if err != nil {
		return nil, err
	}
	cmd.Args = append([]string{path}, browserArgs(profile, show, flags)...)
	err = cmd.Start()
	closeChildEnds()
	if err != nil {
		_ = toBrowser.Close()
		_ = fromBrowser.Close()
		return nil, err
	}
	if onBrowserStart != nil {
		onBrowserStart(cmd.Process.Pid, profile)
	}
	b := &browser{cmd: cmd, pipes: []io.Closer{toBrowser, fromBrowser}, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(b.exited)
	}()
	b.cdp = newCDPConn(toBrowser, fromBrowser)
	return b, nil
}

func (b *browser) kill() { _ = b.cmd.Process.Kill() }

// shutdown asks the browser to close, kills it if it has not exited within
// browserCloseWait, waits for it and closes the broker's pipe ends.
func (b *browser) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), browserCloseWait)
	defer cancel()
	_ = b.cdp.call(ctx, "Browser.close", "", nil, nil)
	select {
	case <-b.exited:
	case <-ctx.Done():
		b.kill()
		<-b.exited
	}
	b.cdp.stop()
	for _, p := range b.pipes {
		_ = p.Close()
	}
}

// removeProfile removes the throwaway profile, retrying while its files are
// still locked by a browser process that is exiting.
func removeProfile(dir string) {
	deadline := time.Now().Add(profileRemoveWait)
	for {
		err := os.RemoveAll(dir)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			log.Printf("engram vault broker: could not remove a login profile directory %s: %v", dir, err)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// removeStaleProfiles removes the "login-*" profile directories that a
// broker killed during a login left in the vault directory: they can hold
// the session and the user name. A link with that name is removed as a link;
// what it points to is not touched. Other files are left alone.
func removeStaleProfiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "login-") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		switch {
		case fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			// A symbolic link, or on Windows a junction (reported as
			// irregular): Remove deletes the link itself.
			if err := os.Remove(p); err != nil {
				log.Printf("engram vault broker: could not remove a stale login link %s: %v", p, err)
			}
		case fi.IsDir():
			removeProfile(p)
		}
	}
}

// cdpMessage is one DevTools protocol message in either direction.
type cdpMessage struct {
	ID        int             `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Code int `json:"code"`
	} `json:"error,omitempty"`
}

// errProtocol is a command the browser answered with an error. Its text is
// not kept: it can quote the page.
var errProtocol = errors.New("the browser refused a DevTools command")

// cdpConn speaks the DevTools protocol over a pipe: JSON messages, each
// terminated by one NUL byte. One goroutine writes and one reads, so a
// browser that stops reading or answering blocks no caller past its context.
type cdpConn struct {
	out  chan []byte
	gone chan struct{} // closed when the browser's side of the pipe ends
	quit chan struct{} // closed by stop

	mu      sync.Mutex
	next    int
	pending map[int]chan cdpMessage
	stopped sync.Once
}

func newCDPConn(w io.Writer, r io.Reader) *cdpConn {
	c := &cdpConn{out: make(chan []byte), gone: make(chan struct{}), quit: make(chan struct{}), pending: map[int]chan cdpMessage{}}
	go c.writeLoop(w)
	go c.readLoop(r)
	return c
}

func (c *cdpConn) stop() { c.stopped.Do(func() { close(c.quit) }) }

func (c *cdpConn) writeLoop(w io.Writer) {
	for {
		select {
		case msg := <-c.out:
			_, err := w.Write(msg)
			clear(msg) // it may hold the password
			if err != nil {
				return
			}
		case <-c.gone:
			return
		case <-c.quit:
			return
		}
	}
}

func (c *cdpConn) readLoop(r io.Reader) {
	defer close(c.gone)
	rd := bufio.NewReaderSize(r, 64<<10)
	var msg []byte
	for {
		chunk, err := rd.ReadSlice(0)
		msg = append(msg, chunk...)
		if len(msg) > maxCDPMessage {
			return
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return
		}
		var m cdpMessage
		if json.Unmarshal(msg[:len(msg)-1], &m) == nil && m.ID != 0 {
			c.mu.Lock()
			ch := c.pending[m.ID]
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- m: // buffered for the one answer per id
				default: // a second answer to the same id is ignored
				}
			}
		}
		msg = msg[:0] // events are not used: the login polls
	}
}

// call sends one command and decodes its result into result, if not nil.
func (c *cdpConn) call(ctx context.Context, method, session string, params, result any) error {
	var raw json.RawMessage
	if params != nil {
		p, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = p
	}
	ch := make(chan cdpMessage, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	msg, err := json.Marshal(cdpMessage{ID: id, Method: method, Params: raw, SessionID: session})
	clear(raw)
	if err != nil {
		return err
	}
	msg = append(msg, 0)
	select {
	case c.out <- msg:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.gone:
		return errBrowserGone
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return errProtocol
		}
		if result != nil {
			if err := json.Unmarshal(m.Result, result); err != nil {
				return errProtocol
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.gone:
		return errBrowserGone
	}
}
