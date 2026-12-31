package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/setup"
)

// Antigravity's SessionStart hook runs under a 10s host timeout. This budget
// covers every request, including starting the server, and leaves the rest for
// process startup and output.
const antigravitySessionStartDeadline = 7 * time.Second

// The managed-server helpers apply only when their platform argument is
// "windows": elsewhere the Claude and Codex shell hooks start the server.
// Antigravity has no shell hook, so its native commands follow that same
// managed policy on every OS, whatever runtime.GOOS says.
const antigravityManagedPlatform = "windows"

const antigravityToolsMessage = "CRITICAL FIRST ACTION — Ensure the Engram MCP tools are available before responding: mem_save, mem_search, mem_context, mem_session_summary, mem_get_observation, mem_save_prompt, mem_update, mem_current_project, mem_judge. If Antigravity defers MCP tools, load/select them from the engram MCP server first."

// antigravityHookInput holds the fields used from Antigravity's hook JSON. Any
// of them may be absent. InvocationNum counts model calls within the current
// turn, so zero, also when omitted, marks the start of a turn.
type antigravityHookInput struct {
	ConversationID     string   `json:"conversationId"`
	RootConversationID string   `json:"rootConversationId"`
	CWD                string   `json:"cwd"`
	WorkspacePaths     []string `json:"workspacePaths"`
	LastUserInput      string   `json:"lastUserInput"`
	InvocationNum      int      `json:"invocationNum"`
}

func readAntigravityHookInput() (antigravityHookInput, bool) {
	var in antigravityHookInput
	data, err := io.ReadAll(os.Stdin)
	if err != nil || json.Unmarshal(data, &in) != nil {
		return antigravityHookInput{}, false
	}
	return in, true
}

func (in antigravityHookInput) directory() string {
	if strings.TrimSpace(in.CWD) == "" && len(in.WorkspacePaths) > 0 {
		return in.WorkspacePaths[0]
	}
	return in.CWD
}

func (in antigravityHookInput) subagent() bool {
	return strings.TrimSpace(in.RootConversationID) != "" && in.RootConversationID != in.ConversationID
}

// antigravitySession is a registration the server acknowledged. Its id is the
// live continuation when the conversation's own session had ended.
type antigravitySession struct {
	base, id, project string
	client            *http.Client
}

// antigravityRegister registers the conversation. Only startServer may launch
// a missing local server, and nothing is disclosed to a listener that is not
// this data directory's own.
func antigravityRegister(ctx context.Context, in antigravityHookInput, startServer bool) (antigravitySession, bool) {
	base, client := hookEndpointClient("")
	directory := in.directory()
	if base == "" || strings.TrimSpace(in.ConversationID) == "" || strings.TrimSpace(directory) == "" {
		return antigravitySession{}, false
	}
	if !hookUsesClientProject() {
		err := confirmHookLocalIdentity(ctx, client, base, antigravityManagedPlatform)
		if err != nil && startServer && hookLocalRecoveryEligible(antigravityManagedPlatform, base, base+"/health", err) {
			err = recoverHookLocalServer(ctx, client, base)
		}
		if err != nil {
			return antigravitySession{}, false
		}
	}
	// A registered conversation keeps its project when its cwd changes.
	owner, known, err := hookSessionOwnerProject(ctx, client, base, in.ConversationID)
	selection := hookProjectSelection{name: owner.Project}
	if err == nil && !known {
		selection, err = hookResolveCwdProject(ctx, client, base, directory)
	}
	if err != nil {
		return antigravitySession{}, false
	}
	id := codexRegisterAt(ctx, client, base, in.ConversationID, directory, selection)
	return antigravitySession{base: base, id: id, project: selection.name, client: client}, id != ""
}

// cmdAntigravitySessionStart injects the session id and the protocol, not the
// memories: the agent searches them when it needs them. Whatever the input or
// the server's state, it injects at least the message that loads the tools.
func cmdAntigravitySessionStart() {
	in, _ := readAntigravityHookInput()
	core := os.Getenv("ENGRAM_PROFILE") == "core"
	message := antigravityToolsMessage
	if core {
		message = corePromptBootstrap
	}
	if !in.subagent() {
		ctx, cancel := context.WithTimeout(context.Background(), antigravitySessionStartDeadline)
		defer cancel()
		if session, ok := antigravityRegister(ctx, in, true); ok {
			message += "\n\n" + antigravitySessionContext(session.id, core)
		}
		if !core && !antigravitySlimProtocol() {
			message += "\n\n" + setup.MemoryProtocol()
		}
	}
	// Antigravity rejects output with any other key.
	output, _ := json.Marshal(map[string]any{
		"injectSteps": []any{map[string]any{"systemMessage": map[string]string{"systemMessage": message}}},
	})
	_, _ = os.Stdout.Write(output)
}

// The same rule as `engram protocol-mode antigravity-cli`.
func antigravitySlimProtocol() bool {
	return setup.ReadProtocolMode(hookLocalDataDir(), "antigravity-cli") == setup.ProtocolModeSlim && meetsProtocolVersionFloor(version)
}

func antigravitySessionContext(id string, core bool) string {
	encoded, _ := json.Marshal(id)
	guidance := "Use this exact decoded value as session_id for Engram write tools that accept session_id, and as id for mem_session_end."
	if core {
		guidance = "Use this exact decoded session_id for mem_save."
	}
	return fmt.Sprintf("## Engram session binding\nConfirmed Engram session ID (JSON): %s\n%s Do not invent or reuse another session's ID.", encoded, guidance)
}

// cmdAntigravityPreInvocation keeps the prompt that opens each turn and never
// injects anything, because Antigravity runs it before every model call.
func cmdAntigravityPreInvocation() {
	defer func() { _, _ = os.Stdout.WriteString("{}") }()
	in, ok := readAntigravityHookInput()
	if !ok || in.subagent() || in.InvocationNum != 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), codexUserPromptDeadline)
	defer cancel()
	session, ok := antigravityRegister(ctx, in, false)
	if !ok || strings.TrimSpace(in.LastUserInput) == "" {
		return
	}
	body, _ := json.Marshal(map[string]string{"session_id": session.id, "project": session.project, "content": in.LastUserInput})
	// Do not retry: a timeout cannot prove a dispatched persistence write failed.
	_ = codexJSON(ctx, session.client, http.MethodPost, session.base+"/prompts", body, nil)
}
