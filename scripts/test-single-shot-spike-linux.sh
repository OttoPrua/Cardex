#!/usr/bin/env bash
# Run native Linux amd64 acceptance with a socket-denying seccomp filter
# inherited by the test process, scheduler, host, fake Cursor and verifier.
set -euo pipefail
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
cd "$repo"
go_bin=$(command -v go)
tool_path="$(dirname "$go_bin"):/usr/local/bin:/usr/bin:/bin"
gocache=$(GOTOOLCHAIN=local GOPROXY=off "$go_bin" env GOCACHE)
modcache=$(GOTOOLCHAIN=local GOPROXY=off "$go_bin" env GOMODCACHE)
head=$(git rev-parse HEAD)
tree=$(git rev-parse HEAD^{tree})
if [[ "$(uname -s)/$(uname -m)" != Linux/x86_64 ]]; then
  echo "native receipt harness requires Linux amd64" >&2; exit 2
fi
if [[ -n "$(git status --porcelain)" ]]; then
  echo "native receipt requires a clean candidate" >&2; exit 2
fi
t=$(mktemp -d)
trap 'chmod -R u+w -- "$t" 2>/dev/null || true; rm -rf -- "$t"' EXIT
mkdir -p "$t"/{home,config,tmp,data,cache}
"${CC:-cc}" -std=c11 -Wall -Wextra -Werror scripts/testdata/single-shot-no-sockets-linux-amd64.c -o "$t/offline"
offline() {
  "$t/offline" /usr/bin/env -i PATH="$tool_path" HOME="$t/home" XDG_CONFIG_HOME="$t/config" \
    XDG_CACHE_HOME="$t/cache" TMPDIR="$t/tmp" CARDEX_HOME="$t/data" GOCACHE="$gocache" GOMODCACHE="$modcache" \
    GOTOOLCHAIN=local GOFLAGS=-buildvcs=false GOPROXY=off GOSUMDB=off GIT_CONFIG_NOSYSTEM=1 \
    GIT_AUTHOR_NAME=CardeX-Fixture GIT_AUTHOR_EMAIL=fixture@cardex.invalid \
    GIT_COMMITTER_NAME=CardeX-Fixture GIT_COMMITTER_EMAIL=fixture@cardex.invalid \
    TZ=UTC LANG=C.UTF-8 CARDEX_SPIKE_TEST_BINARY="$t/cardex" "$@"
}
printf 'head=%s tree=%s\n' "$head" "$tree"
offline go version
offline go build -trimpath -ldflags "-X main.revision=$head" -o "$t/cardex" ./cmd/cardex
offline "$t/cardex" version
sha256sum "$t/cardex" | sed 's#  .*#  cardex-linux-amd64#'
offline go test -count=1 -v -run '^TestSingleShotSpikeOffline' ./internal/sched
test "$head" = "$(git rev-parse HEAD)"
test "$tree" = "$(git rev-parse HEAD^{tree})"
test -z "$(git status --porcelain)"
if [[ $# -gt 0 ]]; then
  cp -- "$t/cardex" "$1"
fi
