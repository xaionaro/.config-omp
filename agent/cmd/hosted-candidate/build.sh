#!/usr/bin/env bash
# Build the paired Linux arm64 candidate outside the active installation.
set -euo pipefail
here=$(cd -- "$(dirname -- "$0")" && pwd)
root=$(mktemp -d /tmp/omp-hosted-candidate.XXXXXX)
trap 'printf "Candidate stage: %s\n" "$root" >&2' EXIT
mkdir -p "$root"/{src,home,bin,tool}

fetch() {
	curl -fsSL --max-time 30 --output "$2" "$1"
}
check_hash() {
	printf '%s  %s\n' "$1" "$2" | sha256sum --check --status
}

fetch https://codeload.github.com/can1357/oh-my-pi/tar.gz/a5f826f1852f60006122faf97da8a784dee50396 "$root/src.tgz"
fetch https://registry.npmjs.org/@oven/bun-linux-aarch64/-/bun-linux-aarch64-1.4.5.tgz "$root/bun.tgz"
fetch https://registry.npmjs.org/@oh-my-pi/pi-natives-linux-arm64/-/pi-natives-linux-arm64-19.5.0.tgz "$root/native.tgz"
check_hash 329fb0438cd988b8d2792953347e1887e337837af75606b679e1c9f0a2f79f6d "$root/native.tgz"
tar -xzf "$root/src.tgz" --strip-components=1 -C "$root/src"
tar -xzf "$root/bun.tgz" --strip-components=1 -C "$root/tool" package/bin/bun
check_hash 04778f1f42399a69d086853e9c7af4acf574b2f21a43d0dc673853d8b84a2923 "$root/tool/bin/bun"
check_hash 1c1ebb64489579576270a8e955ea0379ef4fce688189d7f0a4b2059c04551a04 "$root/src/bun.lock"
tar -xOzf "$root/native.tgz" package/pi_natives.linux-arm64.node > "$root/src/packages/natives/native/pi_natives.linux-arm64.node"
(
	cd "$root/src"
	git apply "$here/omp-19.5.0.patch"
	export HOME="$root/home" PATH="$root/tool/bin:$PATH"
	bun install --frozen-lockfile
	bun scripts/ci-release-build-binaries.ts --targets linux-arm64
)
install -m 755 "$root/src/packages/coding-agent/binaries/omp-linux-arm64" "$root/bin/omp"
(cd "$here/../omp-hosted" && GOFLAGS= go build -mod=readonly -tags hosted_candidate -o "$root/bin/omp-hosted" .)
(cd "$here/../session-archive" && GOFLAGS= go build -mod=readonly -o "$root/bin/session-archive" .)

# Qualify one open file, not repeated resolutions through a mutable entry.
export HOME="$root/home" PATH="$root/bin:$PATH"
exec 3< "$(command -v omp)"
stat -Lc 'stock device:inode = %d:%i' /proc/self/fd/3
sha256sum /proc/self/fd/3
( exec -a omp /proc/self/fd/3 --version )
( exec -a omp /proc/self/fd/3 --help ) > "$root/help.txt"
grep -F -- --hosted-auto-resume "$root/help.txt"
