package setup

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/mod/module"
)

// binaryVersion is the version of the running engram binary. cmd/engram sets
// it from its ldflags-injected version before running setup; "dev" (the
// default) means an untagged local build.
var binaryVersion = "dev"

// SetBinaryVersion records the running binary's version so setup can install
// the Codex plugin from the matching release tag instead of main.
func SetBinaryVersion(v string) {
	binaryVersion = strings.TrimSpace(v)
}

// releaseVersionPattern matches goreleaser's {{.Version}} for a tagged build
// (the tag without its leading "v"), including pre-releases such as 3.8.0-rc.1.
var releaseVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// codexMarketplaceRef returns the git ref the Codex plugin marketplace should
// track. A release binary gets the plugin from its own tag, so the hook scripts
// match the binary subcommands and profiles they call. Untagged builds keep
// tracking main, including `go install` builds of an untagged commit, whose
// Go pseudo-version (for example 3.7.3-0.20261213120000-abcdefabcdef) looks
// like a pre-release but names no tag.
func codexMarketplaceRef() string {
	v := strings.TrimPrefix(binaryVersion, "v")
	if releaseVersionPattern.MatchString(v) && !module.IsPseudoVersion("v"+v) {
		return "v" + v
	}
	return "main"
}

// codexMarketplaceEntry is the [marketplaces.engram] table Codex writes.
type codexMarketplaceEntry struct {
	SourceType string `toml:"source_type"`
	Source     string `toml:"source"`
	Ref        string `toml:"ref"`
}

// readCodexEngramMarketplace returns the configured engram marketplace, if any.
// A missing or unparsable config reports no entry; Codex itself owns that file.
func readCodexEngramMarketplace(configPath string) (codexMarketplaceEntry, bool) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return codexMarketplaceEntry{}, false
	}
	_, body := splitCodexBOM(string(raw))
	var cfg struct {
		Marketplaces map[string]codexMarketplaceEntry `toml:"marketplaces"`
	}
	if toml.Unmarshal([]byte(body), &cfg) != nil {
		return codexMarketplaceEntry{}, false
	}
	entry, ok := cfg.Marketplaces["engram"]
	return entry, ok
}

// isUpstreamCodexMarketplace reports whether entry is the canonical GitHub
// source that setup itself adds (as opposed to a fork or a local pin).
func isUpstreamCodexMarketplace(entry codexMarketplaceEntry) bool {
	if entry.SourceType != "" && entry.SourceType != "git" {
		return false
	}
	src := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(entry.Source), "/"), ".git")
	src = strings.TrimPrefix(src, "https://github.com/")
	return strings.EqualFold(src, codexMarketplace)
}

// ensureCodexMarketplace adds the engram marketplace at ref. If setup added it
// earlier at a different ref (for example main), it is re-pointed: Codex
// refuses to add an existing marketplace from a different source, so it is
// removed first. Removal keeps the installed plugin and its enablement. A
// marketplace from any other source (a fork or a local pin) is the user's
// choice and is left untouched.
func ensureCodexMarketplace(codexBin, configPath, ref string) error {
	if entry, ok := readCodexEngramMarketplace(configPath); ok {
		if !isUpstreamCodexMarketplace(entry) {
			return nil
		}
		if entry.Ref != ref {
			out, err := runCommand(codexBin, "plugin", "marketplace", "remove", "engram")
			if err != nil {
				return fmt.Errorf("codex plugin marketplace remove failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
			}
		}
	}

	addOut, err := runCommand(codexBin, "plugin", "marketplace", "add", codexMarketplace, "--ref", ref)
	addOutputStr := strings.TrimSpace(string(addOut))
	if err != nil && !strings.Contains(strings.ToLower(addOutputStr), "already") {
		return fmt.Errorf("codex plugin marketplace add failed: %w (output: %s)", err, addOutputStr)
	}
	return nil
}
