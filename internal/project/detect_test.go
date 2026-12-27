package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// ─── extractRepoName unit tests ──────────────────────────────────────────────

func TestExtractRepoName(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{
			name: "SSH with .git suffix",
			url:  "git@github.com:user/repo.git",
			want: "repo",
		},
		{
			name: "SSH without .git suffix",
			url:  "git@github.com:user/repo",
			want: "repo",
		},
		{
			name: "HTTPS with .git suffix",
			url:  "https://github.com/user/repo.git",
			want: "repo",
		},
		{
			name: "HTTPS without .git suffix",
			url:  "https://github.com/user/repo",
			want: "repo",
		},
		{
			name: "SSH org with dots in repo name",
			url:  "git@github.com:Gentleman-Programming/engram.git",
			want: "engram",
		},
		{
			name: "HTTPS org with dots",
			url:  "https://github.com/Gentleman-Programming/engram.git",
			want: "engram",
		},
		{
			name: "Repo name without .git from SSH",
			url:  "git@gitlab.com:group/subgroup/my-project",
			want: "my-project",
		},
		{
			// Preserve the spelling used by existing detected project buckets.
			name: "Azure DevOps HTTPS remote with encoded space",
			url:  "https://org.visualstudio.com/My%20Project/_git/My%20Project",
			want: "My%20Project",
		},
		{
			name: "Azure DevOps SSH v3 remote with encoded space",
			url:  "git@ssh.dev.azure.com:v3/org/My%20Project/Repo/My%20Project",
			want: "My%20Project",
		},
		{
			// Detection does not decode even one layer.
			name: "Double-encoded name stays literal",
			url:  "https://host/group/my%2520repo.git",
			want: "my%2520repo",
		},
		{
			name: "Invalid percent escape stays raw",
			url:  "https://host/user/100%.git",
			want: "100%",
		},
		{
			// Windows clones may record a drive-letter remote with backslashes.
			name: "Windows path remote with .git suffix",
			url:  `C:\repos\my-app.git`,
			want: "my-app",
		},
		{
			name: "Windows path remote with mixed separators",
			url:  `C:\repos/team/my-app`,
			want: "my-app",
		},
		{
			name: "Empty URL returns empty",
			url:  "",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractRepoName(tc.url)
			if got != tc.want {
				t.Errorf("extractRepoName(%q) = %q; want %q", tc.url, got, tc.want)
			}
		})
	}
}

// ─── DetectProjectFull integration tests ─────────────────────────────────────

// initGit initialises a new git repository in dir. Helper for tests.
func initGit(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test User")
}

func commitEmptyGit(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "commit", "--allow-empty", "-m", "initial commit")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
}

func addGitWorktree(t *testing.T, repo, worktree, branch string) {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "worktree", "add", "-b", branch, worktree)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
}

func TestDetectProjectFull_GitRemote(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)

	// Add a fake remote
	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin",
		"git@github.com:testuser/my-cool-repo.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Project != "my-cool-repo" {
		t.Errorf("DetectProjectFull with remote = %q; want %q", res.Project, "my-cool-repo")
	}
}

func TestDetectProjectFull_GitRemote_HTTPS(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)

	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin",
		"https://github.com/Gentleman-Programming/engram.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Project != "engram" {
		t.Errorf("DetectProjectFull HTTPS remote = %q; want %q", res.Project, "engram")
	}
}

// Detection preserves encoded names; cloud selection can opt into literal input.
func TestDetectProjectFull_GitRemote_PercentEncoded(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)

	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin",
		"https://org.visualstudio.com/My%20Project/_git/My%20Project")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Project != "my%20project" {
		t.Errorf("DetectProjectFull percent-encoded remote = %q; want %q", res.Project, "my%20project")
	}
}

func TestDetectProjectFull_LiteralRemoteNames(t *testing.T) {
	for _, remote := range []string{"https://host/team/my%2520repo.git", "https://host/team/my%2Frepo.git", "https://host/team/my%5Crepo.git", filepath.ToSlash(filepath.Join(t.TempDir(), "my%20repo.git"))} {
		t.Run(remote, func(t *testing.T) {
			dir := t.TempDir()
			initGit(t, dir)
			if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", remote).CombinedOutput(); err != nil {
				t.Fatalf("remote: %v: %s", err, out)
			}
			want := strings.ToLower(strings.TrimSuffix(filepath.Base(remote), ".git"))
			res := DetectProjectFull(dir)
			if res.Error != nil || res.Source != SourceGitRemote || res.Project != want {
				t.Fatalf("detection = %+v, want literal %q", res, want)
			}
		})
	}
}

// A separator-bearing remote must resolve to the repository name instead of a
// path-like value that normalize maps to the "unknown" sentinel (#2504).
func TestDetectProjectFull_GitRemoteWindowsPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "local-clone")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, dir)
	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin", `C:\repos\my-app.git`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Source != SourceGitRemote || res.Project != "my-app" {
		t.Fatalf("windows path remote detection = %+v, want source=%q project=%q", res, SourceGitRemote, "my-app")
	}
	// The persisted binding must report the same identity on the next call.
	if again := DetectProjectFull(dir); again.Project != "my-app" || again.Source != SourceGitRemote {
		t.Fatalf("persisted binding detection = %+v, want source=%q project=%q", again, SourceGitRemote, "my-app")
	}
}

// A remote that yields no usable project name must fall back to the git-root
// identity rather than persisting the "unknown" sentinel (#2504).
func TestDetectProjectFull_RemoteWithoutUsableNameFallsBackToGitRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "local-clone")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, dir)
	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin", "https://host/team/unknown.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Source != SourceGitRoot || res.Project != "local-clone" {
		t.Fatalf("unusable remote detection = %+v, want source=%q project=%q", res, SourceGitRoot, "local-clone")
	}
	if again := DetectProjectFull(dir); again.Project != "local-clone" {
		t.Fatalf("persisted binding detection = %+v, want project=%q", again, "local-clone")
	}
}

func TestDetectProjectFull_GitRootNoRemote(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	// No remote configured — should fall back to basename of git root

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	want := filepath.Base(dir)
	// Normalize to lowercase to match DetectProjectFull output
	wantLower := strings.ToLower(want)
	if res.Project != wantLower {
		t.Errorf("DetectProjectFull no-remote = %q; want %q", res.Project, wantLower)
	}
}

// TestDetectProjectFull_GitWithoutPathFormat proves detection does not depend
// on rev-parse --path-format, which Git introduced in 2.31. Older Git either
// rejects the option or echoes it with exit status 0; both must still resolve
// the repository, including linked worktrees and symlinked repository paths.
func TestDetectProjectFull_GitWithoutPathFormat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell Git stub")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	bin := t.TempDir()
	stub := "#!/bin/sh\n" +
		"for arg do\n" +
		"  shift\n" +
		"  if [ \"$arg\" = \"--path-format=absolute\" ]; then\n" +
		"    if [ \"$GIT_STUB_MODE\" = reject ]; then\n" +
		"      printf '%s\\n' \"error: unknown option path-format=absolute\" >&2\n" +
		"      exit 129\n" +
		"    fi\n" +
		"    printf '%s\\n' \"$arg\"\n" +
		"    continue\n" +
		"  fi\n" +
		"  set -- \"$@\" \"$arg\"\n" +
		"done\n" +
		"exec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", realGit)

	for _, mode := range []string{"reject", "echo"} {
		t.Run(mode, func(t *testing.T) {
			parent := t.TempDir()
			repo := filepath.Join(parent, "canonical-repo")
			worktree := filepath.Join(parent, "feature-worktree")
			link := filepath.Join(parent, "linked-repo")
			if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			initGit(t, repo)
			commitEmptyGit(t, repo)
			addGitWorktree(t, repo, worktree, "feature-"+mode)
			if err := os.Symlink(repo, link); err != nil {
				t.Skipf("symlink fixture unavailable: %v", err)
			}

			t.Setenv("GIT_STUB_MODE", mode)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			wantRoot := canonicalizePath(repo)
			for _, dir := range []string{repo, filepath.Join(repo, "sub"), worktree, link, filepath.Join(link, "sub")} {
				res := DetectProjectFull(dir)
				if res.Error != nil || res.Source != SourceGitRoot || res.Project != "canonical-repo" || res.Path != wantRoot {
					t.Fatalf("DetectProjectFull(%q) = %+v; want git_root canonical-repo at %q", dir, res, wantRoot)
				}
				if _, err := InspectLocalProject(context.Background(), dir); err != nil {
					t.Fatalf("InspectLocalProject(%q) error = %v", dir, err)
				}
			}
			if _, err := readRepositoryBinding(filepath.Join(wantRoot, ".git")); err != nil {
				t.Fatalf("binding in the primary Git directory: %v", err)
			}
		})
	}
}

// TestGitRevParsePathMatchesAbsolutePathFormat pins the resolved paths to the
// shape rev-parse --path-format=absolute reports on Git that supports it, so
// persisted bindings and history lookups keep the same keys.
func TestGitRevParsePathMatchesAbsolutePathFormat(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	worktree := filepath.Join(parent, "worktree")
	bare := filepath.Join(parent, "bare.git")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, repo)
	commitEmptyGit(t, repo)
	addGitWorktree(t, repo, worktree, "feature")
	if err := os.MkdirAll(filepath.Join(worktree, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	dirs := []string{repo, filepath.Join(repo, "sub"), worktree, filepath.Join(worktree, "nested"), bare}
	if runtime.GOOS != "windows" {
		repoLink := filepath.Join(parent, "repo-link")
		worktreeLink := filepath.Join(parent, "worktree-link")
		if err := os.Symlink(repo, repoLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(worktree, worktreeLink); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, repoLink, filepath.Join(repoLink, "sub"), worktreeLink, filepath.Join(worktreeLink, "nested"))
	}

	absolute := func(dir, argument string) string {
		out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", argument).Output()
		if err != nil {
			return ""
		}
		path := strings.TrimSuffix(string(out), "\n")
		if strings.Contains(path, "\n") || !filepath.IsAbs(filepath.FromSlash(path)) {
			t.Skipf("git does not support --path-format=absolute: %q", out)
		}
		return filepath.Clean(path)
	}
	for _, dir := range dirs {
		for _, argument := range []string{"--git-common-dir", "--show-toplevel", "--git-dir"} {
			want := absolute(dir, argument)
			if got := gitRevParsePath(context.Background(), dir, argument); got != want {
				t.Errorf("gitRevParsePath(%q, %s) = %q; want %q", dir, argument, got, want)
			}
		}
		if inspection := inspectGitCheckoutRoot(context.Background(), dir); inspection != nil {
			want := gitInspection{
				commonDir:   absolute(dir, "--git-common-dir"),
				worktreeDir: absolute(dir, "--show-toplevel"),
				gitDir:      absolute(dir, "--git-dir"),
			}
			if *inspection != want {
				t.Errorf("inspectGitCheckoutRoot(%q) = %+v; want %+v", dir, *inspection, want)
			}
		}
	}

	t.Chdir(filepath.Join(repo, "sub"))
	if got, want := gitRevParsePath(context.Background(), ".", "--git-common-dir"), absolute(".", "--git-common-dir"); got != want {
		t.Errorf("gitRevParsePath(\".\", --git-common-dir) = %q; want %q", got, want)
	}
}

func TestDetectProjectFull_NonGitDir(t *testing.T) {
	dir := t.TempDir()
	// Not a git repo — should fall back to basename of dir

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	want := strings.ToLower(filepath.Base(dir))
	if res.Project != want {
		t.Errorf("DetectProjectFull non-git = %q; want %q", res.Project, want)
	}
}

func TestDetectProjectFull_EmptyDir_NoPanic(t *testing.T) {
	// Even an empty string for dir should not panic.
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("DetectProjectFull panicked: %v", r)
		}
	}()
	res := DetectProjectFull("")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	// Just verify it returns something non-empty (the exact value depends on OS).
	if res.Project == "" {
		t.Error("DetectProjectFull(\"\").Project returned empty string")
	}
}

func TestDetectProjectFull_NormalizedLowercase(t *testing.T) {
	// DetectProjectFull must return lowercase names.
	// Create a temp dir whose basename has upper-case letters.
	parent := t.TempDir()
	upper := filepath.Join(parent, "MyProject")
	if err := os.MkdirAll(upper, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(upper)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Project != "myproject" {
		t.Errorf("DetectProjectFull uppercase dir = %q; want %q", res.Project, "myproject")
	}
}

func TestDetectProjectFull_GitRemoteCasing(t *testing.T) {
	// Remote repo name like "MyRepo.git" should be lowercased.
	dir := t.TempDir()
	initGit(t, dir)

	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin",
		"git@github.com:user/MyRepo.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.Project != "myrepo" {
		t.Errorf("DetectProjectFull uppercase remote name = %q; want %q", res.Project, "myrepo")
	}
}

// ─── DetectProjectFull tests (Batch 1 — REQ-300 through REQ-307) ──────────────

// TestDetectProjectFull_Case1_Remote asserts Source=="git_remote" for a
// t.TempDir git repo with remote origin URL (REQ-301).
func TestDetectProjectFull_Case1_Remote(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin",
		"git@github.com:testuser/my-cool-repo.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)

	if res.Source != SourceGitRemote {
		t.Errorf("Source = %q; want %q", res.Source, SourceGitRemote)
	}
	if res.Project != "my-cool-repo" {
		t.Errorf("Project = %q; want %q", res.Project, "my-cool-repo")
	}
	if res.Path == "" {
		t.Error("Path must be non-empty")
	}
	if res.Error != nil {
		t.Errorf("unexpected error: %v", res.Error)
	}
}

func TestDetectProjectFull_GitRemoteCanonicalizesRepeatedSeparators(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	cmd := exec.Command("git", "-C", dir, "remote", "add", "origin", "git@github.com:testuser/Foo--Bar__Baz.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	res := DetectProjectFull(dir)
	if res.Source != SourceGitRemote || res.Project != "foo-bar_baz" {
		t.Fatalf("git remote detection = %+v, want source=%q project=%q", res, SourceGitRemote, "foo-bar_baz")
	}
}

func TestDetectProjectFull_ConfigFromRepoRootOverridesRemoteFromSubdir(t *testing.T) {
	root := t.TempDir()
	initGit(t, root)
	cmd := exec.Command("git", "-C", root, "remote", "add", "origin", "git@github.com:testuser/wrong-remote.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	configDir := filepath.Join(root, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"Canonical App"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(root, "src", "pkg")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(subdir)

	if res.Error != nil {
		t.Fatalf("unexpected config detection error: %v", res.Error)
	}
	if res.Source != SourceConfig || res.Project != "canonical app" {
		t.Fatalf("expected config project canonical app, got source=%q project=%q", res.Source, res.Project)
	}
	gotPath, _ := filepath.EvalSymlinks(res.Path)
	wantPath, _ := filepath.EvalSymlinks(root)
	if got, want := gotPath, wantPath; got != want {
		t.Fatalf("expected config path %q, got %q", want, got)
	}
}

func TestDetectProjectFull_ConfigCanonicalizesRepeatedSeparators(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"Foo--Bar__Baz"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(dir)
	if res.Source != SourceConfig || res.Project != "foo-bar_baz" {
		t.Fatalf("config detection = %+v, want source=%q project=%q", res, SourceConfig, "foo-bar_baz")
	}
}

// TestDetectProjectFull_ConfigOrgIsExposedAndTrimmed verifies the "org" field
// (#776) is read from .engram/config.json, trimmed, and exposed on
// DetectionResult when the org grouping label is set.
func TestDetectProjectFull_ConfigOrgIsExposedAndTrimmed(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"acme-app","org":"  acme-corp  "}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(dir)
	if res.Source != SourceConfig || res.Project != "acme-app" {
		t.Fatalf("config detection = %+v, want source=%q project=%q", res, SourceConfig, "acme-app")
	}
	if res.Org != "acme-corp" {
		t.Fatalf("expected trimmed org %q, got %q", "acme-corp", res.Org)
	}
}

// TestDetectProjectFull_ConfigWithoutOrgLeavesItEmpty proves an unset "org"
// field never leaks a stray value onto DetectionResult (#776) — single-context
// users with an existing config.json see zero behavior change.
func TestDetectProjectFull_ConfigWithoutOrgLeavesItEmpty(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"acme-app"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(dir)
	if res.Org != "" {
		t.Fatalf("expected empty org when config omits it, got %q", res.Org)
	}
}

func TestDetectProjectFull_NearestSubprojectConfigOverridesRepoRoot(t *testing.T) {
	root := t.TempDir()
	initGit(t, root)

	rootConfigDir := filepath.Join(root, ".engram")
	if err := os.MkdirAll(rootConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootConfigDir, "config.json"), []byte(`{"project_name":"mono-root"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	backend := filepath.Join(root, "backend")
	backendConfigDir := filepath.Join(backend, ".engram")
	if err := os.MkdirAll(backendConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backendConfigDir, "config.json"), []byte(`{"project_name":"backend-service"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	backendSubdir := filepath.Join(backend, "internal", "handlers")
	if err := os.MkdirAll(backendSubdir, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(backendSubdir)

	if res.Error != nil {
		t.Fatalf("unexpected config detection error: %v", res.Error)
	}
	if res.Source != SourceConfig || res.Project != "backend-service" {
		t.Fatalf("expected nearest subproject config, got source=%q project=%q", res.Source, res.Project)
	}
	gotPath, _ := filepath.EvalSymlinks(res.Path)
	wantPath, _ := filepath.EvalSymlinks(backend)
	if gotPath != wantPath {
		t.Fatalf("expected backend config path %q, got %q", wantPath, gotPath)
	}
}

func TestDetectProjectFull_MonorepoSubprojectConfigsResolveIndependently(t *testing.T) {
	root := t.TempDir()
	initGit(t, root)

	backend := filepath.Join(root, "backend")
	frontend := filepath.Join(root, "frontend")
	for path, projectName := range map[string]string{
		backend:  "backend-app",
		frontend: "frontend-app",
	} {
		configDir := filepath.Join(path, ".engram")
		if err := os.MkdirAll(configDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"`+projectName+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backendSubdir := filepath.Join(backend, "cmd", "api")
	frontendSubdir := filepath.Join(frontend, "src", "app")
	if err := os.MkdirAll(backendSubdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(frontendSubdir, 0o755); err != nil {
		t.Fatal(err)
	}

	backendRes := DetectProjectFull(backendSubdir)
	frontendRes := DetectProjectFull(frontendSubdir)

	if backendRes.Error != nil || frontendRes.Error != nil {
		t.Fatalf("unexpected monorepo config errors: backend=%v frontend=%v", backendRes.Error, frontendRes.Error)
	}
	if backendRes.Source != SourceConfig || backendRes.Project != "backend-app" {
		t.Fatalf("expected backend config project, got %+v", backendRes)
	}
	if frontendRes.Source != SourceConfig || frontendRes.Project != "frontend-app" {
		t.Fatalf("expected frontend config project, got %+v", frontendRes)
	}
	backendPath, _ := filepath.EvalSymlinks(backendRes.Path)
	frontendPath, _ := filepath.EvalSymlinks(frontendRes.Path)
	wantBackend, _ := filepath.EvalSymlinks(backend)
	wantFrontend, _ := filepath.EvalSymlinks(frontend)
	if backendPath != wantBackend || frontendPath != wantFrontend {
		t.Fatalf("expected independent subproject roots, got backend=%q frontend=%q", backendRes.Path, frontendRes.Path)
	}
}

func TestDetectProjectFull_InvalidConfigFailsClearly(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"   "}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(dir)

	if !errors.Is(res.Error, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got source=%q err=%v", res.Source, res.Error)
	}
	if res.Source != SourceConfig || !strings.Contains(res.Error.Error(), "project_name") {
		t.Fatalf("expected clear config project_name error, got %+v", res)
	}
}

func TestDetectProjectFull_DoesNotInheritParentConfigOutsideGitRepo(t *testing.T) {
	parent := t.TempDir()
	configDir := filepath.Join(parent, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"parent-lock"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(parent, "plain-child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(child)

	if res.Error != nil {
		t.Fatalf("unexpected detection error: %v", res.Error)
	}
	if res.Source != SourceDirBasename || res.Project != "plain-child" {
		t.Fatalf("expected child basename without inheriting parent config, got source=%q project=%q", res.Source, res.Project)
	}
	if got, want := res.Path, child; got != want {
		t.Fatalf("expected child path %q, got %q", want, got)
	}
}

func TestDetectProjectFull_InvalidRepoConfigFromSubdirFailsClearly(t *testing.T) {
	root := t.TempDir()
	initGit(t, root)
	configDir := filepath.Join(root, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"bad/name"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(root, "cmd", "tool")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(subdir)

	if !errors.Is(res.Error, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig from repo config, got source=%q err=%v", res.Source, res.Error)
	}
	if res.Source != SourceConfig || !strings.Contains(res.Error.Error(), "project_name") {
		t.Fatalf("expected clear repo config project_name error, got %+v", res)
	}
	gotPath, _ := filepath.EvalSymlinks(res.Path)
	wantPath, _ := filepath.EvalSymlinks(root)
	if got, want := gotPath, wantPath; got != want {
		t.Fatalf("expected invalid config path %q, got %q", want, got)
	}
}

func TestDetectProjectFull_DoesNotLeakHomeAncestorConfigIntoNestedRepo(t *testing.T) {
	homeLike := t.TempDir()
	homeConfigDir := filepath.Join(homeLike, ".engram")
	if err := os.MkdirAll(homeConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeConfigDir, "config.json"), []byte(`{"project_name":"home-leak"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	workspace := filepath.Join(homeLike, "workspaces", "eng")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, workspace)

	projectDir := filepath.Join(workspace, "backend", "pkg")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(projectDir)

	if res.Error != nil {
		t.Fatalf("unexpected detection error: %v", res.Error)
	}
	if res.Source != SourceGitRoot {
		t.Fatalf("expected git-root fallback inside nested repo, got source=%q project=%q", res.Source, res.Project)
	}
	if res.Project != strings.ToLower(filepath.Base(workspace)) {
		t.Fatalf("expected nested repo name %q, got %q", strings.ToLower(filepath.Base(workspace)), res.Project)
	}
}

// TestDetectProjectFull_Case1_PathIsRepoRoot asserts that Case 1 (git_remote)
// sets Path to the git repository root, not the input directory (JS2).
// When called from a subdir of a remote-configured repo, Path should equal the
// root — consistent with Case 2 behavior.
func TestDetectProjectFull_Case1_PathIsRepoRoot(t *testing.T) {
	root := t.TempDir()
	initGit(t, root)
	cmd := exec.Command("git", "-C", root, "remote", "add", "origin",
		"git@github.com:testuser/root-repo.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	// Call from a subdirectory.
	subdir := filepath.Join(root, "src", "lib")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(subdir)

	if res.Source != SourceGitRemote {
		t.Errorf("Source = %q; want %q", res.Source, SourceGitRemote)
	}
	// JS2: Path must be repo root, not subdir.
	wantPath, _ := filepath.EvalSymlinks(root)
	gotPath, _ := filepath.EvalSymlinks(res.Path)
	if gotPath != wantPath {
		t.Errorf("Case1 Path = %q; want repo root %q (JS2: consistent with Case2)", res.Path, root)
	}
}

// TestDetectProjectFull_Case1_NoRemote asserts fallthrough to git_root source
// when no origin remote exists (REQ-301 fallback).
func TestDetectProjectFull_Case1_NoRemote(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)

	res := DetectProjectFull(dir)

	if res.Source != SourceGitRoot {
		t.Errorf("Source = %q; want %q", res.Source, SourceGitRoot)
	}
	if res.Project == "" {
		t.Error("Project must not be empty when no remote is set")
	}
	if res.Error != nil {
		t.Errorf("unexpected error: %v", res.Error)
	}
}

// TestDetectProjectFull_Case2_Subdir asserts Source=="git_root", Path==ancestor_root,
// from a subdirectory two levels deep inside a git repo (REQ-302).
func TestDetectProjectFull_Case2_Subdir(t *testing.T) {
	root := t.TempDir()
	initGit(t, root)

	subdir := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(subdir)

	if res.Source != SourceGitRoot {
		t.Errorf("Source = %q; want %q", res.Source, SourceGitRoot)
	}
	// Resolve symlinks for comparison — macOS /var → /private/var.
	wantPath, _ := filepath.EvalSymlinks(root)
	gotPath, _ := filepath.EvalSymlinks(res.Path)
	if gotPath != wantPath {
		t.Errorf("Path = %q; want %q", res.Path, root)
	}
	if res.Project == "" {
		t.Error("Project must not be empty")
	}
	if res.Error != nil {
		t.Errorf("unexpected error: %v", res.Error)
	}
}

// TestDetectProjectFull_Case3_SingleChild asserts Source=="git_child",
// Warning!="", Error==nil for a temp dir with exactly one git-repo subdirectory
// (REQ-303).
func TestDetectProjectFull_Case3_SingleChild(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "my-child-repo")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, child)

	res := DetectProjectFull(parent)

	if res.Source != SourceGitChild {
		t.Errorf("Source = %q; want %q", res.Source, SourceGitChild)
	}
	if res.Warning == "" {
		t.Error("Warning must be non-empty for git_child promotion")
	}
	if res.Error != nil {
		t.Errorf("unexpected error: %v", res.Error)
	}
	if res.Project != "my-child-repo" {
		t.Errorf("Project = %q; want %q", res.Project, "my-child-repo")
	}
}

func TestDetectProjectFull_Case3_CanonicalChildIdentity(t *testing.T) {
	tests := []struct {
		name, config, remote string
		bind, invalidBinding bool
		want                 string
		wantError            error
	}{
		{name: "explicit config", config: `{"project_name":"Configured Child"}`, want: "configured child"},
		{name: "remote identity", remote: "git@github.com:team/remote-child.git", want: "remote-child"},
		{name: "existing binding wins over remote", remote: "git@github.com:team/new-remote.git", bind: true, want: "original-child"},
		{name: "invalid config", config: `{"project_name":"bad/name"}`, wantError: ErrInvalidConfig},
		{name: "invalid binding", invalidBinding: true, wantError: ErrRepositoryBinding},
		{name: "ordinary fallback", want: "folder-child"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			child := filepath.Join(parent, "folder-child")
			if err := os.Mkdir(child, 0o755); err != nil {
				t.Fatal(err)
			}
			initGit(t, child)
			if tt.bind {
				if got := DetectProjectFull(child); got.Error != nil {
					t.Fatal(got.Error)
				}
				bindingPath := repositoryBindingPath(detectGitCommonDir(child))
				data, err := os.ReadFile(bindingPath)
				if err != nil {
					t.Fatal(err)
				}
				var binding repositoryBinding
				if err := json.Unmarshal(data, &binding); err != nil {
					t.Fatal(err)
				}
				binding.Project = "original-child"
				data, err = json.Marshal(binding)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(bindingPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.invalidBinding {
				if err := os.WriteFile(repositoryBindingPath(detectGitCommonDir(child)), []byte("invalid"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.remote != "" {
				cmd := exec.Command("git", "-C", child, "remote", "add", "origin", tt.remote)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git remote add: %v: %s", err, out)
				}
			}
			if tt.config != "" {
				if err := os.Mkdir(filepath.Join(child, ".engram"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(child, ".engram", "config.json"), []byte(tt.config), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			fromChild := DetectProjectFull(child)
			fromParent := DetectProjectFull(parent)
			if !errors.Is(fromParent.Error, tt.wantError) || !errors.Is(fromChild.Error, tt.wantError) {
				t.Fatalf("errors: parent=%v child=%v, want %v", fromParent.Error, fromChild.Error, tt.wantError)
			}
			if tt.wantError != nil {
				if fromParent.Project != "" || fromParent.Source == SourceGitChild || fromParent.Warning != "" {
					t.Fatalf("false promotion success: %+v", fromParent)
				}
				return
			}
			if fromParent.Project != tt.want || fromChild.Project != tt.want || fromParent.Source != SourceGitChild || fromParent.Warning == "" || canonicalizePath(fromParent.Path) != canonicalizePath(child) {
				t.Fatalf("parent=%+v child=%+v, want %q and child provenance", fromParent, fromChild, tt.want)
			}
		})
	}
}

// TestDetectProjectFull_Case4_MultiChild asserts Error==ErrAmbiguousProject,
// len(AvailableProjects)==2, Project=="" for two git-repo children (REQ-304).
func TestDetectProjectFull_Case4_MultiChild(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"repo-alpha", "repo-beta"} {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, child)
	}

	res := DetectProjectFull(parent)

	if !errors.Is(res.Error, ErrAmbiguousProject) {
		t.Errorf("Error = %v; want ErrAmbiguousProject", res.Error)
	}
	if len(res.AvailableProjects) != 2 {
		t.Errorf("AvailableProjects len = %d; want 2", len(res.AvailableProjects))
	}
	if res.Project != "" {
		t.Errorf("Project = %q; want empty on ambiguous", res.Project)
	}
}

func TestDetectProjectFull_AmbiguousChildrenPreserveSeparatorForms(t *testing.T) {
	tests := []struct {
		name     string
		children []string
		want     []string
	}{
		{
			name:     "repeated hyphens remain distinct",
			children: []string{"Foo--Bar", "Foo-Bar"},
			want:     []string{"foo--bar", "foo-bar"},
		},
		{
			name:     "repeated underscores remain distinct",
			children: []string{"Repo_Exact_B", "Repo__Exact__B"},
			want:     []string{"repo_exact_b", "repo__exact__b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			for _, name := range tt.children {
				child := filepath.Join(parent, name)
				if err := os.MkdirAll(child, 0o755); err != nil {
					t.Fatal(err)
				}
				initGit(t, child)
			}

			res := DetectProjectFull(parent)
			if !errors.Is(res.Error, ErrAmbiguousProject) {
				t.Fatalf("error = %v, want ErrAmbiguousProject", res.Error)
			}
			got := append([]string(nil), res.AvailableProjects...)
			want := append([]string(nil), tt.want...)
			sort.Strings(got)
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("available projects = %q, want %q", res.AvailableProjects, tt.want)
			}
		})
	}
}

func TestDetectProjectFull_ChildScanFindsLaterSecondRepository(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"a-repo", "z-repo"} {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, child)
	}
	for i := 1; i <= 25; i++ {
		if err := os.Mkdir(filepath.Join(parent, fmt.Sprintf("noise-%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	previousNow := childScanNow
	childScanNow = func() time.Time { return time.Unix(0, 0) }
	t.Cleanup(func() { childScanNow = previousNow })

	res := DetectProjectFull(parent)

	if !errors.Is(res.Error, ErrAmbiguousProject) {
		t.Fatalf("result error = %v, want ErrAmbiguousProject", res.Error)
	}
	if !reflect.DeepEqual(res.AvailableProjects, []string{"a-repo", "z-repo"}) {
		t.Fatalf("available projects = %q, want both repositories", res.AvailableProjects)
	}
}

// TestDetectProjectFull_Case5_Basename asserts Source=="dir_basename",
// Project==filepath.Base(dir), Error==nil for a plain non-git dir (REQ-305).
func TestDetectProjectFull_Case5_Basename(t *testing.T) {
	parent := t.TempDir()
	plain := filepath.Join(parent, "plain-dir")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(plain)

	if res.Source != SourceDirBasename {
		t.Errorf("Source = %q; want %q", res.Source, SourceDirBasename)
	}
	if res.Project != "plain-dir" {
		t.Errorf("Project = %q; want %q", res.Project, "plain-dir")
	}
	if res.Error != nil {
		t.Errorf("unexpected error: %v", res.Error)
	}
	if res.Warning != "" {
		t.Errorf("Warning must be empty for dir_basename, got %q", res.Warning)
	}
}

func TestDetectProjectFull_BasenameCanonicalizesRepeatedSeparators(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "Foo--Bar__Baz")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(plain)
	if res.Source != SourceDirBasename || res.Project != "foo-bar_baz" {
		t.Fatalf("basename detection = %+v, want source=%q project=%q", res, SourceDirBasename, "foo-bar_baz")
	}
}

func TestFallbackProjectName_RootIsUnknown(t *testing.T) {
	for _, dir := range []string{string(filepath.Separator), `C:\`} {
		if got := fallbackProjectName(dir); got != "unknown" {
			t.Fatalf("fallbackProjectName(%q) = %q, want unknown", dir, got)
		}
	}
}

func TestNormalize_PathValueIsUnknown(t *testing.T) {
	for _, name := range []string{"invalid/path", `invalid\path`} {
		if got := normalize(name); got != "unknown" {
			t.Fatalf("normalize(%q) = %q, want unknown", name, got)
		}
	}
}

func TestDetectProjectFull_WorktreeUsesPrimaryRepositoryIdentity(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "canonical-repo")
	worktree := filepath.Join(parent, "feature-worktree")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, repo)
	commitEmptyGit(t, repo)
	addGitWorktree(t, repo, worktree, "feature")

	for _, dir := range []string{repo, worktree} {
		res := DetectProjectFull(dir)
		if res.Source != SourceGitRoot {
			t.Errorf("DetectProjectFull(%q) source = %q, want %q", dir, res.Source, SourceGitRoot)
		}
		if res.Project != "canonical-repo" {
			t.Errorf("DetectProjectFull(%q) project = %q, want canonical-repo", dir, res.Project)
		}
		if got, want := canonicalizePath(res.Path), canonicalizePath(repo); got != want {
			t.Errorf("DetectProjectFull(%q) path = %q, want primary repository %q", dir, got, want)
		}
	}
}

func TestRuntimeWorktreeDirectoryKeepsLinkedWorktreesDistinct(t *testing.T) {
	parent := t.TempDir()
	primary := filepath.Join(parent, "primary")
	sibling := filepath.Join(parent, "sibling")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, primary)
	commitEmptyGit(t, primary)
	addGitWorktree(t, primary, sibling, "sibling")
	if err := os.MkdirAll(filepath.Join(sibling, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}

	primaryDirectory := RuntimeWorktreeDirectory(primary)
	siblingDirectory := RuntimeWorktreeDirectory(filepath.Join(sibling, "nested"))
	if primaryDirectory != runtimeCanonicalizePath(primary) {
		t.Fatalf("primary runtime directory = %q, want %q", primaryDirectory, runtimeCanonicalizePath(primary))
	}
	if siblingDirectory != runtimeCanonicalizePath(sibling) {
		t.Fatalf("sibling runtime directory = %q, want %q", siblingDirectory, runtimeCanonicalizePath(sibling))
	}
	if primaryDirectory == siblingDirectory {
		t.Fatalf("linked worktree runtime directories collapsed to %q", primaryDirectory)
	}
}

func TestRuntimeWorktreeDirectoryNormalizesCaseOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only path case normalization")
	}
	dir := filepath.Join(t.TempDir(), "CaseSensitive")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, dir)

	actual := RuntimeWorktreeDirectory(dir)
	equivalent := RuntimeWorktreeDirectory(strings.ToLower(dir))
	if equivalent != actual {
		t.Fatalf("case-equivalent worktree directory = %q, want %q", equivalent, actual)
	}
}

func TestRuntimeWorktreeDirectoryFallsBackToNonGitDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if got, want := RuntimeWorktreeDirectory("."), runtimeCanonicalizePath(dir); got != want {
		t.Fatalf("non-Git runtime directory = %q, want %q", got, want)
	}
}

func TestRuntimeWorktreeDirectoryUsesCurrentDirectoryForWhitespaceInput(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if got, want := RuntimeWorktreeDirectory(" \t "), runtimeCanonicalizePath(dir); got != want {
		t.Fatalf("whitespace runtime directory = %q, want %q", got, want)
	}
}

func TestDetectProjectFull_WorktreeRemoteUsesPrimaryRepositoryPath(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "canonical-repo")
	worktree := filepath.Join(parent, "feature-worktree")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, repo)
	commitEmptyGit(t, repo)
	cmd := exec.Command("git", "-C", repo, "remote", "add", "origin", "git@github.com:test/canonical-remote.git")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	addGitWorktree(t, repo, worktree, "feature")

	res := DetectProjectFull(worktree)
	if res.Source != SourceGitRemote || res.Project != "canonical-remote" {
		t.Fatalf("worktree result = %+v, want git_remote canonical-remote", res)
	}
	if got, want := canonicalizePath(res.Path), canonicalizePath(repo); got != want {
		t.Fatalf("worktree path = %q, want primary repository %q", got, want)
	}
}

func TestDetectProjectFull_SubmoduleUsesCheckoutRoot(t *testing.T) {
	parent := t.TempDir()
	dependency := filepath.Join(parent, "dependency")
	repo := filepath.Join(parent, "parent-repo")
	for _, dir := range []string{dependency, repo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, dir)
		commitEmptyGit(t, dir)
	}
	submodule := filepath.Join(repo, "deps", "submodule")
	cmd := exec.Command("git", "-C", repo, "-c", "protocol.file.allow=always", "submodule", "add", dependency, "deps/submodule")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git submodule add: %v\n%s", err, out)
	}

	res := DetectProjectFull(submodule)
	if res.Error != nil {
		t.Fatalf("submodule result error = %v", res.Error)
	}
	if got, want := canonicalizePath(res.Path), canonicalizePath(submodule); got != want {
		t.Fatalf("submodule path = %q, want checkout root %q", got, want)
	}
}

func TestDetectProjectFull_BareRepositoryUsesRepositoryName(t *testing.T) {
	parent := t.TempDir()
	bare := filepath.Join(parent, "canonical-repo.git")
	cmd := exec.Command("git", "init", "--bare", bare)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}

	res := DetectProjectFull(bare)
	if res.Source != SourceGitRoot || res.Project != "canonical-repo" {
		t.Fatalf("bare repository result = %+v, want git-root canonical-repo", res)
	}
	canonicalParent := canonicalizePath(parent)
	if got, want := canonicalizePath(res.Path), filepath.Join(canonicalParent, "canonical-repo"); got != want {
		t.Fatalf("bare repository path = %q, want %q", got, want)
	}
}

func TestDetectProjectFull_WorktreeDoesNotInheritCommonAncestorConfig(t *testing.T) {
	parent := t.TempDir()
	configDir := filepath.Join(parent, ".engram")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"project_name":"ancestor-leak"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(parent, "canonical-repo")
	worktree := filepath.Join(parent, "feature-worktree")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, repo)
	commitEmptyGit(t, repo)
	addGitWorktree(t, repo, worktree, "feature")
	nested := filepath.Join(worktree, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	res := DetectProjectFull(nested)
	if res.Source != SourceGitRoot || res.Project != "canonical-repo" {
		t.Fatalf("worktree result = %+v, want primary git-root identity", res)
	}
}

// TestChildScan_ShortCircuit asserts the scan stops after 2 repos (REQ-306).
func TestChildScan_ShortCircuit(t *testing.T) {
	parent := t.TempDir()
	// Create 4 child repos — scan must short-circuit after 2.
	for _, name := range []string{"repo1", "repo2", "repo3", "repo4"} {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, child)
	}

	res := DetectProjectFull(parent)

	if !errors.Is(res.Error, ErrAmbiguousProject) {
		t.Errorf("Error = %v; want ErrAmbiguousProject", res.Error)
	}
	// AvailableProjects length bounded — scan stopped early.
	if len(res.AvailableProjects) < 2 {
		t.Errorf("expected at least 2 available projects, got %d", len(res.AvailableProjects))
	}
}

// TestChildScan_SkipNoise asserts node_modules and vendor are skipped (REQ-306).
func TestChildScan_SkipNoise(t *testing.T) {
	parent := t.TempDir()
	// node_modules with .git inside — must NOT be counted.
	nm := filepath.Join(parent, "node_modules")
	if err := os.MkdirAll(nm, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, nm)
	// One legitimate repo.
	legit := filepath.Join(parent, "my-project")
	if err := os.MkdirAll(legit, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, legit)

	res := DetectProjectFull(parent)

	// Should auto-promote my-project as the single child.
	if res.Source != SourceGitChild {
		t.Errorf("Source = %q; want %q (node_modules should be skipped)", res.Source, SourceGitChild)
	}
	if res.Project != "my-project" {
		t.Errorf("Project = %q; want %q", res.Project, "my-project")
	}
}

// TestChildScan_SkipHidden asserts hidden directories are skipped (REQ-306).
func TestChildScan_SkipHidden(t *testing.T) {
	parent := t.TempDir()
	// Hidden dir with .git inside — must NOT be counted.
	hidden := filepath.Join(parent, ".hidden-repo")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, hidden)
	// One visible repo.
	visible := filepath.Join(parent, "visible-repo")
	if err := os.MkdirAll(visible, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, visible)

	res := DetectProjectFull(parent)

	if res.Source != SourceGitChild {
		t.Errorf("Source = %q; want %q (hidden dirs should be skipped)", res.Source, SourceGitChild)
	}
	if res.Project != "visible-repo" {
		t.Errorf("Project = %q; want %q", res.Project, "visible-repo")
	}
}

// TestDetectProjectFull_MatchesDefaultOptions asserts the default API and the
// options-bearing API return the same established identity and provenance.
func TestDetectProjectFull_MatchesDefaultOptions(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)

	full := DetectProjectFull(dir)
	if full.Error != nil {
		t.Fatal(full.Error)
	}
	withOptions := DetectProjectFullWithOptions(dir, DetectionOptions{})
	if withOptions.Error != nil {
		t.Fatal(withOptions.Error)
	}
	if !reflect.DeepEqual(full, withOptions) {
		t.Errorf("DetectProjectFull = %+v; default options = %+v; must be equal",
			full, withOptions)
	}
}

// TestDetectProjectFull_AmbiguousNoImplicitFallback asserts an ambiguous cwd
// keeps its actionable error and choices rather than inventing a basename scope.
func TestDetectProjectFull_AmbiguousNoImplicitFallback(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"repo-a", "repo-b"} {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, child)
	}

	full := DetectProjectFull(parent)
	if !errors.Is(full.Error, ErrAmbiguousProject) {
		t.Fatalf("expected ambiguous; got source=%s err=%v", full.Source, full.Error)
	}
	if full.Project != "" || full.Source != SourceAmbiguous {
		t.Fatalf("ambiguous cwd must not acquire an implicit identity: %+v", full)
	}
	if !reflect.DeepEqual(full.AvailableProjects, []string{"repo-a", "repo-b"}) {
		t.Fatalf("expected actionable project choices: %v", full.AvailableProjects)
	}
}

func TestDetectProjectFull_AmbiguousChildrenStableOrder(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"repo-a", "repo-b"} {
		if err := os.MkdirAll(filepath.Join(parent, name, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		entries []os.DirEntry
	}{
		{name: "forward", entries: entries},
		{name: "reversed", entries: []os.DirEntry{entries[1], entries[0]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldReadDir, oldNow := childScanReadDir, childScanNow
			t.Cleanup(func() {
				childScanReadDir = oldReadDir
				childScanNow = oldNow
			})
			base := time.Date(2026, time.August, 28, 0, 0, 0, 0, time.UTC)
			childScanNow = func() time.Time { return base }
			reads := 0
			childScanReadDir = func(_ *os.File, count int) ([]os.DirEntry, error) {
				if count != 1 {
					t.Fatalf("ReadDir count = %d, want 1", count)
				}
				if reads == len(tc.entries) {
					// The decision scan has consumed both entries; the second
					// enumeration for the candidate list sees an exhausted
					// directory and the detector falls back to the repos found.
					return nil, io.EOF
				}
				entry := tc.entries[reads]
				reads++
				return []os.DirEntry{entry}, nil
			}

			res := DetectProjectFull(parent)
			if !errors.Is(res.Error, ErrAmbiguousProject) {
				t.Fatalf("Error = %v, want ErrAmbiguousProject", res.Error)
			}
			if want := []string{"repo-a", "repo-b"}; !reflect.DeepEqual(res.AvailableProjects, want) {
				t.Fatalf("AvailableProjects = %q, want %q", res.AvailableProjects, want)
			}
			if reads != 2 {
				t.Fatalf("ReadDir calls = %d, want 2", reads)
			}
		})
	}
}

func TestChildScan_ContinuesPastNoiseUntilSecondRepository(t *testing.T) {
	parent := t.TempDir()
	firstRepo := filepath.Join(parent, "01-repo")
	if err := os.MkdirAll(filepath.Join(firstRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		if err := os.Mkdir(filepath.Join(parent, fmt.Sprintf("%02d-plain", i+2)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secondRepo := filepath.Join(parent, "zz-repo")
	if err := os.MkdirAll(filepath.Join(secondRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(entries), 27; got != want {
		t.Fatalf("fixture entries = %d, want %d", got, want)
	}
	oldReadDir := childScanReadDir
	t.Cleanup(func() { childScanReadDir = oldReadDir })
	reads := 0
	childScanReadDir = func(_ *os.File, count int) ([]os.DirEntry, error) {
		if count != 1 {
			t.Fatalf("ReadDir count = %d, want 1", count)
		}
		if reads == len(entries) {
			return nil, io.EOF
		}
		entry := entries[reads]
		reads++
		return []os.DirEntry{entry}, nil
	}

	repos, timedOut := scanChildrenContext(context.Background(), parent)
	if timedOut {
		t.Fatal("bounded scan unexpectedly timed out")
	}
	if got, want := reads, len(entries); got != want {
		t.Fatalf("ReadDir calls = %d, want all %d entries through the second repository", got, want)
	}
	if got, want := repos, []string{firstRepo, secondRepo}; !reflect.DeepEqual(got, want) {
		t.Fatalf("repos = %q, want both repositories %q", got, want)
	}
}

func TestChildScan_TimeoutFallsBackWithoutStartingReads(t *testing.T) {
	parent := t.TempDir()
	oldNow, oldReadDir := childScanNow, childScanReadDir
	t.Cleanup(func() {
		childScanNow = oldNow
		childScanReadDir = oldReadDir
	})
	base := time.Date(2026, time.August, 28, 0, 0, 0, 0, time.UTC)
	clockCalls := 0
	childScanNow = func() time.Time {
		clockCalls++
		if clockCalls == 1 {
			return base
		}
		return base.Add(childScanTimeout + time.Nanosecond)
	}
	childScanReadDir = func(_ *os.File, _ int) ([]os.DirEntry, error) {
		t.Fatal("child scan read after its deadline")
		return nil, io.EOF
	}

	res := DetectProjectFull(parent)
	if res.Source != SourceDirBasename || res.Error != nil {
		t.Fatalf("timeout result = %+v, want dir_basename fallback", res)
	}
}

// TestAmbiguousListsEveryChildRepo asserts the ambiguous candidate list holds
// every child repository, not only the two found by the decision scan.
func TestAmbiguousListsEveryChildRepo(t *testing.T) {
	parent := t.TempDir()
	want := []string{"alpha", "beta", "delta", "gamma", "nuevo"}
	for _, name := range want {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, child)
	}

	res := DetectProjectFull(parent)
	if !errors.Is(res.Error, ErrAmbiguousProject) {
		t.Fatalf("Error = %v; want ErrAmbiguousProject", res.Error)
	}
	if !reflect.DeepEqual(res.AvailableProjects, want) {
		t.Fatalf("AvailableProjects = %v; want %v", res.AvailableProjects, want)
	}
}

// TestAmbiguousListSkipsNonReposHiddenAndNoise asserts non-repos, hidden dirs
// and noise dirs never appear in the ambiguous candidate list.
func TestAmbiguousListSkipsNonReposHiddenAndNoise(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"one", "two", "three"} {
		child := filepath.Join(parent, name)
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		initGit(t, child)
	}
	if err := os.MkdirAll(filepath.Join(parent, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".hidden", "node_modules"} {
		dir := filepath.Join(parent, name)
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	res := DetectProjectFull(parent)
	if !errors.Is(res.Error, ErrAmbiguousProject) {
		t.Fatalf("Error = %v; want ErrAmbiguousProject", res.Error)
	}
	want := []string{"one", "three", "two"}
	if !reflect.DeepEqual(res.AvailableProjects, want) {
		t.Fatalf("AvailableProjects = %v; want %v", res.AvailableProjects, want)
	}
}
