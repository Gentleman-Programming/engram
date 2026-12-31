package main

import (
	"strconv"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func countTableRows(t *testing.T, cfg store.Config, table string) int {
	t.Helper()
	var n int
	if err := openTestDB(t, cfg).QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestConflictsScanNumericFlagsValidation covers S2, S4, S5, S6 for every
// numeric flag of `engram conflicts scan`.
func TestConflictsScanNumericFlagsValidation(t *testing.T) {
	tests := []struct {
		name       string
		flags      []string
		wantStderr string
	}{
		// S2/S4: previously silent malformed/missing values.
		{name: "max-insert missing value", flags: []string{"--max-insert"}, wantStderr: "error: --max-insert requires a value\n"},
		{name: "max-insert malformed", flags: []string{"--max-insert", "abc"}, wantStderr: "error: --max-insert must be a non-negative integer\n"},
		{name: "max-insert negative", flags: []string{"--max-insert", "-1"}, wantStderr: "error: --max-insert must be a non-negative integer\n"},
		{name: "concurrency missing value", flags: []string{"--concurrency"}, wantStderr: "error: --concurrency requires a value\n"},
		{name: "concurrency malformed", flags: []string{"--concurrency", "abc"}, wantStderr: "error: --concurrency must be between 1 and 20; got abc\n"},
		{name: "timeout-per-call missing value", flags: []string{"--timeout-per-call"}, wantStderr: "error: --timeout-per-call requires a value\n"},
		{name: "timeout-per-call malformed", flags: []string{"--timeout-per-call", "abc"}, wantStderr: "error: --timeout-per-call must be a non-negative integer\n"},
		{name: "timeout-per-call negative", flags: []string{"--timeout-per-call", "-1"}, wantStderr: "error: --timeout-per-call must be a non-negative integer\n"},
		{name: "max-semantic missing value", flags: []string{"--max-semantic"}, wantStderr: "error: --max-semantic requires a value\n"},
		{name: "max-semantic malformed", flags: []string{"--max-semantic", "abc"}, wantStderr: "error: --max-semantic must be a non-negative integer\n"},
		{name: "max-semantic negative", flags: []string{"--max-semantic", "-1"}, wantStderr: "error: --max-semantic must be a non-negative integer\n"},
		// S5: existing range/shape validation stays authoritative.
		{name: "concurrency out of range low", flags: []string{"--concurrency", "0"}, wantStderr: "error: --concurrency must be between 1 and 20; got 0\n"},
		{name: "concurrency out of range high", flags: []string{"--concurrency", "21"}, wantStderr: "error: --concurrency must be between 1 and 20; got 21\n"},
		{name: "limit missing value", flags: []string{"--limit"}, wantStderr: "error: --limit requires a value\n"},
		{name: "limit non-integer", flags: []string{"--limit", "abc"}, wantStderr: "error: --limit must be between 1 and 100\n"},
		{name: "limit out of range", flags: []string{"--limit", "0"}, wantStderr: "error: --limit must be between 1 and 100\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			mustSeedObservation(t, cfg, "numeric-flags", "numeric-flags", "bugfix", "Auth token missing", "Auth token is missing from requests", "project")
			mustSeedObservation(t, cfg, "numeric-flags", "numeric-flags", "bugfix", "Auth token duplicate", "Auth token appears twice in header", "project")

			args := append([]string{"engram", "conflicts", "scan", "--project", "numeric-flags", "--apply"}, tt.flags...)
			withArgs(t, args...)
			stubExitWithPanic(t)

			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdConflicts(cfg) })
			if recovered != exitCode(1) {
				t.Fatalf("exit = %v, want exitCode(1); stderr=%q stdout=%q", recovered, stderr, stdout)
			}
			if stderr != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr, tt.wantStderr)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			if got := countTableRows(t, cfg, "memory_relations"); got != 0 {
				t.Fatalf("rejected invocation wrote %d relation(s), want 0", got)
			}
			if got := countTableRows(t, cfg, "observations"); got != 2 {
				t.Fatalf("rejected invocation changed observation count to %d, want 2", got)
			}
		})
	}
}

// TestSearchNumericFlagValidation covers S3, S4, S6 for `engram search --limit`.
func TestSearchNumericFlagValidation(t *testing.T) {
	tests := []struct {
		name       string
		flags      []string
		wantStderr string
	}{
		{name: "limit missing value", flags: []string{"--limit"}, wantStderr: "error: --limit requires a value\n"},
		{name: "limit malformed", flags: []string{"--limit", "abc"}, wantStderr: "error: --limit must be a non-negative integer\n"},
		{name: "limit negative", flags: []string{"--limit", "-1"}, wantStderr: "error: --limit must be a non-negative integer\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			mustSeedObservation(t, cfg, "search-numeric", "search-numeric", "note", "shared search result", "shared search content", "project")

			args := append([]string{"engram", "search", "shared", "--project", "search-numeric"}, tt.flags...)
			withArgs(t, args...)
			stubExitWithPanic(t)

			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
			if recovered != exitCode(1) {
				t.Fatalf("exit = %v, want exitCode(1); stderr=%q stdout=%q", recovered, stderr, stdout)
			}
			if stderr != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr, tt.wantStderr)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			if got := countTableRows(t, cfg, "observations"); got != 1 {
				t.Fatalf("rejected invocation changed observation count to %d, want 1", got)
			}
		})
	}
}

// TestTimelineNumericFlagValidation covers S3, S4, S6 for `engram timeline
// --before` and `--after`.
func TestTimelineNumericFlagValidation(t *testing.T) {
	tests := []struct {
		name       string
		flags      []string
		wantStderr string
	}{
		{name: "before missing value", flags: []string{"--before"}, wantStderr: "error: --before requires a value\n"},
		{name: "before malformed", flags: []string{"--before", "abc"}, wantStderr: "error: --before must be a non-negative integer\n"},
		{name: "before negative", flags: []string{"--before", "-1"}, wantStderr: "error: --before must be a non-negative integer\n"},
		{name: "after missing value", flags: []string{"--after"}, wantStderr: "error: --after requires a value\n"},
		{name: "after malformed", flags: []string{"--after", "abc"}, wantStderr: "error: --after must be a non-negative integer\n"},
		{name: "after negative", flags: []string{"--after", "-1"}, wantStderr: "error: --after must be a non-negative integer\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			focusID := mustSeedObservation(t, cfg, "timeline-numeric", "timeline-numeric", "note", "focus", "focus content", "project")

			args := append([]string{"engram", "timeline", strconv.FormatInt(focusID, 10), "--project", "timeline-numeric"}, tt.flags...)
			withArgs(t, args...)
			stubExitWithPanic(t)

			stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdTimeline(cfg) })
			if recovered != exitCode(1) {
				t.Fatalf("exit = %v, want exitCode(1); stderr=%q stdout=%q", recovered, stderr, stdout)
			}
			if stderr != tt.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr, tt.wantStderr)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			if got := countTableRows(t, cfg, "observations"); got != 1 {
				t.Fatalf("rejected invocation changed observation count to %d, want 1", got)
			}
		})
	}
}
