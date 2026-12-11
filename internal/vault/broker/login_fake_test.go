package broker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The login tests replace the browser with this test binary. When the
// environment says so, init turns the process into a fake browser before the
// test framework parses its flags: it records its argument vector, opens the
// DevTools pipe the way Chromium does (fd 3 and 4, or the handles named by
// --remote-debugging-io-pipes on Windows), writes a file into its profile
// directory, and answers the protocol according to a scenario:
//
//	ok                a login page, a form, a session after submitting
//	hang              reads everything and never answers
//	exit              exits at once
//	other-origin      the login page is on another origin
//	no-form           no login form
//	form-origin       the form posts to another origin
//	still-password    after submitting, a new page with a password field
//	left-origin       after submitting, a page on another origin
//	cookie-password   the session cookie holds the password
//	storage-password  a localStorage value holds the password
//	storage-left      the storage read finds the page on another origin
//	leak              the password, encoded as fakeLeakEnv says, in a
//	                  cookie or a localStorage name or value
const (
	// fakeLeakEnv is "<place>:<encoding>" for the leak scenario: place is
	// cookie-value, cookie-name, storage-value or storage-name; encoding is
	// one of fakeEncode's.
	fakeLeakEnv          = "ENGRAM_BROKER_TEST_FAKE_BROWSER_LEAK"
	fakeBrowserEnv       = "ENGRAM_BROKER_TEST_FAKE_BROWSER"
	fakeBrowserRecordEnv = "ENGRAM_BROKER_TEST_FAKE_BROWSER_RECORD"
	fakeOrigin           = "https://app.example.test"
)

func init() {
	scenario := os.Getenv(fakeBrowserEnv)
	if scenario == "" {
		return
	}
	record := os.Getenv(fakeBrowserRecordEnv)
	raw, _ := json.Marshal(os.Args[1:])
	_ = os.WriteFile(record+".args", raw, 0o600)
	for _, a := range os.Args[1:] {
		if dir, ok := strings.CutPrefix(a, "--user-data-dir="); ok {
			_ = os.WriteFile(filepath.Join(dir, "Local State"), []byte("{}"), 0o600)
		}
	}
	if scenario == "exit" {
		os.Exit(3)
	}
	in, out := fakeBrowserPipes()
	if in == nil || out == nil {
		os.Exit(4)
	}
	runFakeBrowser(scenario, record, in, out)
	os.Exit(0)
}

// fakeBrowserPipes opens the browser's ends of the DevTools pipe.
func fakeBrowserPipes() (io.Reader, io.Writer) {
	if runtime.GOOS != "windows" {
		return os.NewFile(3, "devtools-in"), os.NewFile(4, "devtools-out")
	}
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--remote-debugging-io-pipes="); ok {
			r, w, _ := strings.Cut(v, ",")
			rh, err1 := strconv.ParseUint(r, 10, 64)
			wh, err2 := strconv.ParseUint(w, 10, 64)
			if err1 != nil || err2 != nil {
				return nil, nil
			}
			return os.NewFile(uintptr(rh), "devtools-in"), os.NewFile(uintptr(wh), "devtools-out")
		}
	}
	return nil, nil
}

func runFakeBrowser(scenario, record string, in io.Reader, out io.Writer) {
	rd := bufio.NewReader(in)
	var typed []string
	submitted := false
	password := ""
	reply := func(id int, session string, result any) {
		res, _ := json.Marshal(result)
		msg, _ := json.Marshal(map[string]any{"id": id, "sessionId": session, "result": json.RawMessage(res)})
		_, _ = out.Write(append(msg, 0))
	}
	value := func(v any) map[string]any {
		return map[string]any{"result": map[string]any{"type": "object", "value": v}}
	}
	for {
		line, err := rd.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID        int    `json:"id"`
			Method    string `json:"method"`
			SessionID string `json:"sessionId"`
			Params    struct {
				Text       string `json:"text"`
				URL        string `json:"url"`
				Expression string `json:"expression"`
			} `json:"params"`
		}
		if json.Unmarshal(bytes.TrimSuffix(line, []byte{0}), &m) != nil {
			return
		}
		if scenario == "hang" {
			continue
		}
		switch m.Method {
		case "Browser.close":
			reply(m.ID, "", map[string]any{})
			return
		case "Target.createTarget":
			reply(m.ID, "", map[string]any{"targetId": "T1"})
		case "Target.attachToTarget":
			reply(m.ID, "", map[string]any{"sessionId": "S1"})
		case "Page.navigate":
			_ = os.WriteFile(record+".url", []byte(m.Params.URL), 0o600)
			reply(m.ID, m.SessionID, map[string]any{"frameId": "F1", "loaderId": "L1"})
		case "Page.createIsolatedWorld":
			reply(m.ID, m.SessionID, map[string]any{"executionContextId": 7})
		case "Input.insertText":
			typed = append(typed, m.Params.Text)
			password = m.Params.Text
			raw, _ := json.Marshal(typed)
			_ = os.WriteFile(record+".typed", raw, 0o600)
			reply(m.ID, m.SessionID, map[string]any{})
		case "Network.getCookies":
			cookies := []map[string]any{
				{"name": "sid", "value": "session-1", "domain": "app.example.test", "path": "/", "expires": -1, "size": 13, "httpOnly": true, "secure": true, "session": true, "sameSite": "Lax"},
				{"name": "pref", "value": "dark", "domain": ".example.test", "path": "/", "expires": 1893456000.5, "size": 8, "httpOnly": false, "secure": true, "session": false},
				{"name": "foreign", "value": "x", "domain": "other.example.test", "path": "/", "expires": -1, "size": 8, "httpOnly": false, "secure": true, "session": true},
			}
			if scenario == "cookie-password" {
				cookies[1]["value"] = "remember=" + password
			}
			if place, enc, _ := strings.Cut(os.Getenv(fakeLeakEnv), ":"); scenario == "leak" && strings.HasPrefix(place, "cookie-") {
				cookies[1][strings.TrimPrefix(place, "cookie-")] = "r=" + fakeEncode(enc, password)
			}
			reply(m.ID, m.SessionID, map[string]any{"cookies": cookies})
		case "Runtime.evaluate":
			expr := m.Params.Expression
			switch {
			case strings.HasPrefix(expr, tagProbe):
				origin, password := fakeOrigin, true
				if scenario == "other-origin" {
					origin = "https://idp.example.test"
				}
				doc := "1"
				if submitted {
					doc = "2"
					password = scenario == "still-password"
					if scenario == "left-origin" {
						origin = "https://idp.example.test"
					}
				}
				reply(m.ID, m.SessionID, value([]any{"complete", origin, origin + "/home", doc, password}))
			case strings.HasPrefix(expr, tagFindForm):
				code := "ok"
				switch scenario {
				case "no-form":
					code = "noform"
				case "form-origin":
					code = "formorigin"
				}
				reply(m.ID, m.SessionID, value(code))
			case strings.HasPrefix(expr, tagField):
				reply(m.ID, m.SessionID, map[string]any{"result": map[string]any{"type": "object", "subtype": "node", "objectId": "E1"}})
			case strings.HasPrefix(expr, tagCheck):
				reply(m.ID, m.SessionID, value("ok"))
			case strings.HasPrefix(expr, tagSubmit):
				submitted = true
				reply(m.ID, m.SessionID, value("ok"))
			case strings.HasPrefix(expr, tagStorage):
				items := [][]string{{"app-token", "tok-1"}}
				if scenario == "storage-password" {
					items = append(items, []string{"saved", "{\"p\":\"" + password + "\"}"})
				}
				if place, enc, _ := strings.Cut(os.Getenv(fakeLeakEnv), ":"); scenario == "leak" && strings.HasPrefix(place, "storage-") {
					item := []string{"k", "v"}
					item[map[string]int{"storage-name": 0, "storage-value": 1}[place]] = "s=" + fakeEncode(enc, password)
					items = append(items, item)
				}
				origin := fakeOrigin
				if scenario == "storage-left" {
					origin = "https://idp.example.test"
				}
				reply(m.ID, m.SessionID, value([]any{origin, items}))
			default:
				msg, _ := json.Marshal(map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "unknown script"}})
				_, _ = out.Write(append(msg, 0))
			}
		default:
			reply(m.ID, m.SessionID, map[string]any{})
		}
	}
}

// browserRun is what a test learns about the browsers it started, fake or
// real.
type browserRun struct {
	record string
	mu     sync.Mutex
	pids   []int
	dirs   []string
	start  chan struct{}
}

// fakeBrowser makes the broker start the fake browser with the scenario.
func fakeBrowser(t *testing.T, scenario string) *browserRun {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	run := &browserRun{record: filepath.Join(shortTempDir(t), "browser"), start: make(chan struct{}, 16)}
	oldPath, oldHook := browserPath, onBrowserStart
	browserPath = func() (string, bool) { return self, true }
	onBrowserStart = func(pid int, profile string) {
		run.mu.Lock()
		run.pids = append(run.pids, pid)
		run.dirs = append(run.dirs, profile)
		run.mu.Unlock()
		run.start <- struct{}{}
	}
	t.Cleanup(func() { browserPath, onBrowserStart = oldPath, oldHook })
	t.Setenv(fakeBrowserEnv, scenario)
	t.Setenv(fakeBrowserRecordEnv, run.record)
	setDuration(t, &browserCloseWait, 500*time.Millisecond)
	return run
}

func (r *browserRun) args(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(r.record + ".args")
	if err != nil {
		t.Fatalf("the fake browser did not run: %v", err)
	}
	var args []string
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatalf("parse recorded args: %v", err)
	}
	return args
}

func (r *browserRun) typed(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(r.record + ".typed")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read typed text: %v", err)
	}
	var typed []string
	_ = json.Unmarshal(raw, &typed)
	return typed
}

func (r *browserRun) assertNotStarted(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(r.record + ".args"); !os.IsNotExist(err) {
		t.Fatalf("the browser was started (stat err = %v)", err)
	}
}

// assertCleanedUp checks that every browser the test started has exited and
// its profile directory is gone, and that no profile is left in the vault
// directory.
func (r *browserRun) assertCleanedUp(t *testing.T, vaultDir string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pid := range r.pids {
		if processAlive(pid) {
			t.Errorf("browser process %d is still running", pid)
		}
	}
	for _, d := range r.dirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("profile directory %s is still there (stat err = %v)", d, err)
		}
	}
	left, _ := filepath.Glob(filepath.Join(vaultDir, "login-*"))
	if len(left) > 0 {
		t.Errorf("profile directories left in the vault directory: %v", left)
	}
}

// fakeEncode encodes s the way a page script might before storing it.
func fakeEncode(encoding, s string) string {
	switch encoding {
	case "encodeURIComponent":
		return jsEncodeURIComponent(s, "%%%02X")
	case "encodeURIComponent-lower":
		return jsEncodeURIComponent(s, "%%%02x")
	case "double":
		return jsEncodeURIComponent(jsEncodeURIComponent(s, "%%%02X"), "%%%02X")
	case "escape":
		var b strings.Builder
		for _, r := range s {
			switch {
			case r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@*_+-./", r)):
				b.WriteRune(r)
			case r < 0x100:
				fmt.Fprintf(&b, "%%%02X", r)
			default:
				fmt.Fprintf(&b, "%%u%04X", r)
			}
		}
		return b.String()
	case "form":
		return url.QueryEscape(s)
	default:
		return s
	}
}

// jsEncodeURIComponent is JavaScript's encodeURIComponent with the given
// format for each byte.
func jsEncodeURIComponent(s, format string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, format, c)
		}
	}
	return b.String()
}
