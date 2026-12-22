#!/usr/bin/env bash
# Check the licences of the third-party packages of every module here, tests
# included. This library is MIT: a GPL or AGPL dependency, or one without a
# licence, would make it unusable as such. Usage: scripts/licenses.sh
#
# A dependency outside ALLOWED needs a line in scripts/license-exceptions.txt,
# written after reading its licence. The line names one exact version, so an
# update is looked at again.
# GO_LICENSES=<path> uses that go-licenses binary instead of installing one.
set -euo pipefail
cd "$(dirname "$0")/.."

ALLOWED="MIT BSD-2-Clause BSD-3-Clause Apache-2.0 ISC 0BSD"
MODULES=". otel temporal"
OSES="linux darwin windows"
VERSION=v2.0.1

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if [ -z "${GO_LICENSES:-}" ]; then
  GOBIN=$work go install "github.com/google/go-licenses/v2@$VERSION"
  GO_LICENSES=$work/go-licenses
fi

# Rows are: package, version, licence (tab separated).
printf '{{range .}}{{.Name}}\t{{.Version}}\t{{.LicenseName}}\n{{end}}' >"$work/rows.tpl"
for module in $MODULES; do
  own=$(cd "$module" && go list -m)
  for os in $OSES; do
    (cd "$module" && GOOS=$os CGO_ENABLED=0 GOFLAGS=-tags=integration \
      "$GO_LICENSES" report ./... --include_tests --template "$work/rows.tpl") >"$work/all" 2>"$work/err" ||
      { tail -20 "$work/err" >&2; echo "go-licenses failed for $own on $os" >&2; exit 1; }
    awk -F'\t' -v own="$own" '$1 != own && index($1, own "/") != 1' "$work/all" >"$work/deps"
    [ -s "$work/deps" ] || { echo "no dependency found for $own on $os: the check did not work" >&2; exit 1; }
    cat "$work/deps" >>"$work/rows"
  done
done

sort -u "$work/rows" | awk -F'\t' -v allowed="$ALLOWED" '
  BEGIN { n = split(allowed, a, " "); for (i = 1; i <= n; i++) ok[a[i]] = 1 }
  FNR == NR { if ($0 !~ /^[[:space:]]*(#|$)/) { if (NF != 4 || $4 == "") { print "bad exceptions line: " $0; bad = 1 } name[++m] = $1; ver[m] = $2; lic[m] = $3 } next }
  {
    total++
    if ($3 in ok) next
    for (i = 1; i <= m; i++)
      if (($1 == name[i] || index($1, name[i] "/") == 1) && $2 == ver[i] && $3 == lic[i]) { used[i] = 1; excepted++; next }
    printf "licence not allowed: %s %s: %s\n", $1, $2, $3; bad = 1
  }
  END {
    for (i = 1; i <= m; i++) if (!used[i]) printf "note: exception not needed any more: %s %s\n", name[i], ver[i]
    if (bad) { print "Replace the dependency, or read its licence and add a line to scripts/license-exceptions.txt."; exit 1 }
    printf "licences: %d packages checked, %d by exception\n", total, excepted
  }' scripts/license-exceptions.txt -
