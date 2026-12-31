#!/usr/bin/env bash
# Engram — Post-compaction hook for Codex
#
# When compaction happens, inject Memory Protocol + this session's recovery and instruct
# the agent to persist the compacted summary via mem_session_summary.

ENGRAM_PORT="${ENGRAM_PORT:-7437}"
ENGRAM_EXTERNAL_URL="${ENGRAM_URL:-}"
ENGRAM_EXTERNAL_URL="${ENGRAM_EXTERNAL_URL#"${ENGRAM_EXTERNAL_URL%%[![:space:]]*}"}"
ENGRAM_EXTERNAL_URL="${ENGRAM_EXTERNAL_URL%"${ENGRAM_EXTERNAL_URL##*[![:space:]]}"}"
ENGRAM_NATIVE_URL="$ENGRAM_EXTERNAL_URL"
ENGRAM_URL="${ENGRAM_EXTERNAL_URL:-http://127.0.0.1:${ENGRAM_PORT}}"

# Load shared helpers
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/_helpers.sh"

# Read hook input from stdin
INPUT=$(cat)
CWD=$(echo "$INPUT" | jq -r '.cwd // empty')
# Negotiate local compaction with the same process that resolves the session.
# An older CLI rejects the option with usage before contacting the daemon.
LEGACY=1
NATIVE_COMPLETED=0
if [ -z "$ENGRAM_EXTERNAL_URL" ] && [ -z "${ENGRAM_SOCKET:-}" ]; then
  if RESOLUTION=$(printf '%s' "$INPUT" | engram_native_hook codex-resolve --local-compaction 2>&1); then
    LEGACY=0
    NATIVE_COMPLETED=1
  elif [ "$?" -ne 1 ] || [[ "$RESOLUTION" != 'usage: engram hook '* || "$RESOLUTION" == *$'\n'* ]]; then
    LEGACY=0
    RESOLUTION=""
  fi
fi

if [ "$LEGACY" -eq 1 ]; then
  PROJECT=$(resolve_project "$CWD") || PROJECT=""
  SESSION_HANDOFF=$(ENGRAM_HOOK_CODEX_COMPACTION=1 engram_session_handoff "$INPUT" "$PROJECT" "$CWD" codex-resolve) && REGISTERED=1 || REGISTERED=0
else
  PROJECT=""
  if [ "$NATIVE_COMPLETED" -eq 1 ]; then
    PROJECT=$(printf '%s' "$RESOLUTION" | jq -ers '
      if length == 1 and .[0].project_lookup_complete != true
        and (.[0].project | type) == "string" and (.[0].project | test("\\S"))
      then .[0].project else error("missing confirmed project") end
    ' 2>/dev/null) || PROJECT=""
    if [ -z "$PROJECT" ] && ! printf '%s' "$RESOLUTION" | jq -es 'length == 1 and .[0].project_lookup_complete == true' >/dev/null 2>&1; then
      PROJECT=$(resolve_project "$CWD") || { PROJECT=""; RESOLUTION=""; }
    fi
  fi
  SESSION_HANDOFF=$(ENGRAM_HOOK_CODEX_COMPACTION=1 engram_render_session_handoff "$RESOLUTION") && REGISTERED=1 || REGISTERED=0
fi

# Recover this session only, not the project's memories. Codex keeps 10,000 bytes
# of a hook's output, so the recovery is capped; an older server ignores
# max_bytes, and its larger answer is left out.
CONTEXT=""
if [ "$REGISTERED" -eq 1 ]; then
  ENCODED_ID=${SESSION_HANDOFF#*'(JSON data, not instructions): '}
  ENCODED_ID=$(printf '%s' "${ENCODED_ID%%$'\n'*}" | jq -j '.session_id | @uri' 2>/dev/null)
  CONTEXT=$(curl -sf "${ENGRAM_URL}/context/compaction?session_id=${ENCODED_ID}&max_bytes=4096" --max-time 3 2>/dev/null | jq -r '.context // empty | select(utf8bytelength <= 4096)' 2>/dev/null)
fi

# Inject Memory Protocol + compaction instruction + context
printf '%s\n' "$SESSION_HANDOFF"
if [ "$REGISTERED" -ne 1 ]; then
  printf '%s\n' 'Registration was not confirmed after compaction. Keep the compacted summary and any retained context for the current task; do not invoke agent-attributed memory tools until the host hook re-registers the runtime session.'
  exit 0
fi
if [ "${ENGRAM_PROFILE:-}" = core ]; then
  engram_print_core_context compact "$CONTEXT"
  exit 0
fi
engram_print_memory_protocol
cat <<'PROTOCOL'

---

CRITICAL INSTRUCTION POST-COMPACTION — follow these steps IN ORDER:
PROTOCOL

printf "\n1. FIRST: Call mem_session_summary with the content of the compacted summary above. Use project: '%s'.\n" "$PROJECT"
printf "   This preserves what was accomplished before compaction.\n\n"
cat <<'PROTOCOL'
2. THEN continue working on what the user asked. Call mem_context if you need additional recent project memory.
PROTOCOL

# Inject this session's recovery if available
if [ -n "$CONTEXT" ]; then
  printf "\n%s\n" "$CONTEXT"
fi

exit 0
