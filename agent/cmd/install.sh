#!/bin/sh
# Builds and installs omp-hosted and session-archive into ~/.local/bin from the go.work workspace here, and
# provisions the hosted sessions root once.
# GOFLAGS is cleared for the build alone: workspace mode refuses a user-wide -mod=mod.
set -eu
cd "$(dirname "$0")"
for cmd in omp-hosted session-archive; do
	(cd "$cmd" && GOFLAGS= go build -o "$HOME/.local/bin/$cmd" .)
done

# The hosted root must share the backup's filesystem, so its journals move by atomic rename. When it does not exist
# yet, it becomes a symlink to a fresh sibling of omp's resolved sessions root, which shares that filesystem when the
# sessions root does. An existing root, or an existing sibling, is never repurposed.
agent="$HOME/.omp/agent"
hosted="$agent/hosted-sessions"
if [ ! -e "$hosted" ] && [ ! -L "$hosted" ] && [ -d "$agent/sessions" ]; then
	sessions="$(realpath "$agent/sessions")"
	target="$(dirname "$sessions")/omp-hosted-sessions"
	if [ -e "$target" ]; then
		echo "install.sh: $target exists; not provisioning $hosted" >&2
		exit 1
	fi
	mkdir -m 700 "$target"
	ln -s "$target" "$hosted"
fi
# hosted-dir refuses a hosted root off the backup filesystem or nested with the sessions root.
"$HOME/.local/bin/session-archive" hosted-dir -cwd "$HOME" >/dev/null
