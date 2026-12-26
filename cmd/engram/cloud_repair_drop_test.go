package main

import (
	"strings"
	"testing"
)

// Validation tests for `engram cloud repair drop-unenrolled-mutations`.
// The command mutates sync state, so unknown or ambiguous arguments must be
// rejected before any store is opened (CodeRabbit major on the first pass:
// `--project=x --apply` silently applied unfiltered).

func TestCmdCloudRepairDropUnenrolledRejectsUnknownArguments(t *testing.T) {
	stubExitWithPanic(t)
	testCfg := testConfig(t)

	withArgs(t, []string{"engram", "cloud", "repair", "drop-unenrolled-mutations", "--project=legacy-one", "--apply", "--verbose"}...)
	stdout, stderr := captureOutput(t, func() {
		func() {
			defer func() {
				if r := recover(); r != nil {
					_ = r
				}
			}()
			cmdCloudRepairDropUnenrolled(testCfg, []string{"--project=legacy-one", "--apply", "--verbose"})
		}()
	})

	if !strings.Contains(stderr, "unknown argument") || !strings.Contains(stderr, "--verbose") {
		t.Fatalf("unknown argument not rejected: stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestCmdCloudRepairDropUnenrolledAcceptsEqualsProjectForm(t *testing.T) {
	testCfg := testConfig(t)

	withArgs(t, []string{"engram", "cloud", "repair", "drop-unenrolled-mutations", "--project=legacy-one", "--dry-run"}...)
	stdout, stderr := captureOutput(t, func() {
		cmdCloudRepairDropUnenrolled(testCfg, []string{"--project=legacy-one", "--dry-run"})
	})

	if stderr != "" {
		t.Fatalf("equals-form project rejected: stderr=%q", stderr)
	}
	if !strings.Contains(stdout, `"actions"`) {
		t.Fatalf("expected report JSON on stdout, got %q", stdout)
	}
	if !strings.Contains(stdout, `"applied": false`) {
		t.Fatalf("dry-run must not apply, got %q", stdout)
	}
}

func TestCmdCloudRepairDropUnenrolledRejectsDuplicateAndMissingModes(t *testing.T) {
	stubExitWithPanic(t)
	testCfg := testConfig(t)

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "duplicate modes", args: []string{"--dry-run", "--apply"}, wantErr: "duplicate mode"},
		{name: "missing mode", args: []string{}, wantErr: "exactly one of --dry-run or --apply"},
		{name: "project without value", args: []string{"--project"}, wantErr: "--project requires a value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withArgs(t, append([]string{"engram", "cloud", "repair", "drop-unenrolled-mutations"}, tc.args...)...)
			stdout, stderr := captureOutput(t, func() {
				func() {
					defer func() {
						if r := recover(); r != nil {
							_ = r
						}
					}()
					cmdCloudRepairDropUnenrolled(testCfg, tc.args)
				}()
			})
			if !strings.Contains(stderr, tc.wantErr) {
				t.Fatalf("stderr=%q, want it to contain %q (stdout=%q)", stderr, tc.wantErr, stdout)
			}
		})
	}
}
