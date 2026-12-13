package setup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	engrammcp "github.com/Gentleman-Programming/engram/v3/internal/mcp"
	"github.com/pelletier/go-toml/v2"
)

const coreMCPFlag = "--tools=core"

var writeMCPOnlyTemp = func(file *os.File, data []byte) (int, error) { return file.Write(data) }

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
	selection := ""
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
	if selection != "" {
		if err := validateMCPToolSelection(selection); err != nil {
			return "", err
		}
		selection = strings.TrimSpace(selection)
	} else {
		selection = "standalone defaults"
	}
	return fmt.Sprintf("Retained existing Engram MCP registration (%s).", selection), nil
}

func validateMCPToolSelection(selection string) error {
	if strings.TrimSpace(selection) == "" {
		return fmt.Errorf("empty Engram MCP tool selection")
	}
	known := make(map[string]bool)
	for _, profile := range engrammcp.Profiles {
		for tool := range profile {
			known[tool] = true
		}
	}
	tokens := strings.Split(selection, ",")
	for _, raw := range tokens {
		if strings.TrimSpace(raw) == "all" {
			return nil
		}
	}
	for _, raw := range tokens {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, profile := engrammcp.Profiles[name]; profile || known[name] {
			continue
		}
		return fmt.Errorf("unknown Engram MCP tool or profile %q", name)
	}
	return nil
}

func mcpOnlyConflict(path string, err error) (string, error) {
	return "", fmt.Errorf("engram MCP registration in %s: %w; review the configuration manually", path, err)
}

func writeMCPOnly(path string, data []byte) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("MCP configuration path must be absolute: %q", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	mode := os.FileMode(0)
	exists := false
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("MCP configuration path is a symlink: %q", path)
		}
		mode = info.Mode().Perm()
		exists = true
	} else if !os.IsNotExist(err) {
		return "", err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".engram-mcp-*")
	if err != nil {
		return "", err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if exists {
		if err := temp.Chmod(mode); err != nil {
			_ = temp.Close()
			return "", err
		}
	}
	if _, err := writeMCPOnlyTemp(temp, data); err != nil {
		_ = temp.Close()
		return "", err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return "", err
	}
	if err := temp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tempPath, path); err != nil {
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
	updated, err := insertCodexMCPOnlyEntry(content, command, block, eol)
	if err != nil {
		return mcpOnlyConflict(path, err)
	}
	if err := toml.Unmarshal([]byte(updated), &cfg); err != nil {
		return mcpOnlyConflict(path, fmt.Errorf("validate updated TOML: %w", err))
	}
	return writeMCPOnly(path, []byte(bom+updated))
}

func insertCodexMCPOnlyEntry(content, command, block, eol string) (string, error) {
	spans, err := scanCodexTOML(content)
	if err != nil {
		return "", err
	}
	inTable := false
	for _, span := range spans {
		code := strings.TrimSpace(content[span.start:span.codeEnd])
		if span.equal < 0 && strings.HasPrefix(code, "[") {
			if _, err := codexTOMLHeader(code); err != nil {
				return "", err
			}
			inTable = true
			continue
		}
		if inTable {
			continue
		}
		if span.equal < 0 {
			continue
		}
		keys, err := codexTOMLKey(content[span.start:span.equal])
		if err != nil {
			return "", err
		}
		if len(keys) != 1 || keys[0] != "mcp_servers" {
			continue
		}
		valueStart := span.equal + 1
		for valueStart < span.codeEnd && (content[valueStart] == ' ' || content[valueStart] == '\t' || content[valueStart] == '\r' || content[valueStart] == '\n') {
			valueStart++
		}
		if valueStart >= span.codeEnd || content[valueStart] != '{' {
			return "", fmt.Errorf("unsupported mcp_servers value; use [mcp_servers.engram]")
		}
		close, depth := -1, 1
		for i := valueStart + 1; i < span.codeEnd; {
			if content[i] == '\'' || content[i] == '"' {
				i, err = codexStringEnd(content, i)
				if err != nil {
					return "", err
				}
				continue
			}
			if content[i] == '{' {
				depth++
			} else if content[i] == '}' {
				depth--
				if depth == 0 {
					close = i
					break
				}
			}
			i++
		}
		if close < 0 {
			return "", fmt.Errorf("unterminated mcp_servers inline table")
		}
		inline, err := toml.Marshal(map[string]any{"command": command, "args": []string{"mcp", coreMCPFlag}})
		if err != nil {
			return "", err
		}
		entry := strings.TrimSpace(strings.ReplaceAll(string(inline), "\n", ", "))
		entry = strings.TrimSuffix(entry, ",")
		separator := ""
		if strings.TrimSpace(content[valueStart+1:close]) != "" {
			separator = ", "
		}
		return content[:close] + separator + `"engram" = { ` + entry + " }" + content[close:], nil
	}
	return content + eol + strings.ReplaceAll(block, "\n", eol) + eol, nil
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
		return fmt.Errorf("engram server is disabled or has an invalid enabled setting")
	}
	if _, exists := fields["url"]; exists {
		return fmt.Errorf("engram server has a remote URL")
	}
	if value, exists := fields["type"]; exists && value != "stdio" {
		return fmt.Errorf("engram server is not stdio")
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
				return mcpOnlyConflict(path, fmt.Errorf("engram entry appears alongside nested MCP servers"))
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
			return mcpOnlyConflict(path, fmt.Errorf("engram server is disabled or has an invalid enabled setting"))
		}
		if disabled := entry.members["disabled"]; disabled != nil && disabled.isTrue {
			return mcpOnlyConflict(path, fmt.Errorf("engram server is disabled"))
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
				return nil, fmt.Errorf("engram server is disabled")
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
		return "", fmt.Errorf("claude user config path must be absolute: %q", path)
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
		return mcpOnlyConflict(path, fmt.Errorf("claude CLI did not write the expected core stdio entry"))
	}
	return "Registered Engram MCP with the core profile.", nil
}
