package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withBinaryVersion(t *testing.T, v string) {
	t.Helper()
	old := binaryVersion
	SetBinaryVersion(v)
	t.Cleanup(func() { binaryVersion = old })
}

func TestCodexMarketplaceRef(t *testing.T) {
	cases := map[string]string{
		"dev":          "main",
		"":             "main",
		"3.7.2":        "v3.7.2",
		"v3.7.2":       "v3.7.2",
		"3.8.0-rc.1":   "v3.8.0-rc.1",
		"3.7.2-dirty+": "main",
		"abc1234":      "main",
		// Go pseudo-versions from `go install` of an untagged commit.
		"3.7.3-0.20261213120000-abcdefabcdef":      "main",
		"v3.7.3-0.20261213120000-abcdefabcdef":     "main",
		"3.8.0-rc.1.0.20261213120000-abcdefabcdef": "main",
		"0.0.0-20261213120000-abcdefabcdef":        "main",
	}
	for in, want := range cases {
		withBinaryVersion(t, in)
		if got := codexMarketplaceRef(); got != want {
			t.Errorf("codexMarketplaceRef() for version %q = %q, want %q", in, got, want)
		}
	}
}

// codexSetupHarness installs fake codex commands and returns the recorded
// invocations (without the binary path).
func codexSetupHarness(t *testing.T) *[][]string {
	t.Helper()
	resetSetupSeams(t)
	useIsolatedProfile(t)
	var commands [][]string
	lookPathFn = func(file string) (string, error) {
		if file == "codex" {
			return "/usr/local/bin/codex", nil
		}
		return "", errors.New("not found")
	}
	runCommand = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, args)
		return []byte("ok"), nil
	}
	return &commands
}

func writeCodexMarketplaceConfig(t *testing.T, body string) {
	t.Helper()
	path := codexConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func joined(commands [][]string) []string {
	out := make([]string, 0, len(commands))
	for _, c := range commands {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func containsCommand(commands [][]string, want string) bool {
	for _, c := range joined(commands) {
		if c == want {
			return true
		}
	}
	return false
}

func TestInstallCodexPinsMarketplaceToReleaseTag(t *testing.T) {
	commands := codexSetupHarness(t)
	withBinaryVersion(t, "3.7.2")

	if _, err := Install("codex"); err != nil {
		t.Fatalf("Install(codex) failed: %v", err)
	}
	if !containsCommand(*commands, "plugin marketplace add "+codexMarketplace+" --ref v3.7.2") {
		t.Fatalf("expected marketplace add at the release tag, got %v", joined(*commands))
	}
	if containsCommand(*commands, "plugin marketplace remove engram") {
		t.Fatalf("fresh install must not remove a marketplace, got %v", joined(*commands))
	}
	if !containsCommand(*commands, "plugin add engram@engram") {
		t.Fatalf("expected plugin add, got %v", joined(*commands))
	}
}

func TestInstallCodexRepointsSetupMarketplaceFromMain(t *testing.T) {
	commands := codexSetupHarness(t)
	withBinaryVersion(t, "3.7.2")
	writeCodexMarketplaceConfig(t, "[marketplaces.engram]\nsource_type = \"git\"\nsource = \"https://github.com/Gentleman-Programming/engram.git\"\nref = \"main\"\n")

	if _, err := Install("codex"); err != nil {
		t.Fatalf("Install(codex) failed: %v", err)
	}
	got := joined(*commands)
	removeAt, addAt := -1, -1
	for i, c := range got {
		switch c {
		case "plugin marketplace remove engram":
			removeAt = i
		case "plugin marketplace add " + codexMarketplace + " --ref v3.7.2":
			addAt = i
		}
	}
	if removeAt < 0 || addAt < 0 || removeAt > addAt {
		t.Fatalf("expected remove then add at the release tag, got %v", got)
	}
}

func TestInstallCodexRepointFailures(t *testing.T) {
	const mainConfig = "[marketplaces.engram]\nsource_type = \"git\"\nsource = \"https://github.com/Gentleman-Programming/engram.git\"\nref = \"main\"\n"
	addCmd := "plugin marketplace add " + codexMarketplace + " --ref v3.7.2"

	for name, failing := range map[string]string{
		"remove fails": "plugin marketplace remove engram",
		"re-add fails": addCmd,
	} {
		t.Run(name, func(t *testing.T) {
			commands := codexSetupHarness(t)
			withBinaryVersion(t, "3.7.2")
			writeCodexMarketplaceConfig(t, mainConfig)
			runCommand = func(_ string, args ...string) ([]byte, error) {
				*commands = append(*commands, args)
				if strings.Join(args, " ") == failing {
					return []byte("boom"), errors.New("exit status 1")
				}
				return []byte("ok"), nil
			}

			_, err := Install("codex")
			if err == nil {
				t.Fatalf("expected Install(codex) to fail, got commands %v", joined(*commands))
			}
			if !strings.Contains(err.Error(), "codex plugin marketplace add "+codexMarketplace+" --ref v3.7.2") {
				t.Fatalf("expected recovery hint with the release tag, got %v", err)
			}
			if containsCommand(*commands, "plugin add engram@engram") {
				t.Fatalf("plugin add must not run after a marketplace failure, got %v", joined(*commands))
			}
			if failing != addCmd && containsCommand(*commands, addCmd) {
				t.Fatalf("marketplace add must not run after a failed remove, got %v", joined(*commands))
			}
		})
	}
}

func TestInstallCodexKeepsMatchingMarketplace(t *testing.T) {
	commands := codexSetupHarness(t)
	withBinaryVersion(t, "3.7.2")
	writeCodexMarketplaceConfig(t, "[marketplaces.engram]\nsource_type = \"git\"\nsource = \"https://github.com/Gentleman-Programming/engram.git\"\nref = \"v3.7.2\"\n")

	if _, err := Install("codex"); err != nil {
		t.Fatalf("Install(codex) failed: %v", err)
	}
	if containsCommand(*commands, "plugin marketplace remove engram") {
		t.Fatalf("matching marketplace must not be removed, got %v", joined(*commands))
	}
	if !containsCommand(*commands, "plugin marketplace add "+codexMarketplace+" --ref v3.7.2") {
		t.Fatalf("expected idempotent marketplace add, got %v", joined(*commands))
	}
}

func TestInstallCodexLeavesLocalOrForkMarketplace(t *testing.T) {
	for name, body := range map[string]string{
		"local": "[marketplaces.engram]\nsource_type = \"local\"\nsource = \"/opt/engram-codex/marketplace\"\n",
		"fork":  "[marketplaces.engram]\nsource_type = \"git\"\nsource = \"https://github.com/someone/engram.git\"\nref = \"main\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			commands := codexSetupHarness(t)
			withBinaryVersion(t, "3.7.2")
			writeCodexMarketplaceConfig(t, body)

			if _, err := Install("codex"); err != nil {
				t.Fatalf("Install(codex) failed: %v", err)
			}
			for _, c := range joined(*commands) {
				if strings.HasPrefix(c, "plugin marketplace ") {
					t.Fatalf("user-chosen marketplace must be left alone, got %v", joined(*commands))
				}
			}
			if !containsCommand(*commands, "plugin add engram@engram") {
				t.Fatalf("expected plugin add from the configured marketplace, got %v", joined(*commands))
			}
		})
	}
}

func TestInstallCodexRecoveryNamesReleaseTag(t *testing.T) {
	resetSetupSeams(t)
	useIsolatedProfile(t)
	withBinaryVersion(t, "3.7.2")
	lookPathFn = func(string) (string, error) { return "", errors.New("not found") }

	_, err := Install("codex")
	if err == nil || !strings.Contains(err.Error(), "codex plugin marketplace add "+codexMarketplace+" --ref v3.7.2") {
		t.Fatalf("expected recovery hint with the release tag, got %v", err)
	}
}
