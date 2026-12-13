package setup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const coreMCPFlag = "--tools=core"

// EnsureMCPOnly registers Engram without running the agent installer.
func EnsureMCPOnly(agent string) (string, error) {
	switch agent {
	case "claude-code":
		return ensureClaudeCodeMCPOnly(runCommand)
	case "codex":
		command, err := codexEngramCommand()
		if err != nil {
			return "", err
		}
		return ensureCodexMCPOnly(codexConfigPath(), command)
	case "opencode":
		command, err := resolveAbsoluteEngramCommand()
		if err != nil {
			return "", err
		}
		return ensureOpenCodeMCPOnly(openCodeConfigPath(), command)
	default:
		return "", fmt.Errorf("--mcp-only requires claude-code, codex or opencode")
	}
}

func retainedMCP(command, expected string, args []string) (string, error) {
	if (command != expected && command != "engram") || len(args) == 0 || args[0] != "mcp" {
		return "", fmt.Errorf("expected a local Engram stdio command")
	}
	selection := "standalone defaults"
	for i := 1; i < len(args); i++ {
		flag, value, assigned := strings.Cut(args[i], "=")
		if flag != "--tools" && flag != "--project" {
			return "", fmt.Errorf("unrecognized Engram MCP argument %q", args[i])
		}
		if !assigned {
			i++
			if i == len(args) || strings.HasPrefix(args[i], "--") {
				return "", fmt.Errorf("missing value for %s", flag)
			}
			value = args[i]
		}
		if flag == "--tools" {
			selection = value
		} else if strings.TrimSpace(value) == "" {
			return "", fmt.Errorf("missing value for --project")
		}
	}
	if strings.TrimSpace(selection) == "" {
		selection = "standalone defaults"
	}
	return fmt.Sprintf("Retained existing Engram MCP registration (%s).", selection), nil
}

func mcpOnlyConflict(path string, err error) (string, error) {
	return "", fmt.Errorf("Engram MCP registration in %s: %w; review the configuration manually", path, err)
}

func writeMCPOnly(path string, data []byte) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("MCP configuration path must be absolute: %q", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	if err := writeFileFn(path, data, 0644); err != nil {
		return "", err
	}
	return "Registered Engram MCP with the core profile.", nil
}

func ensureCodexMCPOnly(path, command string) (string, error) {
	if !isAbsoluteCodexCommand(command) {
		return "", fmt.Errorf("resolve absolute Engram command: %q", command)
	}
	data, err := readFileFn(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	bom, content := splitCodexBOM(string(data))
	var cfg struct {
		Servers map[string]any `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal([]byte(content), &cfg); err != nil {
		return mcpOnlyConflict(path, err)
	}
	if existing, ok := cfg.Servers["engram"]; ok {
		fields, ok := existing.(map[string]any)
		if !ok {
			return mcpOnlyConflict(path, fmt.Errorf("expected an Engram table"))
		}
		if err := validateStdioFields(fields); err != nil {
			return mcpOnlyConflict(path, err)
		}
		cmd, _ := fields["command"].(string)
		args, err := stringMCPArgs(fields["args"])
		if err != nil {
			return mcpOnlyConflict(path, err)
		}
		message, err := retainedMCP(cmd, command, args)
		if err != nil {
			return mcpOnlyConflict(path, err)
		}
		return message, nil
	}
	eol := codexLineEnding(content)
	block := formatCodexEngramBlock(command, coreMCPFlag)
	updated := content + eol + strings.ReplaceAll(block, "\n", eol) + eol
	if err := toml.Unmarshal([]byte(updated), &cfg); err != nil {
		return mcpOnlyConflict(path, err)
	}
	return writeMCPOnly(path, []byte(bom+updated))
}

func stringMCPArgs(value any) ([]string, error) {
	values, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("expected a string array for Engram arguments")
	}
	args := make([]string, 0, len(values))
	for _, item := range values {
		arg, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("expected a string for each Engram argument")
		}
		args = append(args, arg)
	}
	return args, nil
}

func validateStdioFields(fields map[string]any) error {
	if value, exists := fields["enabled"]; exists && value != true {
		return fmt.Errorf("Engram server is disabled or has an invalid enabled setting")
	}
	if _, exists := fields["url"]; exists {
		return fmt.Errorf("Engram server has a remote URL")
	}
	if value, exists := fields["type"]; exists && value != "stdio" {
		return fmt.Errorf("Engram server is not stdio")
	}
	return nil
}

func ensureOpenCodeMCPOnly(path, command string) (string, error) {
	if !filepath.IsAbs(command) {
		return "", fmt.Errorf("resolve absolute Engram command: %q", command)
	}
	data, err := readFileFn(path)
	if os.IsNotExist(err) {
		data = []byte("{}")
	} else if err != nil {
		return "", err
	}
	bom := []byte("\xef\xbb\xbf")
	payload := bytes.TrimPrefix(data, bom)
	root, err := parseOpenCodeJSONC(payload)
	if err != nil {
		return mcpOnlyConflict(path, err)
	}
	if root.members == nil {
		return mcpOnlyConflict(path, fmt.Errorf("expected an object"))
	}
	target := root
	prefix, suffix := `"mcp":{`, "}"
	if block, ok := root.members["mcp"]; ok {
		target, prefix, suffix = block, "", ""
		if servers, ok := block.members["servers"]; ok {
			if _, conflict := block.members["engram"]; conflict {
				return mcpOnlyConflict(path, fmt.Errorf("Engram entry appears alongside nested MCP servers"))
			}
			target = servers
		}
	}
	if target.members == nil {
		return mcpOnlyConflict(path, fmt.Errorf("expected an MCP object"))
	}
	if entry, ok := target.members["engram"]; ok && target != root {
		local, _ := jsoncString(payload, entry.members["type"])
		args := entry.members["command"]
		if local != "local" || entry.members["url"] != nil || args == nil || len(args.values) == 0 {
			return mcpOnlyConflict(path, fmt.Errorf("expected a local Engram command array"))
		}
		if enabled := entry.members["enabled"]; enabled != nil && !enabled.isTrue {
			return mcpOnlyConflict(path, fmt.Errorf("Engram server is disabled or has an invalid enabled setting"))
		}
		values := make([]string, 0, len(args.values))
		for _, value := range args.values {
			s, ok := jsoncString(payload, value)
			if !ok {
				return mcpOnlyConflict(path, fmt.Errorf("expected string command arguments"))
			}
			values = append(values, s)
		}
		message, err := retainedMCP(values[0], command, values[1:])
		if err != nil {
			return mcpOnlyConflict(path, err)
		}
		return message, nil
	}
	entry, err := json.Marshal(map[string]any{"type": "local", "enabled": true, "command": []string{command, "mcp", coreMCPFlag}})
	if err != nil {
		return "", err
	}
	output := insertJSONCMember(payload, target, []byte(prefix+`"engram":`+string(entry)+suffix))
	return writeMCPOnly(path, append(data[:len(data)-len(payload):len(data)-len(payload)], output...))
}

func inspectClaudeMCPOnly(path string) (map[string]any, error) {
	data, err := readFileFn(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	if config == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	if _, err := parseOpenCodeJSONC(data); err != nil {
		return nil, err
	}
	if disabled, ok := config["disabledMcpServers"].([]any); ok {
		for _, name := range disabled {
			if name == "engram" {
				return nil, fmt.Errorf("Engram server is disabled")
			}
		}
	}
	raw, exists := config["mcpServers"]
	if !exists {
		return nil, nil
	}
	servers, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected mcpServers to be an object")
	}
	raw, exists = servers["engram"]
	if !exists {
		return nil, nil
	}
	fields, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected mcpServers.engram to be an object")
	}
	return fields, validateStdioFields(fields)
}

func ensureClaudeCodeMCPOnly(run claudeSetupRunner) (string, error) {
	command, err := resolveAbsoluteEngramCommand()
	if err != nil {
		return "", err
	}
	path := ClaudeCodeUserMCPPath()
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("Claude user config path must be absolute: %q", path)
	}
	fields, err := inspectClaudeMCPOnly(path)
	if err != nil {
		return mcpOnlyConflict(path, err)
	}
	if fields != nil {
		cmd, _ := fields["command"].(string)
		args, err := stringMCPArgs(fields["args"])
		if err != nil {
			return mcpOnlyConflict(path, err)
		}
		message, err := retainedMCP(cmd, command, args)
		if err != nil {
			return mcpOnlyConflict(path, err)
		}
		return message, nil
	}
	claude, err := lookPathFn("claude")
	if err != nil {
		return "", fmt.Errorf("locate claude CLI: %w", err)
	}
	if _, err := run(claude, "mcp", "add", "--transport", "stdio", "--scope", "user", "engram", "--", command, "mcp", coreMCPFlag); err != nil {
		return "", fmt.Errorf("claude MCP add: %w", err)
	}
	fields, err = inspectClaudeMCPOnly(path)
	if err != nil {
		return mcpOnlyConflict(path, err)
	}
	args, err := stringMCPArgs(fields["args"])
	if err != nil || fields["command"] != command || len(args) != 2 || args[0] != "mcp" || args[1] != coreMCPFlag {
		return mcpOnlyConflict(path, fmt.Errorf("Claude CLI did not write the expected core stdio entry"))
	}
	return "Registered Engram MCP with the core profile.", nil
}
