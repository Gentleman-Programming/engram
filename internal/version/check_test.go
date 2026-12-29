package version

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNormalizeVersion(t *testing.T) {
	tests := []struct{ in, want string }{
		{"v1.8.1", "1.8.1"},
		{"1.8.1", "1.8.1"},
		{" v2.0.0 ", "2.0.0"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := normalizeVersion(tt.in); got != tt.want {
			t.Errorf("normalizeVersion(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestUpdateCheckDisabled(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "unset", value: "", want: false},
		{name: "one", value: "1", want: true},
		{name: "true", value: "true", want: true},
		{name: "yes", value: "yes", want: true},
		{name: "on", value: "on", want: true},
		{name: "case and whitespace", value: " TRUE ", want: true},
		{name: "other value", value: "0", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvNoUpdateCheck, tt.value)
			if got := updateCheckDisabled(); got != tt.want {
				t.Fatalf("updateCheckDisabled() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestSplitVersion(t *testing.T) {
	tests := []struct {
		in   string
		want [3]int
	}{
		{"1.8.1", [3]int{1, 8, 1}},
		{"2.0.0", [3]int{2, 0, 0}},
		{"1.0", [3]int{1, 0, 0}},
		{"", [3]int{0, 0, 0}},
		{"1.8.1-beta", [3]int{1, 8, 1}},
	}
	for _, tt := range tests {
		if got := splitVersion(tt.in); got != tt.want {
			t.Errorf("splitVersion(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestIsNewer(t *testing.T) {
	tests := []struct {
		latest, current string
		want            bool
	}{
		{"1.8.1", "1.8.0", true},
		{"2.0.0", "1.9.9", true},
		{"1.8.1", "1.8.1", false},
		{"1.7.0", "1.8.1", false},
		{"1.8.2", "1.8.1", true},
	}
	for _, tt := range tests {
		if got := isNewer(tt.latest, tt.current); got != tt.want {
			t.Errorf("isNewer(%q, %q) = %v, want %v", tt.latest, tt.current, got, tt.want)
		}
	}
}

func TestCheckLatestRejectsNonReleaseVersions(t *testing.T) {
	t.Setenv(EnvNoUpdateCheck, "")
	for _, current := range []string{
		"3.0.0-20261023222254-ac07f6f1650b",
		"3.5.5-0.20261023222254-ac07f6f1650b",
		"main", "1.2", "1.2.3-beta", "1.2.3+build", "1.2.3.4",
		"01.2.3", "1..3", "-1.2.3", "999999999999999999999999999999.2.3",
	} {
		t.Run(current, func(t *testing.T) {
			calls := 0
			oldClient := httpClient
			httpClient = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, fmt.Errorf("unexpected request")
			})}
			t.Cleanup(func() { httpClient = oldClient })
			result := CheckLatest(current)
			want := checkFailed("Could not check for updates: current version does not map to a plain release version.")
			if result != want || calls != 0 {
				t.Fatalf("CheckLatest(%q) = %+v, HTTP calls = %d; want %+v, 0 calls", current, result, calls, want)
			}
		})
	}
}

func TestCheckLatestReleaseValidation(t *testing.T) {
	t.Setenv(EnvNoUpdateCheck, "")
	for _, tt := range []struct {
		current, latest string
		want            CheckResult
	}{
		{"v3.5.4", "v3.5.4", CheckResult{Status: StatusUpToDate}},
		{"3.5.5", "v3.5.4", CheckResult{Status: StatusUpToDate}},
		{"0.0.0", "v0.0.1", CheckResult{Status: StatusUpdateAvailable, Message: fmt.Sprintf("Update available: 0.0.0 -> 0.0.1\nTo update:\n%s", updateInstructions())}},
		{"3.5.4", "main", checkFailed("Could not check for updates: GitHub did not return a release version.")},
		{"3.5.4", "v4.0.0-beta", checkFailed("Could not check for updates: GitHub did not return a release version.")},
		{"3.5.4", "v4.0", checkFailed("Could not check for updates: GitHub did not return a release version.")},
	} {
		t.Run(tt.current+"/"+tt.latest, func(t *testing.T) {
			withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"tag_name":%q}`, tt.latest)
			}))
			if got := CheckLatest(tt.current); got != tt.want {
				t.Fatalf("CheckLatest(%q) = %+v, want %+v", tt.current, got, tt.want)
			}
		})
	}
}

func TestCheckLatest(t *testing.T) {
	t.Run("opt out skips the HTTP transport for a released version", func(t *testing.T) {
		t.Setenv("ENGRAM_NO_UPDATE_CHECK", "1")

		calls := 0
		oldClient := httpClient
		httpClient = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return nil, fmt.Errorf("update check transport should not run")
		})}
		t.Cleanup(func() { httpClient = oldClient })

		result := CheckLatest("1.10.7")
		if calls != 0 {
			t.Fatalf("HTTP transport calls = %d, want 0", calls)
		}
		if result != (CheckResult{}) {
			t.Fatalf("result = %+v, want empty result", result)
		}
	})

	t.Run("dev and empty versions fail honestly", func(t *testing.T) {
		result := CheckLatest("dev")
		if result.Status != StatusCheckFailed {
			t.Fatalf("status = %q, want %q", result.Status, StatusCheckFailed)
		}
		if !strings.Contains(result.Message, "do not map to a release version") {
			t.Fatalf("message = %q", result.Message)
		}

		result = CheckLatest("")
		if result.Status != StatusCheckFailed {
			t.Fatalf("status = %q, want %q", result.Status, StatusCheckFailed)
		}
		if !strings.Contains(result.Message, "current version is unknown") {
			t.Fatalf("message = %q", result.Message)
		}
	})

	t.Run("update available", func(t *testing.T) {
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.8"}`))
		}))

		result := CheckLatest("1.10.7")
		if result.Status != StatusUpdateAvailable {
			t.Fatalf("status = %q, want %q", result.Status, StatusUpdateAvailable)
		}
		if !strings.Contains(result.Message, "Update available: 1.10.7 -> 1.10.8") || !strings.Contains(result.Message, "To update:") {
			t.Fatalf("message = %q", result.Message)
		}
	})

	t.Run("up to date", func(t *testing.T) {
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))

		result := CheckLatest("1.10.7")
		if result.Status != StatusUpToDate {
			t.Fatalf("status = %q, want %q", result.Status, StatusUpToDate)
		}
		if result.Message != "" {
			t.Fatalf("message = %q, want empty", result.Message)
		}
	})

	t.Run("non-200 becomes check failed", func(t *testing.T) {
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "rate limited", http.StatusForbidden)
		}))

		result := CheckLatest("1.10.7")
		if result.Status != StatusCheckFailed {
			t.Fatalf("status = %q, want %q", result.Status, StatusCheckFailed)
		}
		if !strings.Contains(result.Message, "403 Forbidden") || !strings.Contains(result.Message, "GH_TOKEN") {
			t.Fatalf("message = %q", result.Message)
		}
	})

	t.Run("decode error becomes check failed", func(t *testing.T) {
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":`))
		}))

		result := CheckLatest("1.10.7")
		if result.Status != StatusCheckFailed {
			t.Fatalf("status = %q, want %q", result.Status, StatusCheckFailed)
		}
		if !strings.Contains(result.Message, "could not read the GitHub response") {
			t.Fatalf("message = %q", result.Message)
		}
	})

	t.Run("missing tag becomes check failed", func(t *testing.T) {
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":""}`))
		}))

		result := CheckLatest("1.10.7")
		if result.Status != StatusCheckFailed {
			t.Fatalf("status = %q, want %q", result.Status, StatusCheckFailed)
		}
		if !strings.Contains(result.Message, "did not return a release version") {
			t.Fatalf("message = %q", result.Message)
		}
	})

	t.Run("timeout becomes check failed", func(t *testing.T) {
		withCheckTimeout(t, 20*time.Millisecond)
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.8"}`))
		}))

		result := CheckLatest("1.10.7")
		if result.Status != StatusCheckFailed {
			t.Fatalf("status = %q, want %q", result.Status, StatusCheckFailed)
		}
		if !strings.Contains(result.Message, "took too long to respond") {
			t.Fatalf("message = %q", result.Message)
		}
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCheckLatestUsesGitHubToken(t *testing.T) {
	t.Run("prefers GH_TOKEN", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "gh-token")
		t.Setenv("GITHUB_TOKEN", "github-token")

		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer gh-token" {
				t.Fatalf("authorization = %q", got)
			}
			if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
				t.Fatalf("accept = %q", got)
			}
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))

		_ = CheckLatest("1.10.7")
	})

	t.Run("falls back to GITHUB_TOKEN", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "github-token")

		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer github-token" {
				t.Fatalf("authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))

		_ = CheckLatest("1.10.7")
	})

	t.Run("omits authorization header without token", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "")
		t.Setenv("GITHUB_TOKEN", "")

		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "" {
				t.Fatalf("authorization = %q, want empty", got)
			}
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))

		_ = CheckLatest("1.10.7")
	})
}

func TestUpdateInstructions(t *testing.T) {
	msg := updateInstructions()
	if msg == "" {
		t.Fatal("expected non-empty update instructions")
	}
	want := "  go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest\n  or: https://github.com/Gentleman-Programming/engram/releases/latest"
	switch runtime.GOOS {
	case "darwin":
		want = "  brew update && brew upgrade engram"
	case "linux":
		want = "  brew update && brew upgrade engram\n  or: go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest"
	}
	if msg != want {
		t.Fatalf("update instructions on %s = %q, want %q", runtime.GOOS, msg, want)
	}
}

// withCheckServer points the GitHub endpoint at a test server and returns the
// update-check cache file of an isolated cache directory, so no test reads or
// writes the cache of the machine running it.
func withCheckServer(t *testing.T, handler http.Handler) string {
	t.Helper()

	srv := httptest.NewServer(handler)
	oldURL := githubLatestReleaseURL
	githubLatestReleaseURL = srv.URL
	t.Cleanup(func() {
		githubLatestReleaseURL = oldURL
		srv.Close()
	})

	return isolateUpdateCheckCache(t)
}

// isolateUpdateCheckCache redirects the platform cache directory into a temp
// dir and returns the update-check cache file inside it.
func isolateUpdateCheckCache(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	// XDG_CACHE_HOME covers Linux, HOME covers darwin, LocalAppData covers Windows.
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("LocalAppData", dir)
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("user cache dir: %v", err)
	}
	return filepath.Join(cacheDir, "engram", "update-check.json")
}

// TestCheckLatestReusesCachedResult covers #2503: a local command must not wait
// on GitHub on every invocation, and a failed check must not print on every run.
func TestCheckLatestReusesCachedResult(t *testing.T) {
	t.Run("a second run does not contact GitHub", func(t *testing.T) {
		t.Setenv(EnvNoUpdateCheck, "")
		calls := 0
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))

		first := CheckLatest("1.10.7")
		second := CheckLatest("1.10.7")

		if calls != 1 {
			t.Fatalf("GitHub requests for two runs = %d, want 1", calls)
		}
		want := CheckResult{Status: StatusUpToDate}
		if first != want || second != want {
			t.Fatalf("results = %+v and %+v, want both %+v", first, second, want)
		}
	})

	t.Run("an available update is still reported from the cache", func(t *testing.T) {
		t.Setenv(EnvNoUpdateCheck, "")
		calls := 0
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.8"}`))
		}))

		first := CheckLatest("1.10.7")
		second := CheckLatest("1.10.7")

		if calls != 1 {
			t.Fatalf("GitHub requests for two runs = %d, want 1", calls)
		}
		if first.Status != StatusUpdateAvailable || !strings.Contains(first.Message, "Update available: 1.10.7 -> 1.10.8") {
			t.Fatalf("first result = %+v, want an available update notice", first)
		}
		if second != first {
			t.Fatalf("second result = %+v, want the cached %+v", second, first)
		}
	})

	t.Run("a remembered failure is not retried and stays quiet", func(t *testing.T) {
		t.Setenv(EnvNoUpdateCheck, "")
		calls := 0
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			http.Error(w, "rate limited", http.StatusForbidden)
		}))

		first := CheckLatest("1.10.7")
		if first.Status != StatusCheckFailed || !strings.Contains(first.Message, "403") {
			t.Fatalf("first result = %+v, want a check failure", first)
		}

		second := CheckLatest("1.10.7")
		if calls != 1 {
			t.Fatalf("GitHub requests for two runs = %d, want 1 (a remembered failure must not be retried)", calls)
		}
		if second != (CheckResult{}) {
			t.Fatalf("second result = %+v, want an empty result so nothing is printed", second)
		}
	})

	t.Run("an expired entry performs a new check", func(t *testing.T) {
		t.Setenv(EnvNoUpdateCheck, "")
		calls := 0
		cacheFile := withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))
		writeCacheFile(t, cacheFile, fmt.Sprintf(
			`{"current":"1.10.7","checked_at":%q,"status":"update_available","message":"Update available: cached"}`,
			time.Now().Add(-25*time.Hour).UTC().Format(time.RFC3339Nano),
		))

		result := CheckLatest("1.10.7")

		if calls != 1 {
			t.Fatalf("GitHub requests = %d, want 1 after the cached entry expired", calls)
		}
		if result != (CheckResult{Status: StatusUpToDate}) {
			t.Fatalf("result = %+v, want the fresh %+v", result, CheckResult{Status: StatusUpToDate})
		}
	})

	t.Run("an unreadable cache performs a new check", func(t *testing.T) {
		t.Setenv(EnvNoUpdateCheck, "")
		calls := 0
		cacheFile := withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))
		writeCacheFile(t, cacheFile, "not json")

		if result := CheckLatest("1.10.7"); result != (CheckResult{Status: StatusUpToDate}) {
			t.Fatalf("result = %+v, want the fresh %+v", result, CheckResult{Status: StatusUpToDate})
		}
		if calls != 1 {
			t.Fatalf("GitHub requests = %d, want 1 for an unreadable cache", calls)
		}
	})

	t.Run("a different running version performs a new check", func(t *testing.T) {
		t.Setenv(EnvNoUpdateCheck, "")
		calls := 0
		withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			_, _ = w.Write([]byte(`{"tag_name":"v1.10.7"}`))
		}))

		_ = CheckLatest("1.10.7")
		_ = CheckLatest("1.10.6")

		if calls != 2 {
			t.Fatalf("GitHub requests = %d, want 2 for two running versions", calls)
		}
	})

	t.Run("the opt out writes no cache", func(t *testing.T) {
		cacheFile := withCheckServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("update check transport should not run")
		}))
		t.Setenv(EnvNoUpdateCheck, "1")

		if result := CheckLatest("1.10.7"); result != (CheckResult{}) {
			t.Fatalf("result = %+v, want an empty result", result)
		}
		if _, err := os.Stat(cacheFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cache file stat error = %v, want os.ErrNotExist", err)
		}
	})
}

func writeCacheFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create cache dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write cache file: %v", err)
	}
}

func withCheckTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()

	oldTimeout := checkTimeout
	checkTimeout = timeout
	t.Cleanup(func() { checkTimeout = oldTimeout })
}

func TestNonOKStatusMessage(t *testing.T) {
	if got := nonOKStatusMessage(fmt.Sprintf("%d %s", http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized))); !strings.Contains(got, "GH_TOKEN") {
		t.Fatalf("message = %q", got)
	}
}
