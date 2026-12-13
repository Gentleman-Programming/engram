package setup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMCPOnlyFileRegistrations(t *testing.T) {
	command := filepath.Join(t.TempDir(), "directory with spaces", "engram.exe")
	quoted, _ := json.Marshal(command)
	local := func(profile string) string {
		return `{"type":"local","enabled":true,"command":[` + string(quoted) + `,"mcp","--tools=` + profile + `"]}`
	}
	for _, host := range []struct {
		name                                                    string
		ensure                                                  func(string, string) (string, error)
		unrelated, agent, custom, malformed, conflict, disabled string
	}{
		{"codex", ensureCodexMCPOnly, "\ufeff# keep\nmodel_instructions_file = 'keep.md'\n", formatCodexEngramBlock(command, "--tools=agent"), formatCodexEngramBlock(command, "--tools=mem_save,mem_search"), "bad = bare\n", "[mcp_servers.engram]\nurl = 'https://example.test'\n", formatCodexEngramBlock(command, "--tools=agent") + "\nenabled = false\n"},
		{"opencode", ensureOpenCodeMCPOnly, "\ufeff{\n// keep this comment\n\"mcp\":{\"servers\":{\"other\":{\"type\":\"remote\"}}},\n\"plugin\":[\"keep\"]\n}", "{\"mcp\":{\"engram\":" + local("agent") + "}}", "{\"mcp\":{\"servers\":{\"engram\":" + local("mem_save,mem_search") + "}}}", "{\"mcp\":{", "{\"mcp\":{\"engram\":{\"type\":\"remote\"}}}", "{\"mcp\":{\"engram\":" + strings.Replace(local("agent"), "true", "false", 1) + "}}"},
	} {
		for _, tc := range []struct {
			name, input, want string
			fail              bool
		}{
			{"absent", "", "core", false}, {"unrelated", host.unrelated, "core", false},
			{"agent", host.agent, "agent", false}, {"custom", host.custom, "mem_save,mem_search", false},
			{"malformed", host.malformed, "", true}, {"conflict", host.conflict, "", true}, {"disabled", host.disabled, "", true},
		} {
			t.Run(host.name+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "config")
				if tc.input != "" {
					if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
						t.Fatal(err)
					}
				}
				message, err := host.ensure(path, command)
				if (err != nil) != tc.fail || !strings.Contains(message, tc.want) {
					t.Fatalf("message=%q err=%v", message, err)
				}
				first, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if tc.fail || tc.name == "agent" || tc.name == "custom" {
					if string(first) != tc.input {
						t.Fatal("existing entry changed")
					}
				} else if !strings.Contains(string(first), "--tools=core") {
					t.Fatalf("missing core entry: %s", first)
				}
				if tc.name == "unrelated" && (!strings.HasPrefix(string(first), "\ufeff") || !strings.Contains(string(first), "keep")) {
					t.Fatalf("unrelated settings lost: %s", first)
				}
				if !tc.fail {
					if msg, err := host.ensure(path, command); err != nil || !strings.Contains(msg, "Retained") {
						t.Fatalf("repeat: %q %v", msg, err)
					}
					second, err := os.ReadFile(path)
					if err != nil || string(first) != string(second) {
						t.Fatalf("second run wrote config: %v", err)
					}
				}
				files, err := os.ReadDir(dir)
				if err != nil || len(files) != 1 {
					t.Fatalf("unexpected config files: %v %v", files, err)
				}
			})
		}
	}
}

func TestClaudeMCPOnlyRegistration(t *testing.T) {
	for _, name := range []string{"absent", "unrelated", "agent", "custom", "malformed", "duplicate", "remote", "unrecognized", "disabled", "unverified add"} {
		t.Run(name, func(t *testing.T) {
			resetSetupSeams(t)
			home := useTestHome(t)
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			path := filepath.Join(home, ".claude.json")
			command := filepath.Join(home, "bin with spaces", "engram.exe")
			osExecutable = func() (string, error) { return command, nil }
			lookPathFn = func(string) (string, error) { return "claude", nil }
			entry := func(flag string) string {
				return fmt.Sprintf(`{"type":"stdio","command":%q,"args":["mcp",%q]}`, command, flag)
			}
			config := func(server string) string {
				return `{"preserve":true,"mcpServers":{"other":{"type":"sse","url":"https://example.test"},"engram":` + server + `}}`
			}
			cases := map[string]string{
				"unrelated": `{"preserve":true,"mcpServers":{"other":{"type":"sse","url":"https://example.test"}}}`,
				"agent":     config(entry("--tools=agent")), "custom": config(entry("--tools=mem_save,mem_search")),
				"malformed": `{"mcpServers":`, "duplicate": `{"mcpServers":{},"mcpServers":{}}`,
				"remote":       config(`{"type":"sse","url":"https://example.test"}`),
				"unrecognized": config(`{"command":"unknown","args":["mcp","--tools=core"]}`),
				"disabled":     strings.Replace(config(entry("--tools=agent")), `"preserve":true`, `"disabledMcpServers":["engram"]`, 1),
			}
			original := cases[name]
			if original != "" {
				if err := os.WriteFile(path, []byte(original), 0600); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			runner := func(bin string, args ...string) ([]byte, error) {
				calls++
				if bin != "claude" || !slices.Equal(args, []string{"mcp", "add", "--transport", "stdio", "--scope", "user", "engram", "--", command, "mcp", "--tools=core"}) {
					t.Fatalf("unexpected command: %s %v", bin, args)
				}
				if name == "unverified add" {
					return nil, nil
				}
				return nil, os.WriteFile(path, []byte(config(entry("--tools=core"))), 0600)
			}
			msg, err := ensureClaudeCodeMCPOnly(runner)
			switch name {
			case "absent", "unrelated":
				if err != nil || calls != 1 || !strings.Contains(msg, "core") {
					t.Fatalf("%q %v calls=%d", msg, err, calls)
				}
				first, err := os.ReadFile(path)
				if err != nil || !strings.Contains(string(first), `"other"`) {
					t.Fatalf("missing other server: %v", err)
				}
				if _, err := ensureClaudeCodeMCPOnly(runner); err != nil || calls != 1 {
					t.Fatalf("repeat: %v calls=%d", err, calls)
				}
				second, err := os.ReadFile(path)
				if err != nil || string(first) != string(second) {
					t.Fatalf("repeat changed file: %v", err)
				}
			case "agent", "custom":
				if err != nil || calls != 0 || !strings.Contains(msg, "Retained") {
					t.Fatalf("%q %v calls=%d", msg, err, calls)
				}
			case "unverified add":
				if err == nil || calls != 1 {
					t.Fatalf("unverified add: %v calls=%d", err, calls)
				}
			default:
				if err == nil || calls != 0 {
					t.Fatalf("expected refusal: %v calls=%d", err, calls)
				}
			}
			if original != "" && name != "unrelated" {
				after, err := os.ReadFile(path)
				if err != nil || string(after) != original {
					t.Fatalf("existing file changed: %v", err)
				}
			}
		})
	}
}
