package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/command"
)

// ErrUnsupportedGitVersion means project identity needs rev-parse
// --path-format, which Git introduced in 2.31.
var ErrUnsupportedGitVersion = errors.New("unsupported Git version")

// gitInspection belongs to one detection, never a cache across requests.
type gitInspection struct {
	commonDir   string
	worktreeDir string
	gitDir      string
}

// gitPathFormatRequirementError names the Git requirement when a rev-parse
// --path-format probe was rejected or ignored. Other failures keep their legacy
// fallback.
func gitPathFormatRequirementError(ctx context.Context, dir string, err error) error {
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || !strings.Contains(string(exitErr.Stderr), "path-format") {
			return nil
		}
	}
	// The option is rejected before repository discovery, so an ordinary
	// non-repository still fails this probe and keeps its basename fallback.
	if command.NewContext(ctx, "git", "-C", dir, "rev-parse", "--git-common-dir").Run() != nil {
		return nil
	}
	version := "unknown"
	if out, versionErr := command.NewContext(ctx, "git", "--version").Output(); versionErr == nil {
		if fields := strings.Fields(string(out)); len(fields) >= 3 {
			version = fields[2]
		}
	}
	return fmt.Errorf("%w: project identity requires Git 2.31 or newer (found %s); upgrade Git or configure project_name explicitly", ErrUnsupportedGitVersion, version)
}

// inspectGitCheckoutRoot batches metadata only at checkout roots. Other layouts
// and ambiguous output retain the existing Git probes. Git remains authoritative;
// Lstat only gates the optimization without following a Git-marker symlink.
func inspectGitCheckoutRoot(parent context.Context, dir string) *gitInspection {
	if parent.Err() != nil {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := command.NewContext(ctx, "git", "-C", dir, "rev-parse", "--path-format=absolute",
		"--git-common-dir", "--show-toplevel", "--git-dir").Output()
	if err != nil {
		return nil
	}
	// Paths containing newlines, unsupported output and failures fall back;
	// never interpret an ambiguous record as authoritative metadata.
	paths := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(paths) != 3 {
		return nil
	}
	for i, path := range paths {
		paths[i] = filepath.Clean(strings.TrimSpace(path))
		if !filepath.IsAbs(paths[i]) {
			return nil
		}
	}
	return &gitInspection{commonDir: paths[0], worktreeDir: paths[1], gitDir: paths[2]}
}
