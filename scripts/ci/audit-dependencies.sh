#!/usr/bin/env bash
# Requires a tracked lock file for every tracked dependency manifest and audits the locked packages against the
# published advisories.
#
#   scripts/ci/audit-dependencies.sh [--list]
#
# The ecosystems are chosen by the tracked files:
#   - composer.json  needs composer.lock beside it. "composer audit --locked" runs on copies of the two files, with
#     the "config" and "repositories" keys removed from the copy, so that no setting of the project silences an
#     advisory and the advisories come from packagist.org.
#   - package.json   needs package-lock.json beside it. "npm audit --package-lock-only --audit-level=high" runs on
#     copies of the two files, development, optional and peer dependencies included, against registry.npmjs.org.
#     No .npmrc takes part.
#   - go.mod         needs go.sum beside it as soon as it requires a module. "govulncheck" (a fixed version, checked
#     against the Go checksum database) runs on the host with the Go toolchain on the PATH, test code included. It
#     reports the known vulnerabilities of the standard library and of the required modules that the code can reach.
#   - a manifest or lock file of another ecosystem fails the check: add its audit to this script first.
# Nothing is installed and no package script runs. The composer and npm audits run in images referenced by tag and digest.
# HTTPS_PROXY, HTTP_PROXY and NO_PROXY are passed into the containers when they are set. The names and versions of
# the locked packages are what the audits send to the registries.
#
# There are no exceptions to an advisory: update the package.
#
# --list prints the checks that would run, one "<ecosystem> <directory>" per line, after the lock file checks.
#
# Needs bash, git and python3 (standard library only) on the host; Docker to audit composer and npm; Go to audit go.mod.
# Exit status: 0 every manifest has its lock file and no audit failed; 1 otherwise, also when an audit cannot be
# completed; 2 usage.
set -euo pipefail

NAME="audit-dependencies"
COMPOSER_IMAGE="composer:2@sha256:5b2137f112f939a92788ceb5e55f54859d9dbf467a44037cf7760bdda949f365"
NODE_IMAGE="node:24-alpine@sha256:da569d43a16b0fb87cfd57abdbf55e8bf7175a19683ebca4328bbddb68061a4c"
NPM_REGISTRY="https://registry.npmjs.org/"
GOVULNCHECK="golang.org/x/vuln/cmd/govulncheck@v1.11.0"
# product: directories of npm workspace members, whose packages are locked by the lock file of the workspace root,
# for example NPM_WORKSPACE_MEMBERS=(packages/a packages/b).
NPM_WORKSPACE_MEMBERS=()

fail() {
    echo "::error::$NAME: $1"
    echo "$NAME: $1" >&2
    exit "${2:-1}"
}

list=0
for arg in "$@"; do
    case $arg in
        --list) list=1 ;;
        *) fail "unknown argument: $arg" 2 ;;
    esac
done

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)
cd "$ROOT"

tracked() {
    git ls-files --error-unmatch -- ":(literal)$1" >/dev/null 2>&1
}

is_workspace_member() {
    local member
    for member in "${NPM_WORKSPACE_MEMBERS[@]}"; do
        [ "$member" != "$1" ] || return 0
    done
    return 1
}

files=()
while IFS= read -r -d '' path; do
    files+=("$path")
done < <(git ls-files -z)
[ ${#files[@]} -gt 0 ] || fail "no tracked file; run this in a checkout of the repository"

checks=()
problems=0
problem() {
    echo "::error file=$1::$NAME: $2"
    problems=$((problems + 1))
}

for path in "${files[@]}"; do
    base=${path##*/}
    prefix=${path%"$base"} # "" at the root, otherwise "<directory>/"
    dir=${prefix%/}
    dir=${dir:-.}
    case $base in
        composer.json)
            if tracked "${prefix}composer.lock"; then
                checks+=("composer $dir")
            else
                problem "$path" "composer.lock is not tracked beside this file"
            fi
            ;;
        package.json)
            if tracked "${prefix}package-lock.json"; then
                checks+=("npm $dir")
            elif ! is_workspace_member "$dir"; then
                problem "$path" "package-lock.json is not tracked beside this file"
            fi
            ;;
        go.mod)
            if tracked "${prefix}go.sum" || ! grep -qE '^[[:space:]]*require([[:space:]]|\()' "$path"; then
                checks+=("go $dir")
            else
                problem "$path" "go.sum is not tracked beside this file"
            fi
            ;;
        # product: replace a line of this list by a lock file check and an audit when the product uses it.
        yarn.lock | pnpm-lock.yaml | Cargo.toml | Gemfile | pyproject.toml | Pipfile | setup.py | \
            requirements*.txt | pom.xml | build.gradle | build.gradle.kts | *.csproj | mix.exs | pubspec.yaml)
            problem "$path" "no audit is set up for this kind of file; add it to scripts/ci/$NAME.sh"
            ;;
    esac
done

[ "$problems" -eq 0 ] || fail "$problems manifest(s) cannot be audited (see above)"
if [ "$list" = 1 ]; then
    [ ${#checks[@]} -eq 0 ] || printf '%s\n' "${checks[@]}"
    exit 0
fi
if [ ${#checks[@]} -eq 0 ]; then
    echo "$NAME: no dependency manifest is tracked; nothing to audit"
    exit 0
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/$NAME.XXXXXX") || fail "no temporary directory"
trap 'rm -rf -- "${work:?}"' EXIT

# run_in <image> <directory with the two copies> <command>...
run_in() {
    local image=$1 input=$2
    shift 2
    docker run --rm --user "$(id -u):$(id -g)" --env HOME=/tmp --env COMPOSER_HOME=/tmp/composer \
        --env HTTPS_PROXY --env HTTP_PROXY --env NO_PROXY \
        --volume "$input:/input:ro" --entrypoint sh "$image" -euc '
            mkdir /tmp/audit
            cp /input/* /tmp/audit/
            cd /tmp/audit
            exec "$@"
        ' sh "$@"
}

failed=()
number=0
for check in "${checks[@]}"; do
    ecosystem=${check%% *}
    dir=${check#* }
    number=$((number + 1))
    input="$work/$number"
    mkdir "$input"
    echo "$NAME: auditing the $ecosystem packages locked in $dir"
    case $ecosystem in
        composer)
            cp -- "$dir/composer.lock" "$input/composer.lock"
            if ! python3 -I -c '
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    document = json.load(handle)
for key in ("config", "repositories"):
    document.pop(key, None)
with open(sys.argv[2], "w", encoding="utf-8") as handle:
    json.dump(document, handle)
' "$dir/composer.json" "$input/composer.json"; then
                failed+=("$check (composer.json cannot be read)")
                continue
            fi
            run_in "$COMPOSER_IMAGE" "$input" composer audit --locked --no-interaction --no-plugins --no-scripts ||
                failed+=("$check")
            ;;
        npm)
            cp -- "$dir/package.json" "$input/package.json"
            cp -- "$dir/package-lock.json" "$input/package-lock.json"
            run_in "$NODE_IMAGE" "$input" npm audit --package-lock-only --audit-level=high \
                --include=dev --include=optional --include=peer \
                "--registry=$NPM_REGISTRY" --update-notifier=false \
                --fetch-retries=2 --fetch-retry-mintimeout=1000 --fetch-retry-maxtimeout=5000 --fetch-timeout=60000 ||
                failed+=("$check")
            ;;
        go)
            (cd -- "$dir" && GOFLAGS=-mod=readonly go run "$GOVULNCHECK" -test ./...) || failed+=("$check")
            ;;
    esac
done

if [ ${#failed[@]} -gt 0 ]; then
    printf '%s\n' "${failed[@]}" >&2
    fail "${#failed[@]} audit(s) did not pass: an advisory, or the audit could not be completed (see above)"
fi
echo "$NAME: ${#checks[@]} audit(s) passed"
