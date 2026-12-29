// Package version checks for newer engram releases on GitHub.
package version

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	repoOwner        = "Gentleman-Programming"
	repoName         = "engram"
	EnvNoUpdateCheck = "ENGRAM_NO_UPDATE_CHECK"

	// A result is reused for this long so local commands do not wait on GitHub
	// on every invocation, and a failed check is not retried on every run.
	updateCheckCacheTTL  = 24 * time.Hour
	updateCheckCacheFile = "update-check.json"
)

var (
	checkTimeout           = 2 * time.Second
	githubLatestReleaseURL = fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", repoOwner, repoName)
	httpClient             = http.DefaultClient
)

type CheckStatus string

const (
	StatusUpToDate        CheckStatus = "up_to_date"
	StatusUpdateAvailable CheckStatus = "update_available"
	StatusCheckFailed     CheckStatus = "check_failed"
)

type CheckResult struct {
	Status  CheckStatus
	Message string
}

// githubRelease is the subset of the GitHub releases API we care about.
type githubRelease struct {
	TagName string `json:"tag_name"`
}

// CheckLatest compares the running version against the latest GitHub release.
// It distinguishes between up-to-date, update available, and check failures.
// The result of a GitHub request is reused for updateCheckCacheTTL, so a local
// command only pays for the network once per window.
func CheckLatest(current string) CheckResult {
	if updateCheckDisabled() {
		return CheckResult{}
	}

	switch current {
	case "":
		return checkFailed("Could not check for updates: current version is unknown.")
	case "dev":
		return checkFailed("Could not check for updates: development builds do not map to a release version.")
	}

	running := normalizeVersion(current)
	if !isPlainRelease(running) {
		return checkFailed("Could not check for updates: current version does not map to a plain release version.")
	}

	if cached, ok := cachedCheckResult(current); ok {
		return cached
	}

	result := checkLatestRelease(running)
	rememberCheckResult(current, result)
	return result
}

// checkLatestRelease performs the GitHub request for a plain release version.
func checkLatestRelease(running string) CheckResult {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubLatestReleaseURL, nil)
	if err != nil {
		return checkFailed("Could not check for updates: could not create the GitHub request.")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token := githubToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return checkFailed("Could not check for updates: GitHub took too long to respond.")
		}
		return checkFailed(fmt.Sprintf("Could not check for updates: %v.", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return checkFailed(nonOKStatusMessage(resp.Status))
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return checkFailed("Could not check for updates: could not read the GitHub response.")
	}

	latest := normalizeVersion(release.TagName)

	if !isPlainRelease(latest) {
		return checkFailed("Could not check for updates: GitHub did not return a release version.")
	}

	if latest == running {
		return CheckResult{Status: StatusUpToDate}
	}

	if !isNewer(latest, running) {
		return CheckResult{Status: StatusUpToDate}
	}

	return CheckResult{
		Status: StatusUpdateAvailable,
		Message: fmt.Sprintf(
			"Update available: %s -> %s\nTo update:\n%s",
			running, latest, updateInstructions(),
		),
	}
}

func updateCheckDisabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(EnvNoUpdateCheck)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// cachedCheck is the on-disk record of one GitHub request.
type cachedCheck struct {
	Current   string      `json:"current"`
	CheckedAt time.Time   `json:"checked_at"`
	Status    CheckStatus `json:"status"`
	Message   string      `json:"message"`
}

// updateCheckCachePath returns the file recording the last GitHub result, or an
// empty string when the platform has no user cache directory.
func updateCheckCachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "engram", updateCheckCacheFile)
}

// cachedCheckResult reuses the last GitHub result while it still describes the
// running version. A remembered failure returns an empty result: it is neither
// retried nor printed again.
func cachedCheckResult(current string) (CheckResult, bool) {
	path := updateCheckCachePath()
	if path == "" {
		return CheckResult{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return CheckResult{}, false
	}
	var cached cachedCheck
	if err := json.Unmarshal(data, &cached); err != nil {
		return CheckResult{}, false
	}
	if cached.Current != current || cached.CheckedAt.IsZero() || time.Since(cached.CheckedAt) >= updateCheckCacheTTL {
		return CheckResult{}, false
	}

	switch cached.Status {
	case StatusUpToDate:
		return CheckResult{Status: StatusUpToDate}, true
	case StatusUpdateAvailable:
		return CheckResult{Status: StatusUpdateAvailable, Message: cached.Message}, true
	default:
		return CheckResult{}, true
	}
}

// rememberCheckResult records a fresh GitHub result. Writing is best effort: an
// unwritable cache only means the next run performs the request again.
func rememberCheckResult(current string, result CheckResult) {
	path := updateCheckCachePath()
	if path == "" {
		return
	}
	data, err := json.Marshal(cachedCheck{
		Current:   current,
		CheckedAt: time.Now().UTC(),
		Status:    result.Status,
		Message:   result.Message,
	})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}

// normalizeVersion strips a leading "v" prefix.
func normalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

// isPlainRelease accepts exactly three numeric components, without suffixes.
// Bound each component to int so the numeric comparison cannot overflow.
func isPlainRelease(v string) bool {
	segments := strings.Split(v, ".")
	if len(segments) != 3 {
		return false
	}
	for _, segment := range segments {
		if segment == "" || (len(segment) > 1 && segment[0] == '0') {
			return false
		}
		for _, c := range segment {
			if c < '0' || c > '9' {
				return false
			}
		}
		if _, err := strconv.Atoi(segment); err != nil {
			return false
		}
	}
	return true
}

// isNewer returns true if latest > current using simple semver comparison.
// Callers must validate both inputs with isPlainRelease first.
func isNewer(latest, current string) bool {
	latestParts := splitVersion(latest)
	currentParts := splitVersion(current)

	for i := 0; i < 3; i++ {
		if latestParts[i] > currentParts[i] {
			return true
		}
		if latestParts[i] < currentParts[i] {
			return false
		}
	}
	return false
}

// splitVersion splits "1.8.1" into [1, 8, 1]. Returns [0,0,0] on parse failure.
func splitVersion(v string) [3]int {
	var parts [3]int
	segments := strings.SplitN(v, ".", 3)
	for i, s := range segments {
		if i >= 3 {
			break
		}
		for _, c := range s {
			if c >= '0' && c <= '9' {
				parts[i] = parts[i]*10 + int(c-'0')
			} else {
				break
			}
		}
	}
	return parts
}

// updateInstructions returns platform-appropriate update commands.
func updateInstructions() string {
	switch runtime.GOOS {
	case "darwin":
		return "  brew update && brew upgrade engram"
	case "linux":
		return "  brew update && brew upgrade engram\n  or: go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest"
	default:
		return "  go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest\n  or: https://github.com/Gentleman-Programming/engram/releases/latest"
	}
}

func githubToken() string {
	if token := strings.TrimSpace(os.Getenv("GH_TOKEN")); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
}

func nonOKStatusMessage(status string) string {
	msg := fmt.Sprintf("Could not check for updates: GitHub API returned %s.", status)
	if strings.HasPrefix(status, "401") || strings.HasPrefix(status, "403") {
		msg += " Set GH_TOKEN or GITHUB_TOKEN to reduce rate limits."
	}
	return msg
}

func checkFailed(message string) CheckResult {
	return CheckResult{Status: StatusCheckFailed, Message: message}
}
