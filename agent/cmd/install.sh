#!/bin/sh
# Builds and installs omp-hosted and session-archive into ~/.local/bin from the go.work workspace here.
# GOFLAGS is cleared for the build alone: workspace mode refuses a user-wide -mod=mod.
set -eu
cd "$(dirname "$0")"
for cmd in omp-hosted session-archive; do
	(cd "$cmd" && GOFLAGS= go build -o "$HOME/.local/bin/$cmd" .)
done
