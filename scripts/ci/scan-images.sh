#!/usr/bin/env bash
# Scans container images for known vulnerabilities with Grype.
#
#   scripts/ci/scan-images.sh [--image=<reference>]
#
# Without --image: every image the tracked Dockerfiles and compose files take from a registry (the list that
# scripts/ci/check-image-pins.sh --list reads from them, so a new one is scanned without editing a list), and every
# image of BUILDS below. A tracked Dockerfile that BUILDS does not name fails the scan; which files are Dockerfiles is
# decided by scripts/ci/check-image-pins.sh --dockerfiles, the code that also decides which Dockerfiles have their pins
# checked, so a name that is read for pins and not scanned cannot exist. With --image only that reference is pulled and
# scanned.
#
# The exceptions, the OpenVEX document .github/image-scan.openvex.json, are checked first
# (scripts/ci/check-image-exceptions.sh) and then given to Grype with --vex. A statement of status not_affected that
# matches a finding takes it out of the failure; the finding is still listed, marked as excepted. A statement names the
# image by its digest (pkg:oci/<name>@sha256:<digest>, which the exceptions check enforces), and a finding is excepted
# only when the digest of the image that was scanned is one the statement names: whatever Grype itself matched, a
# statement does not cover another image. An image the scan builds (BUILDS) has no digest to name, so nothing excepts
# its findings. With no --image, a statement that names the digest of no scanned image fails the scan: it would
# except nothing.
#
# Grype is the release archive of the version below, checked against its sha256; it needs no account. Its
# vulnerability database is downloaded anew by every run (it has to be current, so it has no fixed digest). The images
# are catalogued and matched on this machine: no image and no package list is sent to a service. No configuration
# file and no GRYPE_* or SYFT_* variable of the caller takes part, and nothing is excluded from the result: a match
# Grype sets aside by one of its own default rules is listed and judged like any other, unless a statement names the
# vulnerability and the digest of the image.
#
# The findings of severity High and Critical, fixed or not, are printed with the build date of the database, and are
# appended to the file named by GITHUB_STEP_SUMMARY when that variable is set. The pulled and built images are left
# on the machine (the built ones as ci-scan:<tag>).
#
# Needs bash, git, curl, tar, sha256sum, python3 and Docker on a linux x86_64 host, and several GB of free disk space
# in TMPDIR for the database.
# Exit status: 0 the scan completed and found no vulnerability of severity Critical for which a fixed version is
# published, exceptions aside; 1 it found one, the exceptions document did not pass, or a statement names no scanned
# image; 2 usage, or the scan could not be
# completed (the Grype archive or the database cannot be downloaded, the archive does not match its sha256, an image
# cannot be pulled, built or scanned).
set -euo pipefail

NAME="scan-images"
SCANNER_VERSION="0.122.1"
SCANNER_SHA256="f1ba7e2917ee1395618de20a98da0aa7c0fb1788927797651047c50502a37538"
SCANNER_URL="https://github.com/anchore/grype/releases/download/v${SCANNER_VERSION}/grype_${SCANNER_VERSION}_linux_amd64.tar.gz"
# product: one entry for every image this repository builds: "<tag> <build context> <Dockerfile> [NAME=value ...]",
# the last part being build arguments. For example BUILDS=("app . Dockerfile" "tool docker docker/tool.Dockerfile").
BUILDS=("api . Dockerfile")
# product: 1 when the repository already takes at least one image from a registry. The list that check-image-pins.sh
# --list prints being empty then means the pin check lost sight of them, and the scan fails instead of passing on the
# built images alone. 0 (the default) lets a repository that takes no image from a registry pass.
REQUIRE_REGISTRY_IMAGE=1

usage() {
    echo "usage: scripts/ci/$NAME.sh [--image=<reference>]" >&2
}

fail() {
    echo "::error::$NAME: $1"
    echo "$NAME: $1" >&2
    exit "${2:-2}"
}

only=""
for arg in "$@"; do
    case $arg in
        --image=?*) only=${arg#--image=} ;;
        -h | --help) usage; exit 0 ;;
        *) usage; fail "unknown argument: $arg" ;;
    esac
done
case $only in
    -*) usage; fail "not an image reference: $only" ;;
esac

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)

work=$(mktemp -d "${TMPDIR:-/tmp}/$NAME.XXXXXX") || fail "no temporary directory"
trap 'rm -rf -- "${work:?}"' EXIT
trap 'exit 2' INT TERM

VEX_FILE=".github/image-scan.openvex.json"
bash "$here/check-image-exceptions.sh" --out="$work/exceptions.tsv" ||
    fail "the exceptions of the image scan did not pass (see above)" 1
# Grype reads the copy that was checked.
cp -- "$ROOT/$VEX_FILE" "$work/vex.json" || fail "the exceptions document could not be copied"

refs=()
builds=()
if [ -n "$only" ]; then
    refs=("$only")
else
    listed=$(bash "$here/check-image-pins.sh" --list) || fail "the images cannot be read from the tracked files (see above)"
    if [ -n "$listed" ]; then
        mapfile -t refs <<<"$listed"
    elif [ "$REQUIRE_REGISTRY_IMAGE" = 1 ]; then
        fail "no image found in the tracked files"
    fi
    builds=("${BUILDS[@]}")
    dockerfiles=$(bash "$here/check-image-pins.sh" --dockerfiles) || fail "the Dockerfiles cannot be listed"
    unlisted=0
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        named=0
        for entry in "${builds[@]}"; do
            read -r _ _ dockerfile _ <<<"$entry"
            [ "$dockerfile" != "$path" ] || named=1
        done
        if [ "$named" = 0 ]; then
            echo "::error file=$path::$NAME: this Dockerfile is not in BUILDS of scripts/ci/$NAME.sh"
            unlisted=$((unlisted + 1))
        fi
    done <<<"$dockerfiles"
    [ "$unlisted" = 0 ] || fail "$unlisted Dockerfile(s) would not be scanned"
fi
if [ ${#refs[@]} -eq 0 ] && [ ${#builds[@]} -eq 0 ]; then
    echo "$NAME: the repository takes and builds no image; nothing to scan"
    exit 0
fi

[ "$(uname -s) $(uname -m)" = "Linux x86_64" ] || fail "only a linux x86_64 host is supported"
for tool in git curl tar sha256sum python3 docker; do
    command -v "$tool" >/dev/null 2>&1 || fail "$tool is needed"
done

for variable in $(compgen -e | grep -E '^(GRYPE|SYFT)_' || true); do
    unset "$variable"
done

curl -sSfL --proto '=https' --retry 3 -o "$work/grype.tar.gz" "$SCANNER_URL" ||
    fail "the Grype archive could not be downloaded"
printf '%s  %s\n' "$SCANNER_SHA256" "$work/grype.tar.gz" | sha256sum -c --status - ||
    fail "the Grype archive does not match its sha256"
tar -xzf "$work/grype.tar.gz" -C "$work" grype || fail "the Grype archive could not be unpacked"

# An explicit, empty configuration file keeps any configuration of the home directory out.
: >"$work/grype.yaml"
export GRYPE_DB_CACHE_DIR="$work/db"
export GRYPE_CHECK_FOR_APP_UPDATE=false
export GRYPE_EXTERNAL_SOURCES_ENABLE=false
export GRYPE_DB_REQUIRE_UPDATE_CHECK=true
grype() { (cd "$work" && ./grype -c "$work/grype.yaml" "$@" </dev/null); }

grype db update >&2 || fail "the vulnerability database could not be downloaded"
built=$(grype db status -o json | python3 -I -c 'import json, sys; s = json.load(sys.stdin); assert s["valid"]; print(s["built"])') ||
    fail "the vulnerability database could not be downloaded or is not valid"
export GRYPE_DB_AUTO_UPDATE=false
echo "$NAME: Grype $SCANNER_VERSION, vulnerability database built $built"

: >"$work/findings.tsv"
: >"$work/scanned.tsv"
: >"$work/used.tsv"
: >"$work/digests.txt"
incomplete=()

not_done() {
    incomplete+=("$1")
    echo "::error::$NAME: $1"
}

# scan <reference in the local Docker> <name in the output> [<the digest the reference is pinned to>]
scan() {
    local reference=$1 label=$2 digest=${3:-}
    [ -z "$digest" ] || printf '%s\n' "$digest" >>"$work/digests.txt"
    if ! grype "docker:$reference" --vex "$work/vex.json" -o json --file "$work/result.json" >"$work/scan.log" 2>&1; then
        tail -n 30 "$work/scan.log" >&2
        not_done "the image could not be scanned: $label"
        return 0
    fi
    if python3 -I - "$work/result.json" "$label" "$work" "$digest" <<'PYTHON'
import json
import sys

result, label, work, digest = sys.argv[1:5]
with open(result, encoding="utf-8") as handle:
    document = json.load(handle)
expires = {}
with open(work + "/exceptions.tsv", encoding="utf-8") as handle:
    for line in handle:
        identifier, named, last = line.rstrip("\n").split("\t")
        expires[identifier, named] = min(last, expires.get((identifier, named), last))


def set_aside_by_statement(match):
    """Grype set the match aside by a statement of the exceptions document; it names that in a rule of its own."""
    return any(rule.get("vex-status") == "not_affected" for rule in match.get("appliedIgnoreRules") or [])


def by_statement(match):
    """A statement names this vulnerability and the digest of this image. It covers a match that Grype set aside,
    whether by a statement or by one of its own default rules (the kernel header package linux-libc-dev is set aside
    that way, and Grype applies no statement to such a match). An image without a digest (a built one) is never
    covered."""
    return (match["vulnerability"]["id"], digest) in expires


matches = [(match, "", False) for match in document["matches"]]
for match in document.get("ignoredMatches") or []:
    if by_statement(match):
        matches.append((match, " (excepted until %s)" % expires[match["vulnerability"]["id"], digest], True))
    elif set_aside_by_statement(match):
        matches.append((match, " (set aside by a statement that does not name this image)", False))
    else:
        matches.append((match, " (set aside by a default rule of Grype)", False))
excepted = {match["vulnerability"]["id"] for match, _, covered in matches if covered}
rows = set()
for match, note, covered in matches:
    vulnerability, artifact = match["vulnerability"], match["artifact"]
    severity = vulnerability.get("severity")
    if severity not in ("High", "Critical"):
        continue
    fix = vulnerability.get("fix") or {}
    versions = ",".join(fix.get("versions") or [])
    fixed = fix.get("state") == "fixed" or bool(versions)
    state = "fixed in " + versions if fixed else (fix.get("state") or "unknown")
    blocks = severity == "Critical" and fixed and not covered
    rows.add((severity, vulnerability["id"], artifact["name"], artifact["version"], state + note, blocks))
rows = sorted(rows, key=lambda row: (row[0] != "Critical", row[1:]))
critical = sum(1 for row in rows if row[0] == "Critical")
blocking = sum(1 for row in rows if row[5])
with open(work + "/findings.tsv", "a", encoding="utf-8") as handle:
    for row in rows:
        handle.write("\t".join((label,) + row[:5]) + "\n")
with open(work + "/scanned.tsv", "a", encoding="utf-8") as handle:
    handle.write("%s\t%d\t%d\t%d\n" % (label, len(rows) - critical, critical, blocking))
with open(work + "/used.tsv", "a", encoding="utf-8") as handle:
    for identifier in sorted(excepted):
        handle.write("%s\t%s\n" % (identifier, digest))
print("scan-images: scanned %s: High %d, Critical %d (blocking: %d)" % (label, len(rows) - critical, critical, blocking))
PYTHON
    then :; else not_done "the result of the scan could not be read: $label"; fi
}

for reference in "${refs[@]}"; do
    echo "$NAME: pulling $reference"
    if docker pull --quiet "$reference" >"$work/pull.log" 2>&1; then
        digest=""
        [[ $reference =~ @(sha256:[0-9a-f]{64})$ ]] && digest=${BASH_REMATCH[1]}
        scan "$reference" "$reference" "$digest"
    else
        tail -n 10 "$work/pull.log" >&2
        not_done "the image could not be pulled: $reference"
    fi
done

for entry in "${builds[@]}"; do
    read -r -a fields <<<"$entry"
    [ ${#fields[@]} -ge 3 ] || fail "an entry of BUILDS needs a tag, a context and a Dockerfile: $entry"
    tag=${fields[0]}
    args=()
    for value in "${fields[@]:3}"; do
        args+=(--build-arg "$value")
    done
    echo "$NAME: building the image built:$tag from ${fields[2]}"
    if docker build "${args[@]}" --file "$ROOT/${fields[2]}" --tag "ci-scan:$tag" "$ROOT/${fields[1]}" \
        </dev/null >"$work/build.log" 2>&1; then
        scan "ci-scan:$tag" "built:$tag"
    else
        tail -n 30 "$work/build.log" >&2
        not_done "the image could not be built: built:$tag"
    fi
done

python3 -I - "$work" "$built" "$SCANNER_VERSION" <<'PYTHON'
import sys

work, built, version = sys.argv[1:4]
with open(work + "/findings.tsv", encoding="utf-8") as handle:
    rows = [line.rstrip("\n").split("\t") for line in handle]
with open(work + "/scanned.tsv", encoding="utf-8") as handle:
    images = [line.rstrip("\n").split("\t") for line in handle]

print()
print("Findings of severity High and Critical (Grype %s, vulnerability database built %s)" % (version, built))
print("image | severity | vulnerability | package | version | fix")
for row in rows:
    print(" | ".join(row))
print()
print("Scanned images: %d" % len(images))
for label, high, critical, blocking in images:
    print("  %s: High %s, Critical %s (blocking: %s)" % (label, high, critical, blocking))

# The summary of a workflow step has a size limit, so it holds one line per vulnerability with the packages and
# images it was found in; every finding is named in it.
grouped = {}
for label, severity, identifier, package, installed, fix in rows:
    entry = grouped.setdefault((severity != "Critical", severity, identifier), (set(), set()))
    entry[0].add("%s %s (%s)" % (package, installed, fix))
    entry[1].add(label)
numbers = {image[0]: str(number) for number, image in enumerate(images, 1)}
with open(work + "/summary.md", "w", encoding="utf-8") as handle:
    handle.write("### Image scan: findings of severity High and Critical\n\n")
    handle.write("Grype %s, vulnerability database built %s.\n\n" % (version, built))
    for label, high, critical, blocking in images:
        handle.write("- image %s: `%s`: High %s, Critical %s (blocking: %s)\n"
                     % (numbers[label], label, high, critical, blocking))
    handle.write("\n```\n")
    for (_, severity, identifier), (packages, labels) in sorted(grouped.items()):
        handle.write("%s %s: %s [images %s]\n" % (severity, identifier, "; ".join(sorted(packages)),
                     ",".join(sorted((numbers[label] for label in labels), key=int))))
    handle.write("```\n")
PYTHON

# A statement for an image that was not scanned excepts nothing: it fails the scan. A statement that matches no finding
# can be removed.
unnamed=0
if [ -z "$only" ] && [ ${#incomplete[@]} -eq 0 ]; then
    while IFS=$'\t' read -r identifier named _; do
        if ! grep -qxF -- "$named" "$work/digests.txt"; then
            echo "::error file=$VEX_FILE::$NAME: the statement for $identifier names the image $named, which no scanned image has; remove it, or write the digest the repository now uses (an image of BUILDS has no digest to name)"
            unnamed=$((unnamed + 1))
        elif ! grep -qxF -- "$identifier"$'\t'"$named" "$work/used.tsv"; then
            echo "::warning::$NAME: the statement for $identifier and the image $named matches no finding"
        fi
    done <"$work/exceptions.tsv"
fi

if [ ${#incomplete[@]} -gt 0 ]; then
    {
        echo
        echo "The scan is incomplete:"
        printf -- '- %s\n' "${incomplete[@]}"
    } | tee -a "$work/summary.md"
fi
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    cat "$work/summary.md" >>"$GITHUB_STEP_SUMMARY" || fail "the findings could not be appended to GITHUB_STEP_SUMMARY"
fi

blocking=$(awk -F '\t' '{ n += $4 } END { print n + 0 }' "$work/scanned.tsv")
if [ ${#incomplete[@]} -gt 0 ]; then
    fail "the scan could not be completed (${#incomplete[@]} image(s))"
fi
if [ "$blocking" -gt 0 ]; then
    echo "::error::$NAME: vulnerabilities of severity Critical with a published fix: $blocking (see the list above)"
fi
if [ "$unnamed" -gt 0 ]; then
    echo "::error::$NAME: $unnamed statement(s) name no scanned image (see above)"
fi
[ "$blocking" -eq 0 ] && [ "$unnamed" -eq 0 ] || exit 1
echo "$NAME: no vulnerability of severity Critical with a published fix, exceptions aside"
