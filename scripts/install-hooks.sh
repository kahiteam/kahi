#!/bin/bash
set -euo pipefail

# Install git hooks and make Claude Code hooks executable.

PROJECT_ROOT=$(git rev-parse --show-toplevel 2>/dev/null || { echo "Not in a git repository." >&2; exit 1; })

echo "Installing hooks for: $PROJECT_ROOT"

# Copy git hooks
GIT_HOOKS_DIR="$PROJECT_ROOT/.git/hooks"
mkdir -p "$GIT_HOOKS_DIR"

for hook in pre-commit commit-msg; do
    src="$PROJECT_ROOT/scripts/hooks/$hook"
    dst="$GIT_HOOKS_DIR/$hook"
    if [[ -f "$src" ]]; then
        cp "$src" "$dst"
        chmod +x "$dst"
        echo "  Installed: $hook"
    else
        echo "  Skipped (not found): $src"
    fi
done

echo "Done."
