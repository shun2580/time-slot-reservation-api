#!/usr/bin/env bash
# Lints the workflows with actionlint (with shellcheck) and audits them with zizmor.
#
#   scripts/ci/lint-workflows.sh
#
# The tools are release archives of the versions below, checked against their sha256; they need no account. zizmor
# runs offline and without a configuration file, and a configuration file of actionlint is refused.
#
# Needs bash, curl, tar and sha256sum on a linux x86_64 host.
# Exit status: 0 both passed; non-zero when one reports a finding or cannot be run.
set -euo pipefail

NAME="lint-workflows"
ACTIONLINT_VERSION="1.7.12"
ACTIONLINT_SHA256="8aca8db96f1b94770f1b0d72b6dddcb1ebb8123cb3712530b08cc387b349a3d8"
SHELLCHECK_VERSION="0.11.0"
SHELLCHECK_SHA256="b7af85e41cc99489dcc21d66c6d5f3685138f06d34651e6d34b42ec6d54fe6f6"
ZIZMOR_VERSION="1.33.1"
ZIZMOR_SHA256="3e6a301c7a820a2501915f5a9de8c0486da82bdec7965f068477538a98743d43"

fail() {
    echo "::error::$NAME: $1"
    echo "$NAME: $1" >&2
    exit "${2:-1}"
}

[ $# -eq 0 ] || fail "no argument is taken" 2
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)
cd "$ROOT"

for file in .github/actionlint.yaml .github/actionlint.yml; do
    [ ! -e "$file" ] || fail "$file would change what actionlint reports"
done

work=$(mktemp -d "${TMPDIR:-/tmp}/$NAME.XXXXXX") || fail "no temporary directory"
trap 'rm -rf -- "${work:?}"' EXIT

# fetch <file name> <url> <sha256>
fetch() {
    curl -sSfL --proto '=https' --retry 3 -o "$work/$1" "$2" || fail "could not be downloaded: $1"
    printf '%s  %s\n' "$3" "$work/$1" | sha256sum -c --status - || fail "does not match its sha256: $1"
}

fetch actionlint.tar.gz "https://github.com/rhysd/actionlint/releases/download/v${ACTIONLINT_VERSION}/actionlint_${ACTIONLINT_VERSION}_linux_amd64.tar.gz" "$ACTIONLINT_SHA256"
fetch shellcheck.tar.gz "https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/shellcheck-v${SHELLCHECK_VERSION}.linux.x86_64.tar.gz" "$SHELLCHECK_SHA256"
fetch zizmor.tar.gz "https://github.com/zizmorcore/zizmor/releases/download/v${ZIZMOR_VERSION}/zizmor-x86_64-unknown-linux-gnu.tar.gz" "$ZIZMOR_SHA256"
tar -xzf "$work/actionlint.tar.gz" -C "$work" actionlint
tar -xzf "$work/shellcheck.tar.gz" -C "$work" --strip-components=1 "shellcheck-v${SHELLCHECK_VERSION}/shellcheck"
tar -xzf "$work/zizmor.tar.gz" -C "$work" zizmor

status=0
echo "$NAME: actionlint $ACTIONLINT_VERSION"
"$work/actionlint" -color -shellcheck "$work/shellcheck" || status=1
echo "$NAME: zizmor $ZIZMOR_VERSION"
"$work/zizmor" --offline --no-config . || status=1
[ "$status" = 0 ] || fail "the workflows did not pass (see above)"
echo "$NAME: passed"
