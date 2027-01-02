// Package project provides utilities for detecting and normalizing project names.
//
// It replicates the detection logic from the Claude Code shell helpers and
// OpenCode TypeScript plugin in pure Go, so CLI and MCP server can share
// a single canonical implementation.
package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/command"
)

// ErrAmbiguousProject is returned when the working directory is a parent of
// multiple git repositories and we cannot auto-select one.
var ErrAmbiguousProject = errors.New("ambiguous project: multiple git repos found in cwd")

// ErrInvalidConfig is returned when .engram/config.json exists but cannot be
// used as a project write lock.
var ErrInvalidConfig = errors.New("invalid .engram/config.json")

// ErrExplicitProjectRequired reports a HOME repository descendant needing designation.
var ErrExplicitProjectRequired = errors.New("explicit project required: use --project, ENGRAM_PROJECT, or .engram/config.json project_name")

// Source constants describe how the project name was resolved.
const (
	SourceGitRemote        = "git_remote"        // current repository has an origin remote; Project may come from its binding
	SourceGitRoot          = "git_root"          // current repository has no origin remote; Project may come from its binding
	SourceGitChild         = "git_child"         // auto-promoted from single child git repo
	SourceDirBasename      = "dir_basename"      // fallback: directory basename
	SourceAmbiguous        = "ambiguous"         // cwd contains multiple git repos (Case 4)
	SourceExplicitOverride = "explicit_override" // JR2-2: caller explicitly supplied a project name
	SourceSessionProject   = "session"           // caller supplied a session_id with an existing project
	// SourceUserSelectedAfterAmbiguousProject means an MCP write initially hit
	// ErrAmbiguousProject and the caller provided an explicit user-selected
	// project from the ambiguity result's available_projects list.
	SourceUserSelectedAfterAmbiguousProject = "user_selected_after_ambiguous_project"
	SourceRequestBody                       = "request_body"     // REQ-414: project came from the request body (server-side, no filesystem path)
	SourceConfig                            = "config"           // derived from .engram/config.json project_name
	SourceAllProjects                       = "all_projects"     // caller asked for cross-project search (no single project resolved)
	SourceProcessOverride                   = "process_override" // resolved from the process-level project override
	// SourceStoredProject means the observation record itself carries the
	// project. The read-only mem_get_observation tool falls back to
	// it when cwd resolution fails only because the current directory is
	// ambiguous: the integer id fully identifies the record, so its stored
	// project is a safe anchor.
	SourceStoredProject = "stored_project"
)

// EnvProjectOverride names the environment variable that carries the
// process-level project override.
const EnvProjectOverride = "ENGRAM_PROJECT"

// ProcessOverride returns the single process-level project override that every
// entry point (CLI, MCP, HTTP server) applies before working-directory
// detection. It is the one precedence rule for process-level identity:
//
//  1. explicit process argument — `engram mcp --project <name>`, which the MCP
//     server carries as MCPConfig.DefaultProject;
//  2. the ENGRAM_PROJECT environment variable;
//  3. no override, so the caller falls back to cwd detection.
//
// A request-scoped project (the CLI `engram save --project` flag or an MCP tool
// argument) is resolved by the caller before this rule and always wins over it.
// The returned name is trimmed but not normalized; callers normalize with
// store.NormalizeProject so the operator still sees the normalization warning.
func ProcessOverride(explicit string) (string, bool) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, true
	}
	if trimmed := strings.TrimSpace(os.Getenv(EnvProjectOverride)); trimmed != "" {
		return trimmed, true
	}
	return "", false
}

// noiseSet lists directory names that are skipped during child-repo scanning.
var noiseSet = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	".venv":        true,
	"__pycache__":  true,
	"target":       true,
	"dist":         true,
	"build":        true,
	".idea":        true,
	".vscode":      true,
}

const (
	childScanTimeout = 200 * time.Millisecond
	// maxAmbiguousProjectChoices bounds the candidate list returned for an
	// ambiguous folder. It limits the O(N^2) recovery path work and the size
	// of the error envelope.
	maxAmbiguousProjectChoices = 100
)

// childScanNow and childScanReadDir are test seams for bounded child scans.
// Production uses the wall clock and synchronous directory reads, so it never
// starts a goroutine that could outlive a blocked filesystem operation.
var (
	childScanNow     = time.Now
	childScanReadDir = func(directory *os.File, count int) ([]os.DirEntry, error) {
		return directory.ReadDir(count)
	}
)

// IsCanonicalProjectSource accepts the sources used by successful local hook resolution.
func IsCanonicalProjectSource(source string) bool {
	switch source {
	case SourceConfig, SourceGitRemote, SourceGitRoot, SourceGitChild, SourceDirBasename, SourceProcessOverride:
		return true
	default:
		return false
	}
}

// DetectionResult carries the full output of DetectProjectFull.
type DetectionResult struct {
	// Project is the resolved project name. Empty when detection returns an error.
	Project string
	// Source describes the resolution path. For Git projects, it reflects current
	// origin-remote presence while Project may come from the stored binding.
	Source string
	// Path is the canonical directory associated with the project
	// (repo root for git cases, input dir for dir_basename).
	Path string
	// Warning is a non-empty advisory message when Source==SourceGitChild.
	Warning string
	// Error is non-nil when detection cannot safely resolve a project.
	Error error
	// AvailableProjects is populated only when Error==ErrAmbiguousProject.
	AvailableProjects []string
	// Org is the optional grouping label from .engram/config.json's "org" field.
	// Only populated when Source==SourceConfig; empty means unset (#776).
	Org string

	// repositoryID is local Git evidence for implicit capture advisories.
	repositoryID string
}

// DetectProjectFull resolves the project for dir using a 6-case algorithm:
//
//  0. config     — nearest .engram/config.json inside the enclosing repo/root
//  1. git_remote — Git repo currently has origin: initialize an absent private binding from the remote name; otherwise reuse it
//  2. git_root   — Git repo currently has no origin: initialize an absent private binding from the root basename; otherwise reuse it
//  3. git_child  — cwd has exactly one git-repo child → resolve its canonical identity and auto-promote it
//  4. ambiguous  — cwd has multiple git-repo children → return ErrAmbiguousProject
//  5. dir_basename — none of the above → use filepath.Base(dir)
//
// DetectionOptions supplies local history only when establishing a Git binding.
// InspectOnly never initializes a binding; an unbound candidate is not authority.
type DetectionOptions struct {
	// Context optionally bounds an inspection and its Git subprocesses. Nil preserves ordinary detection.
	Context       context.Context
	HistoryLookup func(string) ([]string, error)
	InspectOnly   bool
	// RequireExplicitHomeProject opts captures into HOME descendant validation.
	RequireExplicitHomeProject bool
}

func DetectProjectFull(dir string) DetectionResult {
	return DetectProjectFullWithOptions(dir, DetectionOptions{})
}

func DetectProjectFullWithOptions(dir string, options DetectionOptions) DetectionResult {
	ctx := options.detectionContext()
	if err := ctx.Err(); err != nil {
		return DetectionResult{Error: err}
	}
	result := detectProjectFull(dir, options, DirectoryIdentity(dir))
	if err := ctx.Err(); err != nil {
		return DetectionResult{Error: err}
	}
	return result
}

func (options DetectionOptions) detectionContext() context.Context {
	if options.Context != nil {
		return options.Context
	}
	return context.Background()
}

func detectProjectFull(dir string, options DetectionOptions, historyDirectory string) DetectionResult {
	ctx := options.detectionContext()
	if err := ctx.Err(); err != nil {
		return DetectionResult{Error: err}
	}
	if dir == "" {
		dir = "."
	}
	// Guard against arg injection.
	if strings.HasPrefix(dir, "-") {
		dir = "./" + dir
	}

	// The requested directory's config wins regardless of the Git root.
	if res, ok := readConfigAt(configDirectory(dir)); ok {
		return res
	}

	inspection := inspectGitCheckoutRoot(ctx, dir)
	if res, ok := detectFromConfigContext(ctx, dir, inspection); ok {
		return res
	}

	// ── Cases 1 & 2: Git repository binding ─────────────────────────────
	if res, ok := detectFromGitBinding(dir, options, historyDirectory, inspection); ok {
		return res
	}

	// ── Cases 3 & 4: scan child directories ────────────────────────────
	children, timedOut := scanChildrenContext(ctx, dir)
	if err := ctx.Err(); err != nil {
		return DetectionResult{Error: err}
	}
	if timedOut {
		if options.InspectOnly && options.Context != nil {
			// A bounded client inspection cannot treat an incomplete scan as identity.
			return DetectionResult{Error: context.DeadlineExceeded}
		}
		// Ordinary callers retain the existing basename fallback.
		goto basename
	}
	switch len(children) {
	case 1:
		// Case 3: exactly one child repo — auto-promote.
		child := children[0]
		childResult := detectProjectFull(child, options, historyDirectory)
		if childResult.Error != nil {
			return childResult
		}
		return DetectionResult{
			Project:      childResult.Project,
			Source:       SourceGitChild,
			Path:         childResult.Path,
			Warning:      "auto-promoted child repository: " + childResult.Project,
			repositoryID: childResult.repositoryID,
		}
	default:
		if len(children) > 1 {
			// Case 4: multiple children → ambiguous.
			// The decision scan stops at two repos (REQ-306); enumerate the
			// full candidate list with a second bounded scan so recovery can
			// select any child. Fall back to the repos already found when the
			// extra scan is incomplete.
			choices := children
			if all, allTimedOut := scanChildReposContext(ctx, dir, maxAmbiguousProjectChoices); !allTimedOut && ctx.Err() == nil && len(all) >= len(children) {
				choices = all
			}
			names := make([]string, len(choices))
			for i, c := range choices {
				names[i] = normalizeAvailableProject(filepath.Base(c))
			}
			slices.Sort(names)
			absDir, _ := filepath.Abs(dir)
			// REQ-304: Project is empty on ambiguous (spec is authoritative).
			// Consumers retain the error rather than inventing a basename identity.
			// JW3: use SourceAmbiguous (not SourceDirBasename) to avoid misleading consumers.
			return DetectionResult{
				Project:           "",
				Source:            SourceAmbiguous,
				Path:              absDir,
				Error:             ErrAmbiguousProject,
				AvailableProjects: names,
			}
		}
	}

basename:
	// ── Case 5: dir_basename ─────────────────────────────────────────────
	absDir, _ := filepath.Abs(dir)
	return DetectionResult{
		Project: fallbackProjectName(dir),
		Source:  SourceDirBasename,
		Path:    absDir,
	}
}

// detectFromGitBinding preserves the first legacy Git-derived project label in
// the repository's shared Git metadata. The binding is private to a clone and
// shared by linked worktrees; mutable remotes are only consulted at creation.
func detectFromGitBinding(dir string, options DetectionOptions, historyDirectory string, inspection *gitInspection) (DetectionResult, bool) {
	ctx := options.detectionContext()
	if err := ctx.Err(); err != nil {
		return DetectionResult{Error: err}, true
	}
	var commonDir string
	if inspection != nil {
		commonDir = inspection.commonDir
	} else if options.Context == nil {
		commonDir = detectGitCommonDir(dir)
	} else {
		commonDir = detectGitCommonDirContext(ctx, dir)
	}
	if commonDir == "" {
		return DetectionResult{}, false
	}
	var root string
	if inspection != nil {
		if inspection.gitDir == commonDir {
			root = inspection.worktreeDir
		} else {
			root = repositoryRootFromCommonDir(commonDir)
		}
	} else {
		root = detectGitRootDirContext(ctx, dir)
	}
	if root == "" {
		return DetectionResult{
			Source: SourceGitRoot,
			Error:  fmt.Errorf("%w: cannot determine the repository root; configure project_name explicitly", ErrRepositoryBinding),
		}, true
	}

	if options.RequireExplicitHomeProject {
		if err := requireHomeProjectContext(ctx, dir, root); err != nil {
			return DetectionResult{Path: root, Error: err}, true
		}
	}

	legacyProject := normalize(filepath.Base(root))
	source := SourceGitRoot
	var remote string
	if options.Context == nil {
		remote = detectFromGitRemote(dir)
	} else {
		remote = detectFromGitRemoteContext(ctx, dir)
	}
	if remote != "" {
		// A remote that yields no usable project name must not replace the
		// git-root identity with the "unknown" sentinel.
		if named := normalize(remote); named != "unknown" {
			legacyProject = named
			source = SourceGitRemote
		}
	}
	binding, err := readRepositoryBinding(commonDir)
	if errors.Is(err, os.ErrNotExist) {
		if options.HistoryLookup != nil {
			history, lookupErr := options.HistoryLookup(historyDirectory)
			if lookupErr != nil {
				return DetectionResult{Source: source, Path: root, Error: fmt.Errorf("%w: %v", ErrProjectHistoryUnavailable, lookupErr)}, true
			}
			for _, previous := range history {
				if previous != legacyProject {
					choices := append([]string{legacyProject}, history...)
					slices.Sort(choices)
					return DetectionResult{Source: source, Path: root, AvailableProjects: slices.Compact(choices), Error: &ProjectTransitionError{Candidate: legacyProject, HistoricalProjects: history}}, true
				}
			}
		}
		if options.InspectOnly {
			return DetectionResult{Project: legacyProject, Source: SourceUnboundGit, Path: root}, true
		}
		// The history lookup is a snapshot, not a transaction across stores and
		// Git metadata. Atomic publication still accepts an established winner.
		if err := ctx.Err(); err != nil {
			return DetectionResult{Error: err}, true
		}
		binding, err = loadOrCreateRepositoryBinding(commonDir, legacyProject)
	}
	if err != nil {
		return DetectionResult{Source: source, Path: root, Error: err}, true
	}
	return DetectionResult{Project: binding.Project, Source: source, Path: root, repositoryID: binding.ID}, true
}

// requireHomeProject runs before history lookup or private binding publication.
// Query only the requested subtree; an unreadable index is not an empty index.
func requireHomeProjectContext(parent context.Context, dir, root string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("cannot determine HOME for project selection: %w", err)
	}
	home = DirectoryIdentity(home)
	if DirectoryIdentity(root) != home {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	// Linked worktrees retain their own checkout boundary, even when their
	// shared identity root is HOME. Failure to establish it must fail closed.
	checkout, err := command.NewContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("cannot verify HOME checkout for project selection: %w", err)
	}
	if DirectoryIdentity(strings.TrimSpace(string(checkout))) != home {
		return nil
	}
	cwd := DirectoryIdentity(dir)
	relative, err := filepath.Rel(home, cwd)
	if err != nil {
		return fmt.Errorf("cannot compare HOME project directory: %w", err)
	}
	if relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return nil
	}
	// '.' is relative to -C's cwd and cannot interpret directory-name globbing.
	cmd := command.NewContext(ctx, "git", "-C", dir, "ls-files", "--cached", "-z", "--", ".")
	tracked, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("cannot verify tracked files for HOME project selection; configure project_name explicitly: %w", err)
	}
	if len(tracked) == 0 {
		return ErrExplicitProjectRequired
	}
	return nil
}

type configFile struct {
	ProjectName string `json:"project_name"`
	// Org is a free-text grouping axis orthogonal to scope (#776). Unlike
	// ProjectName it has no canonicalization beyond trimming whitespace.
	Org string `json:"org"`
}

func configDirectory(dir string) string {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = dir
	}
	return canonicalizePath(absDir)
}

func detectFromConfigContext(ctx context.Context, dir string, inspection *gitInspection) (DetectionResult, bool) {
	if err := ctx.Err(); err != nil {
		return DetectionResult{Error: err}, true
	}
	absDir := configDirectory(dir)
	// Project config is a project/repo lock, not a global ancestor setting. When
	// cwd is inside git, walk upward only within the enclosing repository so a
	// nearest subproject .engram/config.json can override the repo root without
	// letting ~/.engram/config.json leak into nested workspaces under $HOME.
	var worktreeRoot string
	if inspection != nil {
		worktreeRoot = inspection.worktreeDir
	} else {
		worktreeRoot = detectGitWorktreeDirContext(ctx, absDir)
	}
	if worktreeRoot = canonicalizePath(worktreeRoot); worktreeRoot != "" {
		return readNearestConfigAtOrBelowContext(ctx, absDir, worktreeRoot)
	}

	// Outside git, accept only the current directory's config. Do not walk to
	// arbitrary parents such as $HOME.
	return readConfigAt(absDir)
}

func readNearestConfigAtOrBelowContext(ctx context.Context, startDir, stopDir string) (DetectionResult, bool) {
	current := filepath.Clean(startDir)
	stop := filepath.Clean(stopDir)

	for {
		if err := ctx.Err(); err != nil {
			return DetectionResult{Error: err}, true
		}
		if res, ok := readConfigAt(current); ok {
			return res, true
		}
		if current == stop {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}

	return DetectionResult{}, false
}

func readConfigAt(projectDir string) (DetectionResult, bool) {
	return readConfigAtWithReader(projectDir, os.ReadFile)
}

func readConfigAtWithReader(projectDir string, readFile func(string) ([]byte, error)) (DetectionResult, bool) {
	configPath := filepath.Join(projectDir, ".engram", "config.json")
	data, err := readFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DetectionResult{}, false
		}
		return DetectionResult{Source: SourceConfig, Path: projectDir, Error: &configReadError{cause: err}}, true
	}

	var cfg configFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return invalidConfigResult(projectDir, fmt.Errorf("parse %s: %w", configPath, err)), true
	}
	projectName, err := normalizeConfigProjectName(cfg.ProjectName)
	if err != nil {
		return invalidConfigResult(projectDir, err), true
	}
	return DetectionResult{Project: projectName, Source: SourceConfig, Path: projectDir, Org: strings.TrimSpace(cfg.Org)}, true
}

// configReadError distinguishes unreadable configuration from invalid content
// while retaining the write-lock identity consumed by existing callers.
type configReadError struct {
	cause error
}

func (e *configReadError) Error() string {
	return "cannot read .engram/config.json: " + e.cause.Error()
}

func (e *configReadError) Is(target error) bool { return target == ErrInvalidConfig }
func (e *configReadError) Unwrap() error        { return e.cause }

func invalidConfigResult(path string, err error) DetectionResult {
	return DetectionResult{
		Project: "",
		Source:  SourceConfig,
		Path:    path,
		Error:   fmt.Errorf("%w: %v", ErrInvalidConfig, err),
	}
}

func canonicalizePath(path string) string {
	if path == "" {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(resolved)
}

// RuntimeWorktreeDirectory returns the stable directory identity for runtime
// session binding. Unlike DetectProjectFull's Path, linked worktrees retain
// their individual checkout roots while their project identity may remain
// shared with the primary checkout.
func RuntimeWorktreeDirectory(dir string) string {
	return RuntimeWorktreeDirectoryContext(context.Background(), dir)
}

// RuntimeWorktreeDirectoryContext lets callers cancel Git checkout detection.
func RuntimeWorktreeDirectoryContext(ctx context.Context, dir string) string {
	resolved, _ := InspectRuntimeWorktreeDirectory(ctx, dir)
	return resolved
}

// InspectRuntimeWorktreeDirectory reports whether Git identified the checkout
// root. On failure, it returns the canonical input directory instead.
func InspectRuntimeWorktreeDirectory(ctx context.Context, dir string) (string, bool) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = "."
	}
	if absolute, err := filepath.Abs(dir); err == nil {
		dir = absolute
	}
	if worktreeRoot := detectGitWorktreeDirContext(ctx, dir); worktreeRoot != "" {
		return runtimeCanonicalizePath(worktreeRoot), true
	}
	return runtimeCanonicalizePath(dir), false
}

// DirectoryIdentity compares exact directories without promoting them to a
// repository root. Historical subdirectories and worktrees remain distinct.
func DirectoryIdentity(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	return runtimeCanonicalizePath(path)
}

func runtimeCanonicalizePath(path string) string {
	path = canonicalizePath(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func normalizeConfigProjectName(projectName string) (string, error) {
	trimmed := strings.TrimSpace(projectName)
	if trimmed == "" {
		return "", fmt.Errorf("%w: project_name is required", ErrInvalidConfig)
	}
	if strings.ContainsAny(trimmed, `/\\`) {
		return "", fmt.Errorf("%w: project_name must be a name, not a path", ErrInvalidConfig)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: project_name contains control characters", ErrInvalidConfig)
		}
	}
	return normalize(trimmed), nil
}

// detectGitRootDir returns the canonical repository root for dir, or "" if it is
// not in a repository. Linked worktrees share this root with their primary checkout.
func detectGitRootDir(dir string) string {
	return detectGitRootDirContext(context.Background(), dir)
}

func detectGitRootDirContext(parent context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()

	commonDir := gitRevParsePath(ctx, dir, "--git-common-dir")
	if commonDir == "" {
		return ""
	}

	worktreeDir := gitRevParsePath(ctx, dir, "--show-toplevel")
	if worktreeDir != "" {
		// Ordinary repositories and submodules have the same git and common
		// directories, so their checkout root is authoritative. A linked
		// worktree has a per-worktree git directory and must retain the shared
		// primary root derived from git-common-dir.
		if gitDir := gitRevParsePath(ctx, dir, "--git-dir"); gitDir == commonDir {
			return worktreeDir
		}
	}
	return repositoryRootFromCommonDir(commonDir)
}

func detectGitCommonDir(dir string) string {
	return detectGitCommonDirContext(context.Background(), dir)
}

func detectGitCommonDirContext(parent context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	return gitRevParsePath(ctx, dir, "--git-common-dir")
}

func gitRevParsePath(ctx context.Context, dir, argument string) string {
	cmd := command.NewContext(ctx, "git", "-C", dir, "rev-parse", argument)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return ""
	}
	return absoluteGitPath(dir, path)
}

// absoluteGitPath resolves a rev-parse path the way --path-format=absolute does
// (Git 2.31+): relative output is relative to dir, and the result is the real
// path. Older Git lacks the option, so the conversion happens here instead.
func absoluteGitPath(dir, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	return canonicalizePath(path)
}

func repositoryRootFromCommonDir(commonDir string) string {
	if filepath.Base(commonDir) == ".git" {
		return filepath.Dir(commonDir)
	}
	return strings.TrimSuffix(commonDir, ".git")
}

// detectGitWorktreeDirContext returns the current checkout root for dir. Config files
// are scoped to that checkout rather than the shared repository identity root.
func detectGitWorktreeDirContext(parent context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()

	cmd := command.NewContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// scanChildrenContext scans dir at depth=1 for git repositories, skipping noise dirs,
// hidden dirs, enforcing a 200ms timeout, and
// short-circuiting as soon as more than one repository is found.
// Returns the list of found git-repo paths and a boolean indicating timeout.
func scanChildrenContext(ctx context.Context, dir string) (repos []string, timedOut bool) {
	return scanChildReposContext(ctx, dir, 2)
}

// scanChildReposContext is scanChildrenContext with a configurable limit: it
// stops as soon as limit repositories are found.
func scanChildReposContext(ctx context.Context, dir string, limit int) (repos []string, timedOut bool) {
	deadline := childScanNow().Add(childScanTimeout)
	directory, err := os.Open(dir)
	if err != nil {
		return nil, false
	}
	defer directory.Close()
	if ctx.Err() != nil || childScanNow().After(deadline) {
		return nil, true
	}

	for {
		// Check before each bounded read. os.ReadDir materializes the whole
		// directory before this loop can enforce the deadline.
		if ctx.Err() != nil || childScanNow().After(deadline) {
			return repos, true
		}
		entries, readErr := childScanReadDir(directory, 1)
		if errors.Is(readErr, io.EOF) {
			return repos, false
		}
		if readErr != nil {
			return repos, false
		}
		if ctx.Err() != nil || childScanNow().After(deadline) {
			return repos, true
		}
		if len(entries) == 0 {
			return repos, false
		}
		entry := entries[0]
		if !IsProjectChildDirectory(entry) {
			continue
		}
		childPath := filepath.Join(dir, entry.Name())
		// Check if this child is a git repo (has a .git entry).
		gitPath := filepath.Join(childPath, ".git")
		if _, err := os.Stat(gitPath); err == nil {
			if ctx.Err() != nil || childScanNow().After(deadline) {
				return repos, true
			}
			repos = append(repos, childPath)
			// Short-circuit once the limit is reached.
			if len(repos) >= limit {
				return repos, false
			}
		}
	}
}

// IsProjectChildDirectory reports whether child repository discovery considers
// this entry. A matching directory must still have a Git marker.
func IsProjectChildDirectory(entry os.DirEntry) bool {
	return entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") && !noiseSet[entry.Name()]
}

// AmbiguousGitChildProjectCollisions checks the requested storage label after
// discovery already found an ambiguous parent. The detection decision stops at
// two roots and the ambiguous candidate list is enumerated up to
// maxAmbiguousProjectChoices, so this check still covers names beyond that cap.
// A write may need to account for an unlisted sibling
// with the same normalized name, so inspect Git metadata only for names
// that could collide with the requested label.
func AmbiguousGitChildProjectCollisions(dir, normalized string) ([]string, error) {
	parent, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()

	var colliding []string
	for {
		entries, err := parent.ReadDir(32)
		for _, entry := range entries {
			if !IsProjectChildDirectory(entry) {
				continue
			}
			candidate := normalizeAvailableProject(entry.Name())
			if CanonicalizeProjectName(candidate) != normalized {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, entry.Name(), ".git")); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, err
			}
			colliding = append(colliding, candidate)
			if len(colliding) == 2 {
				slices.Sort(colliding)
				return colliding, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// normalize applies the shared canonical project name rules and maps empty or
// path-like values to unknown so basename detection always returns a valid name.
func normalize(name string) string {
	n := CanonicalizeProjectName(name)
	if n == "" || strings.ContainsAny(n, `/\\`) {
		return "unknown"
	}
	return n
}

// normalizeAvailableProject preserves the exact separator form of an ambiguous
// child choice so downstream resolution can distinguish collisions.
func normalizeAvailableProject(name string) string {
	n := strings.TrimSpace(strings.ToLower(name))
	if n == "" || strings.ContainsAny(n, `/\\`) {
		return "unknown"
	}
	return n
}

func fallbackProjectName(dir string) string {
	base := filepath.Base(dir)
	if base == "" || base == "." {
		return "unknown"
	}
	return normalize(base)
}

// detectFromGitRemote attempts to determine the project name from the git
// remote "origin" URL. Returns empty string if git is unavailable, the
// directory is not a repo, or there is no origin remote.
func detectFromGitRemote(dir string) string {
	return detectFromGitRemoteContext(context.Background(), dir)
}

func detectFromGitRemoteContext(parent context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()

	cmd := command.NewContext(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	url := strings.TrimSpace(string(out))
	return extractRepoName(url)
}

// extractRepoName parses a git remote URL and returns just the repository name.
//
// Supported URL formats:
//   - SSH:   git@github.com:user/repo.git
//   - HTTPS: https://github.com/user/repo.git
//   - Local: C:\repos\repo.git or /srv/git/repo.git
//   - Either with or without the trailing .git suffix
func extractRepoName(url string) string {
	// Strip trailing .git suffix
	url = strings.TrimSuffix(url, ".git")

	// Split on "/", ":", and "\\" to handle SSH, HTTPS, and Windows paths uniformly
	parts := strings.FieldsFunc(url, func(r rune) bool {
		return r == '/' || r == ':' || r == '\\'
	})
	if len(parts) == 0 {
		return ""
	}
	name := parts[len(parts)-1]
	return strings.TrimSpace(name)
}
