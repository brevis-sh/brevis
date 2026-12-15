#!/usr/bin/env bash
# No Go module calls a known vulnerability.
#
# On 2026-12-15 gateway 0.37.1 shipped with golang.org/x/net v0.63.0, whose
# IDNA code burns CPU on a crafted host name (GO-2026-7051), reached from the
# gateway's own token sync; the SDK CLI also carried a klauspost/compress that
# panics on a crafted frame (GO-2026-6865). Every gate was green. Dependabot
# alerts are off in this repository and gosec does not read the vulnerability
# database, so nothing that ran could have said so.
#
# govulncheck reports only what the code can REACH, so a red here is a call
# path, not a line in a go.sum. It checks every module, because each one is
# released on its own and a consumer gets its go.mod, not the root's.
#
# A new advisory can turn this red on a change that did not touch a
# dependency: that is the point. Fix it by raising the module's requirement to
# the version govulncheck names under "Fixed in".
set -uo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"
GOVULNCHECK_VERSION="${GOVULNCHECK_VERSION:-v1.11.0}"

failed=0
# testdata modules are fixtures a test builds, not code anybody ships.
# duckdb_arrow is sdk/duck's build tag (duckdb-go's Arrow API); without it that
# module does not compile, and no other module has a file under it.
while IFS= read -r mod; do
  dir="$(dirname "$mod")"
  if out="$(cd "$dir" && go run "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION" -tags duckdb_arrow ./... 2>&1)"; then
    echo "✅ $dir"
  else
    echo "::error::$dir calls a known vulnerability (or govulncheck could not run)"
    echo "$out" | sed 's/^/    /'
    failed=1
  fi
done < <(git ls-files '*go.mod' | grep -v '/testdata/' | sort)

exit "$failed"
