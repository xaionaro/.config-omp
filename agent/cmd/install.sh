#!/bin/sh
# Builds omp-hosted and session-archive from the go.work workspace here into a staging dir, provisions the hosted
# sessions root once, validates the resulting layout with the staged session-archive, and only then publishes the
# binaries into ~/.local/bin. On refusal nothing is published and only what this run created is removed.
# GOFLAGS is cleared for the build alone: workspace mode refuses a user-wide -mod=mod.
set -eu
cd "$(dirname "$0")"
# The ordinary publisher never builds the private paired wrapper. Refuse publication against an unqualified
# stock authority before creating or replacing installed artifacts.
if ! stock_help="$(omp --help)" || ! printf '%s\n' "$stock_help" | grep -q -F -- --hosted-auto-resume; then
	echo "install.sh: stock omp lacks hosted auto-resume support; nothing installed" >&2
	exit 1
fi

bin="$HOME/.local/bin"
mkdir -p "$bin"
stage="$(mktemp -d "$bin/.install.XXXXXX")"
trap 'rm -rf "$stage"' EXIT
for cmd in omp-hosted session-archive; do
	(cd "$cmd" && GOFLAGS= go build -o "$stage/$cmd" .)
done

# The hosted root must share the backup's filesystem, so its journals move by atomic rename. When it does not exist
# yet, it becomes a symlink to a fresh sibling of omp's resolved sessions root, which shares that filesystem when the
# sessions root does. An existing root, or an existing sibling, is never repurposed.
agent="$HOME/.omp/agent"
hosted="$agent/hosted-sessions"
created=""
if [ ! -e "$hosted" ] && [ ! -L "$hosted" ] && [ -d "$agent/sessions" ]; then
	sessions="$(realpath "$agent/sessions")"
	target="$(dirname "$sessions")/omp-hosted-sessions"
	if [ -e "$target" ]; then
		echo "install.sh: $target exists; not provisioning $hosted" >&2
		exit 1
	fi
	mkdir -m 700 "$target"
	ln -s "$target" "$hosted"
	created="$target"
fi
# hosted-dir, the layout's validation owner, refuses a hosted root off the backup filesystem or nested with the
# sessions root.
if ! "$stage/session-archive" hosted-dir -cwd "$HOME" >/dev/null; then
	if [ -n "$created" ]; then
		rm "$hosted"
		rmdir "$created"
	fi
	echo "install.sh: hosted layout refused; nothing installed" >&2
	exit 1
fi
for cmd in omp-hosted session-archive; do
	mv -f "$stage/$cmd" "$bin/$cmd"
done
