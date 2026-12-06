#!/bin/sh
# Fake `agy --input-format stream-json --output-format stream-json`: records
# argv in $FAKE_LOG and stdin in $FAKE_LOG.stdin, then prints an agy
# stream-json result event.
# FAKE_RESULT is the response text (newlines and literal \n decode as newlines),
# FAKE_CONV the conversation_id (default conv-1 or the --conversation value;
# set FAKE_NO_CONV=1 for an empty conversation_id), FAKE_STATUS the status
# (default SUCCESS), FAKE_ERROR the error string, FAKE_INPUT input_tokens
# (default 1000), FAKE_CACHE_READ cache_read_tokens (default 0), FAKE_DENIED=1
# adds a denied_actions entry, FAKE_EXIT the exit code, FAKE_SLEEP a delay,
# FAKE_NOJSON=1 prints non-JSON output.
if [ -n "$FAKE_LOG" ]; then
  printf '%s\n' "$*" >> "$FAKE_LOG"
  cat > "$FAKE_LOG.stdin"
else
  cat > /dev/null
fi
conv=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--conversation" ]; then conv="$a"; fi
  prev="$a"
done
if [ -n "$FAKE_SLEEP" ]; then sleep "$FAKE_SLEEP"; fi
if [ "$FAKE_NOJSON" = 1 ]; then
  echo "agy: session broke"
  exit "${FAKE_EXIT:-0}"
fi
if [ "$FAKE_NO_CONV" = 1 ]; then
  conv=""
else
  [ -n "$conv" ] || conv="${FAKE_CONV:-conv-1}"
fi
status="${FAKE_STATUS:-SUCCESS}"
result=$(printf '%s' "$FAKE_RESULT" | sed 's/"/\\"/g' | awk 'NR > 1 { printf "\\n" } { printf "%s", $0 }')
errstr=$(printf '%s' "$FAKE_ERROR" | sed 's/"/\\"/g' | awk 'NR > 1 { printf "\\n" } { printf "%s", $0 }')
denied=""
if [ "$FAKE_DENIED" = 1 ]; then
  denied=',"denied_actions":[{"action":"command","display_name":"Bash"}]'
fi
printf '%s\n' "{\"event\":\"init\",\"conversation_id\":\"$conv\",\"init\":{\"permission_mode\":\"request-review\"}}"
printf '%s\n' "{\"event\":\"result\",\"result\":{\"conversation_id\":\"$conv\",\"status\":\"$status\",\"response\":\"$result\",\"error\":\"$errstr\",\"usage\":{\"input_tokens\":${FAKE_INPUT:-1000},\"cache_read_tokens\":${FAKE_CACHE_READ:-0}}$denied}}"
exit "${FAKE_EXIT:-0}"
