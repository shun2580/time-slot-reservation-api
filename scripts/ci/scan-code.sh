#!/usr/bin/env bash
# Scans the code of this repository with Semgrep CE and the community rules at a fixed commit.
#
#   scripts/ci/scan-code.sh [--base=<commit>]
#
# With a --base commit only the findings added since that commit are judged (a pull request, a push); without one the
# whole tree is scanned and judged (the daily run, a run started by hand, a push that has no earlier commit: --base is
# empty or all zeros). A --base that is given but cannot be read as a commit stops the run; it never falls back to the
# whole tree.
# A finding passes only when an entry of .github/code-scan-exceptions.json covers it; the file, its entries and the
# match are checked by scripts/ci/check-code-exceptions.sh, which also refuses a .semgrepignore. A finding that has no
# reason to be written passes only as a known debt of .github/code-scan-debt.json (a limit that is always the count of
# the debts, 90 days, and only going down: the same script checks it, and in a run with --base it compares it with the
# debt of that commit). In a run with --base every reported finding is new, so the debt covers none and an exception
# covers one only when the entry is not one the base commit had. Semgrep runs in an image referenced by tag and digest,
# without a network.
#
# The scan reads every tracked file of a language of the rules, tests included: Semgrep's own list of ignored paths
# (tests/, test/, vendor/, node_modules/, dist/, build/) is switched off, files of any size are read, and the report
# lists every file Semgrep skipped. Nothing in the repository can narrow the scan: an inline Semgrep suppression comment
# is ignored by the run and refused by the check, a .semgrepignore, a submodule and a file of an extension Semgrep does
# not read (UNREAD_CODE) fail the check, and a file that Semgrep cannot parse is a finding that needs an exception.
#
# Needs bash, git, python3 and Docker, and the whole history when --base is given.
# Exit status: 0 no finding that lacks an exception or a debt; non-zero when there is one, when an exception or the debt
# is broken, expired or (in a whole-tree run) unused, when the debt grew, or when the scan cannot be completed; 2 usage.
set -euo pipefail

NAME="scan-code"
SEMGREP_IMAGE="semgrep/semgrep:1.188.0@sha256:6b9720fe4840fd9469f9189ce61a8cfa5ff6200c786e7ef5a822c3ec58f880c8"
RULES_REPOSITORY="https://github.com/semgrep/semgrep-rules"
RULES_COMMIT="a5ad1714f00c9f7fde980cab0ea1d6dc6d414fd2"
# product: the directories of the rules repository for this product's languages and frameworks, for example
# RULE_DIRS=(php/lang php/laravel) or RULE_DIRS=(javascript/lang typescript/lang). The scan fails while it is empty.
RULE_DIRS=(go/lang go/jwt-go)
# product: globs (on the file name) of code that the web server or the runtime runs but that Semgrep does not read
# by its extension, for example UNREAD_CODE=('*.inc' '*.php[3-8]' '*.phps' '*.pht'). A tracked file that matches fails
# the check. Empty (the default) checks nothing.
UNREAD_CODE=()
# product: globs of code that Semgrep reads only when the extension is written in lower case, for example
# LOWERCASE_ONLY_CODE=('*.php' '*.phtml'): a tracked file with the same name written .PHP or .Phtml fails the check.
LOWERCASE_ONLY_CODE=()

fail() {
    echo "::error::$NAME: $1"
    echo "$NAME: $1" >&2
    exit "${2:-1}"
}

base=""
for arg in "$@"; do
    case $arg in
        --base=*) base=${arg#--base=} ;;
        *) fail "unknown argument: $arg" 2 ;;
    esac
done

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)
cd "$ROOT"

[ ${#RULE_DIRS[@]} -gt 0 ] || fail "no rule directory is chosen; set RULE_DIRS in scripts/ci/$NAME.sh"
# --base is judged once, before the first check. An empty value or one made only of zeros (the "before" of a push that
# creates a branch) means there is no earlier commit: the whole tree is judged. Any other value must be a commit that
# can be read; if it cannot be (the base branch was rewritten or deleted after the event), the run stops, because
# falling back to the whole tree would leave out the comparison with the debt of the base commit.
if [ -n "$base" ] && [[ ! $base =~ ^0+$ ]]; then
    git cat-file -e "${base}^{commit}" 2>/dev/null || fail "the base commit cannot be read: $base"
else
    base=""
fi
# The debt is compared with the debt of that commit.
compare=()
if [ -n "$base" ]; then
    compare=(--base="$base")
fi
# The exceptions, the debt and the override files are checked first, so that a broken file fails before anything is
# fetched.
unread=()
for glob in ${UNREAD_CODE[@]+"${UNREAD_CODE[@]}"}; do unread+=("--unread=$glob"); done
for glob in ${LOWERCASE_ONLY_CODE[@]+"${LOWERCASE_ONLY_CODE[@]}"}; do unread+=("--lowercase-only=$glob"); done
bash "$here/check-code-exceptions.sh" ${unread[@]+"${unread[@]}"} ${compare[@]+"${compare[@]}"} ||
    fail "the exceptions of the code scan did not pass (see above)"

work=$(mktemp -d "${TMPDIR:-/tmp}/$NAME.XXXXXX") || fail "no temporary directory"
trap 'rm -rf -- "${work:?}"' EXIT

git init -q "$work/rules"
git -C "$work/rules" fetch -q --depth 1 "$RULES_REPOSITORY" "$RULES_COMMIT" || fail "the rules could not be fetched"
git -C "$work/rules" checkout -q FETCH_HEAD

configs=()
for dir in "${RULE_DIRS[@]}"; do
    [ -d "$work/rules/$dir" ] || fail "no such directory in the rules repository: $dir"
    configs+=(--config "/rules/$dir")
done

baseline=()
mode="whole"
if [ -n "$base" ]; then
    baseline=(--baseline-commit "$base")
    mode="diff"
fi
if [ "$mode" = diff ]; then
    echo "$NAME: judging the findings added since $base"
else
    echo "$NAME: judging the whole tree"
fi

mkdir "$work/out"
# No --error: Semgrep reports the findings in the JSON, and check-code-exceptions.sh judges them. A non-zero status
# of Semgrep itself means the scan did not complete. The flag after --disable-version-check switches the inline
# suppression comment off, so a comment cannot hide a finding. Its last word is written in two quoted parts: the check
# refuses that word in every scanned file, and a rule that reads any kind of file makes this script a scanned file.
# --x-ignore-semgrepignore-files: no .semgrepignore, and so not Semgrep's default list either, narrows the scan (the
# flag is internal to Semgrep; the image is pinned, so a new version is a change of this file, and a version without the
# flag stops the scan with a usage error). --max-target-bytes=0: no file is skipped for its size. --verbose: the JSON
# lists the files that were skipped, and the check refuses a run that skipped one.
docker run --rm --pull missing --network none --user "$(id -u):$(id -g)" --env HOME=/tmp \
    --volume "$ROOT:/src" --volume "$work/rules:/rules:ro" --volume "$work/out:/out" --workdir /src \
    "$SEMGREP_IMAGE" \
    semgrep scan --metrics=off --disable-version-check --disable-no""sem --x-ignore-semgrepignore-files \
    --max-target-bytes=0 --verbose --json --output /out/semgrep.json \
    "${configs[@]}" "${baseline[@]}" . || fail "the scan could not be completed"

bash "$here/check-code-exceptions.sh" ${unread[@]+"${unread[@]}"} ${compare[@]+"${compare[@]}"} \
    --results="$work/out/semgrep.json" --mode="$mode" ||
    fail "the code scan did not pass (see above)"
