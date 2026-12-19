#!/usr/bin/env bash
# Scans the whole history of this repository for secrets with gitleaks.
#
#   scripts/ci/scan-secrets.sh
#
# gitleaks is the release archive of the version below, checked against its sha256; it needs no account. A tracked
# or untracked .gitleaks.toml or .gitleaksignore at the root is refused, and inline "gitleaks:allow" comments are
# ignored. Findings are printed with the secret redacted.
#
# Needs bash, git, curl, tar and sha256sum on a linux x86_64 host, and the whole history (fetch-depth: 0).
# Exit status: 0 no secret found; non-zero when one is found or the scan cannot be completed.
set -euo pipefail

NAME="scan-secrets"
GITLEAKS_VERSION="8.30.1"
GITLEAKS_SHA256="551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb"
GITLEAKS_URL="https://github.com/gitleaks/gitleaks/releases/download/v${GITLEAKS_VERSION}/gitleaks_${GITLEAKS_VERSION}_linux_x64.tar.gz"

fail() {
    echo "::error::$NAME: $1"
    echo "$NAME: $1" >&2
    exit "${2:-1}"
}

[ $# -eq 0 ] || fail "no argument is taken" 2
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)
cd "$ROOT"

for file in .gitleaks.toml .gitleaksignore; do
    [ ! -e "$file" ] || fail "$file would change what the secret scan reports"
done
[ "$(git rev-parse --is-shallow-repository)" = false ] || fail "the history is shallow; check out with fetch-depth: 0"

work=$(mktemp -d "${TMPDIR:-/tmp}/$NAME.XXXXXX") || fail "no temporary directory"
trap 'rm -rf -- "${work:?}"' EXIT

curl -sSfL --proto '=https' --retry 3 -o "$work/gitleaks.tar.gz" "$GITLEAKS_URL" ||
    fail "the gitleaks archive could not be downloaded"
printf '%s  %s\n' "$GITLEAKS_SHA256" "$work/gitleaks.tar.gz" | sha256sum -c --status - ||
    fail "the gitleaks archive does not match its sha256"
tar -xzf "$work/gitleaks.tar.gz" -C "$work" gitleaks || fail "the gitleaks archive could not be unpacked"

# A configuration in the environment would take the place of the default rules.
unset GITLEAKS_CONFIG GITLEAKS_CONFIG_TOML
"$work/gitleaks" git --redact --no-banner --verbose --ignore-gitleaks-allow --exit-code 1 .
