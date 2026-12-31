#!/usr/bin/env bash
# Engram — Shared helpers for Claude Code hooks
# WARNING: Do not read from stdin here — scripts source this before reading their hook input.
# The only exception is the Pi guard below, which drains stdin because the hook exits right after.

# Pi owns its Engram session natively (gentle-engram). When pi-claude-bridge runs
# Claude Code inside a Pi turn (PI_CODING_AGENT is non-empty), every hook is a silent no-op.
# The hook input is drained (bash builtins only) because the hook exits right here.
if [ -n "${PI_CODING_AGENT:-}" ]; then
  [ -t 0 ] || while IFS= read -r _engram_pi_line; do :; done 2>/dev/null
  exit 0
fi

trim_whitespace() {
  local value="$1"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "$value"
}

# Resolves Claude Code's config dir: honors CLAUDE_CONFIG_DIR (relative paths resolved against $PWD), otherwise ~/.claude.
claude_config_root() {
  local dir
  dir="$(trim_whitespace "${CLAUDE_CONFIG_DIR:-}")"
  if [ -z "$dir" ]; then
    printf '%s' "$HOME/.claude"
    return
  fi
  case "$dir" in
    /*|[A-Za-z]:/*|[A-Za-z]:\\*|\\\\*) printf '%s' "$dir" ;;
    *) printf '%s' "$PWD/$dir" ;;
  esac
}

is_valid_port() {
  local port="$1"
  [[ "$port" =~ ^[0-9]+$ ]] || return 1
  port="${port#"${port%%[!0]*}"}"
  [[ "$port" =~ ^([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$ ]]
}

is_valid_hook_max_time() {
  local value="$1" integer fraction prefix
  local LC_ALL=C
  [[ "$value" =~ ^([0-9]+(\.[0-9]*)?|\.[0-9]+)$ ]] || return 1
  [[ "$value" == *[1-9]* ]] || return 1

  if [[ "$value" == .* ]]; then
    integer=0
    fraction="${value#.}"
  elif [[ "$value" == *.* ]]; then
    integer="${value%%.*}"
    fraction="${value#*.}"
  else
    integer="$value"
    fraction=""
  fi
  integer="${integer#"${integer%%[!0]*}"}"
  [ -n "$integer" ] || integer=0

  if [ "${#integer}" -gt 7 ] || { [ "${#integer}" -eq 7 ] && [ "$integer" -gt 2147483 ]; }; then
    return 1
  fi
  [ "$integer" = 2147483 ] || return 0

  fraction="${fraction%"${fraction##*[!0]}"}"
  while [ "${#fraction}" -lt 3 ]; do
    fraction+="0"
  done
  prefix="${fraction:0:3}"
  [ "$prefix" -gt 647 ] && return 1
  [[ "$prefix" = 647 && "${fraction:3}" == *[1-9]* ]] && return 1
  return 0
}

case "${1:-}" in
  __engram_hook_default_max_time=*) ENGRAM_HOOK_CALLER_DEFAULT_MAX_TIME="${1#*=}" ;;
  *) ENGRAM_HOOK_CALLER_DEFAULT_MAX_TIME=3 ;;
esac
if ! is_valid_hook_max_time "$ENGRAM_HOOK_CALLER_DEFAULT_MAX_TIME"; then
  ENGRAM_HOOK_CALLER_DEFAULT_MAX_TIME=3
fi
if ! is_valid_hook_max_time "${ENGRAM_HOOK_MAX_TIME:-}"; then
  ENGRAM_HOOK_MAX_TIME="$ENGRAM_HOOK_CALLER_DEFAULT_MAX_TIME"
fi
unset ENGRAM_HOOK_CALLER_DEFAULT_MAX_TIME

ENGRAM_PORT="$(trim_whitespace "${ENGRAM_PORT:-}")"
if is_valid_port "$ENGRAM_PORT"; then
  ENGRAM_PORT="${ENGRAM_PORT#"${ENGRAM_PORT%%[!0]*}"}"
else
  ENGRAM_PORT=7437
fi
ENGRAM_SOCKET="$(trim_whitespace "${ENGRAM_SOCKET:-}")"
ENGRAM_EXTERNAL_URL="$(trim_whitespace "${ENGRAM_URL:-}")"
if [ -n "$ENGRAM_EXTERNAL_URL" ]; then
  ENGRAM_URL="$ENGRAM_EXTERNAL_URL"
  ENGRAM_CURL_TRANSPORT=()
  ENGRAM_MANAGED_LOCAL=0
elif [ -n "$ENGRAM_SOCKET" ]; then
	ENGRAM_URL="http://localhost"
	ENGRAM_CURL_TRANSPORT=(--unix-socket "$ENGRAM_SOCKET")
	ENGRAM_MANAGED_LOCAL=1
else
	ENGRAM_URL="http://127.0.0.1:${ENGRAM_PORT}"
	ENGRAM_CURL_TRANSPORT=()
	ENGRAM_MANAGED_LOCAL=1
fi

engram_curl() {
  curl --max-time "${ENGRAM_HOOK_MAX_TIME:-3}" "${ENGRAM_CURL_TRANSPORT[@]}" "$@"
  local status=$?
  if [ "$status" -ne 0 ] && [ -n "$ENGRAM_SOCKET" ]; then
    printf '%s\n' "warning: Engram Unix-socket request failed; check that the server is running and ENGRAM_SOCKET is configured." >&2
  fi
  return "$status"
}

# Lifecycle hooks register through the server; it owns continuation allocation.
# Keep the project for the hook's subsequent history request.
engram_register_claude_session() {
  local id="$1" project="$2" dir="$3" source="${4:-}"
  local mode="project_owned" encoded_id session="" persisted_project=""
  local response code lookup_status attempt registration context
  CLAUDE_LIFECYCLE_PROJECT="$project"
  CLAUDE_LIFECYCLE_CONTEXT_HANDLED=0
  if [ -z "$id" ]; then
    return 0
  fi
  if [ -z "$project" ]; then
    printf '%s\n' "warning: Engram session registration failed: project could not be resolved; memory writes may be denied." >&2
    return 0
  fi
  encoded_id=$(printf '%s' "$id" | jq -sRr @uri 2>/dev/null)
  if [ -n "$encoded_id" ]; then
    # Two read-only attempts share the previous one-second lookup allowance.
    # Only a received 404 establishes absence; failures never authorize a POST.
    for attempt in 1 2; do
      response=$(engram_curl -s "${ENGRAM_URL}/sessions/${encoded_id}" --max-time 0.5 -w '\n%{http_code}' 2>/dev/null)
      lookup_status=$?
      code=${response##*$'\n'}
      if [ "$lookup_status" -eq 0 ] && [ "$code" = 200 ]; then
        session=${response%$'\n'*}
        break
      fi
      if [ "$lookup_status" -eq 0 ] && [ "$code" = 404 ]; then
        break
      fi
      if [ "$attempt" = 1 ]; then
        case "$code" in
          408|429|5??) continue ;;
        esac
        [ "$lookup_status" -eq 0 ] || continue
      fi
      printf '%s\n' "warning: Engram session registration failed: session lookup failed; no registration was attempted. Check the Engram server and retry SessionStart." >&2
      return 0
    done
  fi
  # Project resolution may change while Claude keeps the same host ID. Use
  # only an exact root response; never move its owner to match today's cwd.
  if [ -n "$session" ]; then
    source=""
    persisted_project=$(printf '%s' "$session" | jq -ej --arg id "$id" '
      select(.id == $id) | .project |
      select(type == "string" and (gsub("^[[:space:]]+|[[:space:]]+$"; "") | length) > 0)
    ' 2>/dev/null) || persisted_project=""
    [ -z "$persisted_project" ] || project="$persisted_project"
    if printf '%s' "$session" | jq -e --arg id "$id" '.id == $id and .ended_at != null and .ownership_mode == "shared"' >/dev/null 2>&1; then
      mode="shared"
    fi
  fi
  CLAUDE_LIFECYCLE_PROJECT="$project"
  [ "${ENGRAM_MANAGED_LOCAL:-0}" = 1 ] || source=""
  registration=$(jq -cn --arg id "$id" --arg project "$project" --arg dir "$dir" --arg mode "$mode" --arg source "$source" \
    '{id: $id, project: $project, directory: $dir, ownership_mode: $mode, resume: true}
     + (if $source != "" then {registration_project_source: $source} else {} end)') || return 0
  if [ "$(engram hook claude-session-context --check 2>/dev/null)" = "claude-register-context-v1" ]; then
    CLAUDE_LIFECYCLE_CONTEXT_HANDLED=1
    # Stream curl through the bounded parser and emit only its successful
    # context. Pipefail also rejects a failed or incomplete curl transfer.
    if context=$(
      set -o pipefail
      {
        printf '%s\n' "$registration"
        engram_curl -sf "${ENGRAM_URL}/sessions" -X POST -H "Content-Type: application/json" -d "$registration" -w '\n%{http_code}'
      } 2>/dev/null | ENGRAM_URL="$ENGRAM_EXTERNAL_URL" ENGRAM_PORT="$ENGRAM_PORT" ENGRAM_SOCKET="$ENGRAM_SOCKET" \
        engram hook claude-session-context --receipt 2>/dev/null
    ); then
      [ -z "$context" ] || printf '%s\n' "$context"
    else
      printf '%s\n' "warning: Engram could not confirm session registration or its context binding." >&2
    fi
    return 0
  elif engram_curl -sf "${ENGRAM_URL}/sessions" -X POST -H "Content-Type: application/json" -d "$registration" >/dev/null 2>/dev/null; then
    return 0
  fi
  # Never log the response body, session ID, project, cwd or credentials.
  printf '%s\n' "warning: Engram session registration failed: server rejected the request or could not be reached; memory writes may be denied. Check the Engram server and retry SessionStart." >&2
}

engram_health_matches_instance() {
  local expected="$1" response
  response=$(engram_curl -sf "${ENGRAM_URL}/health" --max-time 1 2>/dev/null) || return 1
  [ -n "$response" ] || return 1
  printf '%s' "$response" | jq -e --arg expected "$expected" '.instance_id? == $expected' >/dev/null 2>&1
}

engram_resolve_and_register_claude_session() {
  local id="$1" dir="$2" selection
  selection=$(resolve_project "$dir" registration) || selection=""
  # The unit separator avoids Windows jq newline conversion.
  engram_register_claude_session "$id" "${selection%$'\037'*}" "$dir" "${selection##*$'\037'}"
}

engram_claude_lifecycle_context() {
  local id="$1" dir="$2" input="$3"
  engram_resolve_and_register_claude_session "$id" "$dir"
  # Older cores can still run their independent context hook after registration.
  if [ "$CLAUDE_LIFECYCLE_CONTEXT_HANDLED" = 0 ]; then
    printf '%s' "$input" | ENGRAM_URL="$ENGRAM_EXTERNAL_URL" ENGRAM_PORT="$ENGRAM_PORT" ENGRAM_SOCKET="$ENGRAM_SOCKET" engram hook claude-session-context 2>/dev/null || true
  fi
}

# Resolve the project through the server, which owns project policy.
# An unavailable, malformed, empty, or ambiguous response is not a project.
resolve_project() {
  local dir="$1" format="${2:-project}"
  [ -n "$dir" ] || return 1

  local encoded_cwd response
  encoded_cwd=$(printf '%s' "$dir" | jq -sRr @uri) || return 1
  response=$(engram_curl -sf "${ENGRAM_URL}/project/current?cwd=${encoded_cwd}" --max-time 2 2>/dev/null) || {
    [ -n "$ENGRAM_SOCKET" ] && printf '%s\n' "warning: Engram could not resolve the project over the Unix socket; check that the server is running and ENGRAM_SOCKET is configured." >&2
    return 1
  }
  [ -n "$response" ] || return 1
  # Let Bash emit the LF: native Windows jq uses CRLF, and jq 1.6 has no -b.
  printf '%s' "$response" | jq -sej --arg format "$format" '
    if length == 1 then .[0] else error("expected one project response") end |
    if (.project | type) == "string"
      and (.project | gsub("^[[:space:]]+|[[:space:]]+$"; "") | length) > 0
      and (.project_source | type) == "string"
      and (.project_source as $source | ["config", "git_remote", "git_root", "git_child", "dir_basename", "process_override"] | index($source) != null)
      and (has("error_hint") | not)
    then .project, (if $format == "registration" then "\u001f", .project_source else empty end)
    else error("canonical project resolution failed")
    end
  ' 2>/dev/null || {
    [ -n "$ENGRAM_SOCKET" ] && printf '%s\n' "warning: Engram could not resolve the project over the Unix socket; check that the server is running and ENGRAM_SOCKET is configured." >&2
    return 1
  }
  printf '\n'
}

# Claude Code hands the model at most 10,000 characters of a hook's output; a
# longer one becomes a file path and a 2,000-character preview without memories.
# Protocol, session binding and recovery steps take up to about 4,500 of them.
ENGRAM_CONTEXT_MAX_BYTES=5120
ENGRAM_CONTEXT_RECENT_MAX_BYTES=3072

# Print the project's memories within that budget. GET /context renders recent
# observations last and cuts the end, so they are requested on their own, first;
# sessions, prompts and pinned memories share what they leave.
#
# compact=1 renders observation bullets as `- [type] **title**` instead of
# appending 300 chars of body, which is one mem_get_observation away.
engram_fetch_context() {
  local url recent rest used heading="## Memory from Previous Sessions"
  url="${ENGRAM_URL}/context?project=$(printf '%s' "$1" | jq -sRr @uri)&compact=1"
  recent=$(engram_curl -sf "${url}&sessions=-1&prompts=-1&pinned=-1&max_bytes=${ENGRAM_CONTEXT_RECENT_MAX_BYTES}" --max-time 1.5 | jq -r '.context // empty' 2>/dev/null)
  used=$(printf '%s' "$recent" | wc -c)
  rest=$(engram_curl -sf "${url}&observations=-1&pinned=20&max_bytes=$((ENGRAM_CONTEXT_MAX_BYTES - used))" --max-time 1.5 | jq -r '.context // empty' 2>/dev/null)
  if [ -n "$recent" ] && [ -n "$rest" ]; then
    printf '%s\n%s\n' "$recent" "${rest#"$heading"}"
  else
    printf '%s\n' "$recent$rest"
  fi
}

engram_print_core_context() {
  printf '%s\n' 'Engram core is active. Use the six registered memory tools as needed. The host manages sessions. Never invent a session ID.'
  if [ "$1" = compact ]; then
    printf '%s\n' 'After host registration is confirmed, archive this compacted summary once using mem_save with type session_summary, title and content. If a previous save is uncertain, verify with mem_search using match_mode: "all" and distinctive words from the title before saving. Keep the session open.'
  fi
  if [ -n "$2" ]; then
    printf '\n%s\n' "$2"
  fi
}

engram_print_memory_protocol() {
cat <<'PROTOCOL'
## Engram Persistent Memory — ACTIVE PROTOCOL

You have engram memory tools. The agent MUST follow this protocol without waiting for activation.

### CORE TOOLS — always available, no ToolSearch needed
mem_save, mem_search, mem_context, mem_session_summary, mem_get_observation, mem_save_prompt, mem_current_project, mem_judge, mem_compare

Use ToolSearch for other tools: mem_update, mem_review, mem_pin, mem_unpin, mem_suggest_topic_key, mem_session_start, mem_session_end, mem_doctor, mem_capture_passive

### SELECTIVE MEMORY
Persist verified knowledge that is durable and costly to reconstruct: decisions with rationale,
non-obvious root causes, real constraints, and resumption-relevant pending work.
Group related conclusions deliberately, not every task, response, or event.
Exclude secrets, private data, speculation, raw dumps, and routine progress.

For selected writes, use mem_search on the bounded topic in the intended project and scope before writing.
Read candidates in full with mem_get_observation; snippets are not identity evidence.
For the same bounded topic use mem_update by ID: keep topic_key, preserve every still-valid fact,
and record superseded facts as history. For a genuinely new topic use mem_save with a deliberate,
distinct topic_key. If already covered, write nothing.
On ambiguous identity or failed lookup, do not overwrite or fall back to a duplicate save.
A failed read is not evidence of absence. A suggested topic_key is a hint, not proof of identity.
Never merge across projects or scopes. Structure content as What, Why, Where, Learned.

Honestly report unavailable memory evidence; never claim unconfirmed persistence.
Do not blindly repeat writes. Complete unrelated work even if bookkeeping fails.
Do not add per-event learning sections or ceremonial delivery blocks.

### DELIVERY GUARANTEE
Memory operations are internal bookkeeping, never the user-facing answer. Complete required memory work before composing the completed-task reply; send the complete answer as the final message of the turn with no later tool calls. If memory work fails or needs follow-up, still send the answer.

### SEARCH AND SESSION CLOSE
Search when materially useful for recall or related work; mere project mentions do not require a search.
For recall: mem_context, then mem_search with distinctive keywords, then mem_get_observation for full content.
Narrow by project/type after broad recall as needed.
At significant explicit closure or handoff, call mem_session_summary with Goal, Instructions,
Discoveries, Accomplished, Next Steps, Relevant Files. Ordinary task completion does not require a summary.
Summary persistence does not end the session; Claude's SessionEnd hook owns lifecycle closure.

### PASSIVE CAPTURE — adapter-specific safety net
Claude's SubagentStop hook forwards eligible delegated/subagent output for server-side extraction.
Ordinary main-agent responses are not automatically captured; a numbered "## Key Learnings:" section alone does not guarantee storage.
Use `mem_save` as the primary path for significant, verified knowledge. Explicit
`mem_capture_passive(content)` extraction is a safety net, not a replacement for `mem_save`.
PROTOCOL
}
