#!/usr/bin/env bash
# Engram — UserPromptSubmit hook for Codex
#
# On the FIRST message of a session: injects a ToolSearch instruction to force
# Codex to load all engram memory tools (which are deferred by default).
#
# On subsequent messages: checks when the last mem_save was for the current
# project. If it's been at least 15 minutes AND the session has been active > 5
# minutes, injects a nudge reminding the agent to save.
#
# The nudge is debounced per session: once shown, it stays quiet for
# ENGRAM_NUDGE_COOLDOWN_SECS (default 900s) before it can fire again.
#
# MUST exit 0 always and output valid JSON — otherwise Codex blocks the message.

ENGRAM_NATIVE_URL="${ENGRAM_URL:-}"
ENGRAM_PORT="${ENGRAM_PORT:-7437}"
ENGRAM_URL="${ENGRAM_URL:-http://127.0.0.1:${ENGRAM_PORT}}"

# A UserPromptSubmit reply reaches the model only through
# hookSpecificOutput.additionalContext - the field the Claude Code plugin has
# used since #653. A top-level systemMessage renders to the terminal as
# "UserPromptSubmit says: ..." and never reaches the model (issue #2526).
print_toolsearch_message() {
  if [ "${ENGRAM_PROFILE:-}" = core ]; then
    printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"Engram core is active. Use mem_context only when prior context is missing or insufficient. Discover individual tools as needed."}}'
    return
  fi
  printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"CRITICAL FIRST ACTION — Execute this ToolSearch NOW before responding to the user:\nselect:mcp__engram__mem_save,mcp__engram__mem_search,mcp__engram__mem_context,mcp__engram__mem_session_summary,mcp__engram__mem_session_start,mcp__engram__mem_session_end,mcp__engram__mem_get_observation,mcp__engram__mem_suggest_topic_key,mcp__engram__mem_capture_passive,mcp__engram__mem_save_prompt,mcp__engram__mem_update,mcp__engram__mem_current_project,mcp__engram__mem_judge\n\nAfter loading tools, call mem_context to check for prior session history before responding."}}'
}

# Load shared helpers
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "${SCRIPT_DIR}/_helpers.sh"

# Read hook input from stdin
INPUT=$(cat)
CWD=$(echo "$INPUT" | jq -r '.cwd // empty')
SESSION_ID=$(echo "$INPUT" | jq -r '.session_id // empty')
PROJECT=""

# ──────────────────────────────────────────────────────────────────────────────
# PROMPT PERSIST
#
# Every user message is captured to POST /prompts so mem_save can attach the
# originating prompt via SessionActivity. The canonical project is resolved by
# the server before this script writes. Detached subshell: never blocks and
# never fails the hook.
# ──────────────────────────────────────────────────────────────────────────────
PROMPT=$(echo "$INPUT" | jq -r '.prompt // empty')
if [ -n "$PROMPT" ] && [ -n "$SESSION_ID" ]; then
  (
    PROJECT=$(resolve_project "$CWD") || exit 0
    IDENTITY=$(printf '%s' "$INPUT" | engram_native_hook codex-resolve 2>/dev/null) || exit 0
    [ -n "$IDENTITY" ] || exit 0
    PROMPT_BODY=$(printf '%s' "$IDENTITY" | jq -esc --arg p "$PROJECT" --arg c "$PROMPT" '
      if length == 1 and (.[0].session_id | type) == "string" and (.[0].session_id | length) > 0
      then {session_id:.[0].session_id, project:$p, content:$c} else error("invalid identity") end') || exit 0
    curl -sf -X POST "${ENGRAM_URL}/prompts" --max-time 2 \
      -H 'Content-Type: application/json' -d "$PROMPT_BODY" >/dev/null 2>&1 || true
  ) </dev/null >/dev/null 2>&1 &
fi

parse_epoch() {
  TS="$1"
  if [ -z "$TS" ]; then
    return 1
  fi

  # Drop fractional seconds without dropping timezone information.
  if [[ "$TS" == *.* ]]; then
    TS_PREFIX="${TS%%.*}"
    TS_SUFFIX="${TS#*.}"
    case "$TS_SUFFIX" in
      *Z) TS="${TS_PREFIX}Z" ;;
      *+*) TS="${TS_PREFIX}+${TS_SUFFIX#*+}" ;;
      *-*) TS="${TS_PREFIX}-${TS_SUFFIX#*-}" ;;
      *) TS="$TS_PREFIX" ;;
    esac
  fi

  # BSD date accepts numeric RFC3339 offsets with %z, but requires +HHMM.
  if [[ "$TS" =~ ^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})([+-][0-9]{2}):([0-9]{2})$ ]]; then
    TZ_TS="${BASH_REMATCH[1]}${BASH_REMATCH[2]}${BASH_REMATCH[3]}"
    date -j -f "%Y-%m-%dT%H:%M:%S%z" "$TZ_TS" "+%s" 2>/dev/null && return 0
  fi
  if [[ "$TS" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}[+-][0-9]{4}$ ]]; then
    date -j -f "%Y-%m-%dT%H:%M:%S%z" "$TS" "+%s" 2>/dev/null && return 0
  fi

  if [[ "$TS" == *Z ]]; then
    Z_TS="${TS%Z}"
    date -j -u -f "%Y-%m-%dT%H:%M:%S" "$Z_TS" "+%s" 2>/dev/null && return 0
  fi

  # No timezone marker at all — these are naive timestamps from sqlite's
  # datetime('now'), which is always UTC. Must parse with -u; parsing as
  # local time skews the result by the host's UTC offset (e.g. on a UTC-6
  # host, session age comes out ~6h in the future, so it's always seen as
  # "just started" and the save-nudge can never fire).
  date -j -u -f "%Y-%m-%dT%H:%M:%S" "$TS" "+%s" 2>/dev/null \
    || date -j -u -f "%Y-%m-%d %H:%M:%S" "$TS" "+%s" 2>/dev/null \
    || date -u -d "$TS" "+%s" 2>/dev/null
}

# Default: no injection
OUTPUT="{}"

# ──────────────────────────────────────────────────────────────────────────────
# FIRST-MESSAGE DETECTION
#
# Use a state file per session to determine if this is the first user message.
# State file follows TMPDIR (default /tmp) and is keyed by session_id.
# ──────────────────────────────────────────────────────────────────────────────

# Build a stable session key — prefer SESSION_ID, then a process-local fallback.
if [ -n "$SESSION_ID" ]; then
  SESSION_KEY="engram-codex-${SESSION_ID}-tools-loaded"
else
  SESSION_KEY="engram-codex-unknown-$$-tools-loaded"
fi

STATE_FILE="${TMPDIR:-/tmp}/${SESSION_KEY}"

if [ ! -f "$STATE_FILE" ]; then
  # ── FIRST MESSAGE ────────────────────────────────────────────────────────────
  # Create the state file immediately to prevent repeat injections
  touch "$STATE_FILE" 2>/dev/null || true

  # Inject ToolSearch + mem_context instruction.
  print_toolsearch_message
  exit 0
fi

# ──────────────────────────────────────────────────────────────────────────────
# SUBSEQUENT MESSAGES — save-nudge logic
# ──────────────────────────────────────────────────────────────────────────────

# Resolve the project only after the first-message path has had a chance to return.
if [ -z "${PROJECT:-}" ]; then
  PROJECT=$(resolve_project "$CWD") || PROJECT=""
fi

# Bail early if we can't determine the project
if [ -z "$PROJECT" ]; then
  echo "$OUTPUT"
  exit 0
fi

# Get session start time to check if session is > 5 minutes old
SESSION_START=""
if [ -n "$SESSION_ID" ]; then
  IDENTITY=$(printf '%s' "$INPUT" | engram_native_hook codex-resolve 2>/dev/null) || IDENTITY=""
  SESSION_URI=$(printf '%s' "$IDENTITY" | jq -esr 'if length == 1 and (.[0].session_id | type) == "string" and (.[0].session_id | length) > 0 then .[0].session_id | @uri else error("invalid identity") end' 2>/dev/null) || { echo "$OUTPUT"; exit 0; }
  SESSION_START=$(curl -sf "${ENGRAM_URL}/sessions/${SESSION_URI}" --max-time 0.2 2>/dev/null \
    | jq -r '.started_at // empty' 2>/dev/null)
fi

# Check session age — skip nudge if session is new (< 5 minutes)
if [ -n "$SESSION_START" ]; then
  SESSION_START_EPOCH=$(parse_epoch "$SESSION_START")
  if [ -z "$SESSION_START_EPOCH" ]; then
    echo "$OUTPUT"
    exit 0
  fi
  NOW_EPOCH=$(date "+%s")
  SESSION_AGE_SECS=$(( NOW_EPOCH - SESSION_START_EPOCH ))

  if [ "$SESSION_AGE_SECS" -lt 300 ]; then
    # Session < 5 minutes old — no nudge yet
    echo "$OUTPUT"
    exit 0
  fi
fi

# Fetch the most recent observation for this project (any type)
ENCODED_PROJECT=$(printf '%s' "$PROJECT" | jq -sRr @uri)
LAST_SAVE_JSON=$(curl -sf \
  "${ENGRAM_URL}/observations?project=${ENCODED_PROJECT}&limit=1&sort=created_at:desc" \
  --max-time 0.2 2>/dev/null)

if [ -z "$LAST_SAVE_JSON" ]; then
  # Server not responding or slow — fail silently, no nudge
  echo "$OUTPUT"
  exit 0
fi

if ! echo "$LAST_SAVE_JSON" | jq -e 'type == "array"' >/dev/null 2>&1; then
  # A successful HTTP response still must be a valid observations array.
  echo "$OUTPUT"
  exit 0
fi

NOW_EPOCH=$(date "+%s")

if [ "$(echo "$LAST_SAVE_JSON" | jq 'length')" -eq 0 ]; then
  # No observations exist yet. Use the real session age so the first-save
  # reminder observes the same 15-minute threshold as existing saves.
  if [ -z "${SESSION_AGE_SECS:-}" ]; then
    echo "$OUTPUT"
    exit 0
  fi
  ELAPSED="$SESSION_AGE_SECS"
else
  LAST_SAVE_AT=$(echo "$LAST_SAVE_JSON" | jq -r '.[0].created_at | if type == "string" then . else empty end')
  if [ -z "$LAST_SAVE_AT" ]; then
    # A non-empty response without a timestamp is incomplete, not a first save.
    echo "$OUTPUT"
    exit 0
  fi
  # Parse last save timestamp and compare to now
  LAST_EPOCH=$(parse_epoch "$LAST_SAVE_AT")
  if [ -z "$LAST_EPOCH" ]; then
    echo "$OUTPUT"
    exit 0
  fi
  ELAPSED=$(( NOW_EPOCH - LAST_EPOCH ))
fi

# Nudge if the last save was at least 15 minutes ago (900 seconds), but debounce so we do
# not repeat the reminder on every message while the agent has nothing to save.
if [ "$ELAPSED" -ge 900 ]; then
  NUDGE_COOLDOWN="${ENGRAM_NUDGE_COOLDOWN_SECS:-900}"
  NUDGE_STATE_FILE="${STATE_FILE%-tools-loaded}-last-nudge"

  LAST_NUDGE_EPOCH=""
  if [ -f "$NUDGE_STATE_FILE" ]; then
    read -r LAST_NUDGE_EPOCH < "$NUDGE_STATE_FILE" 2>/dev/null || LAST_NUDGE_EPOCH=""
  fi
  # Ignore a corrupt/non-numeric state file — treat as "never nudged".
  case "$LAST_NUDGE_EPOCH" in
    ''|*[!0-9]*) LAST_NUDGE_EPOCH="" ;;
  esac

  if [ -z "$LAST_NUDGE_EPOCH" ] || [ "$(( NOW_EPOCH - LAST_NUDGE_EPOCH ))" -ge "$NUDGE_COOLDOWN" ]; then
    printf '%s' "$NOW_EPOCH" > "$NUDGE_STATE_FILE" 2>/dev/null || true
    OUTPUT=$(jq -n \
      '{hookSpecificOutput: {hookEventName: "UserPromptSubmit", additionalContext: "MEMORY REMINDER: It'\''s been at least 15 minutes since your last save. If you'\''ve made decisions, discoveries, or completed significant work, call mem_save now."}}')
  fi
fi

echo "$OUTPUT"
exit 0
