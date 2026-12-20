#!/bin/bash
set -euo pipefail

# PreToolUse hook for Bash commands.
# Reads JSON from stdin, parses the command field, blocks destructive patterns.
# Exit 0 = allow, Exit 1 = block.

INPUT=$(cat /dev/stdin)
COMMAND=$(echo "$INPUT" | python3 -c "import sys,json; print(json.load(sys.stdin).get('input',{}).get('command',''))" 2>/dev/null || echo "")

if [[ -z "$COMMAND" ]]; then
    exit 0
fi

BLOCKED=""

# Destructive filesystem operations (matching literal $HOME in user commands)
# shellcheck disable=SC2016
if grep -qE 'rm\s+(-[a-zA-Z]*f[a-zA-Z]*\s+)?(-[a-zA-Z]*r[a-zA-Z]*\s+)?(\/|\/\*|~|\$HOME)\b' <<<"$COMMAND"; then
    BLOCKED="Destructive rm command targeting root, home, or wildcard"
fi

# Force push
if grep -qE 'git\s+push\s+.*(-f|--force)' <<<"$COMMAND"; then
    BLOCKED="git push --force"
fi

# Hard reset
if grep -qE 'git\s+reset\s+--hard' <<<"$COMMAND"; then
    BLOCKED="git reset --hard"
fi
if grep -qE 'git\s+clean\s+-[a-zA-Z]*f' <<<"$COMMAND"; then
    BLOCKED="git clean -f"
fi
if grep -qE 'git\s+checkout\s+\.$' <<<"$COMMAND"; then
    BLOCKED="git checkout . (discards all changes)"
fi
if grep -qE 'git\s+restore\s+\.$' <<<"$COMMAND"; then
    BLOCKED="git restore . (discards all changes)"
fi

# Dangerous permissions
if grep -qE 'chmod\s+(-R\s+)?777' <<<"$COMMAND"; then
    BLOCKED="chmod 777"
fi

# Disk destruction
if grep -qE '>\s*/dev/sd' <<<"$COMMAND"; then
    BLOCKED="Write to raw disk device"
fi
if grep -qE 'mkfs\.' <<<"$COMMAND"; then
    BLOCKED="Format filesystem"
fi
if grep -qE 'dd\s+if=/dev/(zero|random)' <<<"$COMMAND"; then
    BLOCKED="dd from zero/random device"
fi

# Fork bomb
if grep -qF ':(){ :|:& };:' <<<"$COMMAND"; then
    BLOCKED="Fork bomb"
fi

# Environment destruction
if grep -qE '(unset\s+PATH|PATH=\s*$)' <<<"$COMMAND"; then
    BLOCKED="PATH destruction"
fi

# Pipe to shell
if grep -qE '(curl|wget)\s.*\|\s*(sh|bash)' <<<"$COMMAND"; then
    BLOCKED="Pipe remote content to shell"
fi

if [[ -n "$BLOCKED" ]]; then
    echo "BLOCKED: $BLOCKED" >&2
    echo "Command: $COMMAND" >&2
    exit 1
fi

exit 0
