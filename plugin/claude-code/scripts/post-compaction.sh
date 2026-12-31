#!/usr/bin/env bash
# Engram — Post-compaction hook for Claude Code
#
# When compaction happens, inject Memory Protocol + context and instruct
# the agent to persist the compacted summary via mem_session_summary.

# Load shared helpers
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/_helpers.sh"

# Read hook input from stdin
INPUT=$(cat)
SESSION_ID=$(echo "$INPUT" | jq -r '.session_id // empty')
CWD=$(echo "$INPUT" | jq -r '.cwd // empty')

# Ensure session exists. Claude keeps the session ID across compaction as it
# does on --resume, so the root may already be ended; resume=true lets the
# server register a live continuation instead of refusing with
# session_already_ended, which would leave every later write denied by the
# PreToolUse gate. Registers exactly like session-start.sh.
engram_claude_lifecycle_context "$SESSION_ID" "$CWD" "$INPUT"
PROJECT="$CLAUDE_LIFECYCLE_PROJECT"

# Fetch context from previous sessions
CONTEXT=""
if [ -n "$PROJECT" ]; then
  ENCODED_PROJECT=$(printf '%s' "$PROJECT" | jq -sRr @uri)
  # Claude Code hands the model at most 10,000 characters of a hook's output; a
  # longer one becomes a file path and a 2,000-character preview. The rest of
  # this output takes up to about 4,500, so ask for at most 5 KiB. compact=1
  # drops the body previews, which mem_get_observation returns.
  CONTEXT=$(engram_curl -sf "${ENGRAM_URL}/context?project=${ENCODED_PROJECT}&compact=1&pinned=10&max_bytes=5120" --max-time 3 | jq -r '.context // empty' 2>/dev/null)
fi

if [ "${ENGRAM_PROFILE:-}" = core ]; then
  engram_print_core_context compact "$CONTEXT"
  exit 0
fi
# Resolve protocol verbosity mode for this slug. All slim/full branching
# (including the engram-version floor check) lives in Go — see `engram
# protocol-mode`. A missing/old engram binary or an unrecognized subcommand
# never yields "slim" here, so this always defaults safely to full. $mode is
# NEVER echoed/logged to this hook's own stdout.
mode=$(engram protocol-mode claude-code 2>/dev/null)
if [ "$mode" != "slim" ]; then
  mode="full"
fi

# Inject Memory Protocol + compaction instruction + context. Only the static
# protocol prose is gated on $mode — the "CRITICAL INSTRUCTION" header below
# and the numbered recovery steps that follow it stay unconditional (they are
# the compaction-recovery contract itself, not the duplicated protocol text).
if [ "$mode" != "slim" ]; then
  engram_print_memory_protocol
cat <<'PROTOCOL'

---

PROTOCOL
fi

# Unconditional lead-in for the numbered recovery steps below — this is the
# compaction-recovery contract itself, not duplicated protocol prose, so it
# stays outside the $mode gate even when the static protocol text is slim.
echo "CRITICAL INSTRUCTION POST-COMPACTION — follow these steps IN ORDER:"

printf "\n1. FIRST: Call mem_session_summary with the content of the compacted summary above. Use project: '%s'.\n" "$PROJECT"
printf "   This preserves what was accomplished before compaction.\n\n"
printf "2. THEN: Call mem_context with project: '%s' to recover recent session history and observations.\n" "$PROJECT"
printf "   Read the returned context carefully — it tells you what was being worked on.\n\n"
cat <<'PROTOCOL'
3. If you need more detail on a specific topic, call mem_search with relevant keywords.

4. Only THEN continue working on what the user asked.

All 4 steps are MANDATORY. Without them, you lose context and start blind.
PROTOCOL

# Inject memory context if available
if [ -n "$CONTEXT" ]; then
  printf "\n%s\n" "$CONTEXT"
fi

exit 0
