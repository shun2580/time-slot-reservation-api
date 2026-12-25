#!/usr/bin/env bash
# Checks that the tests really ran: at least one test was executed, none was skipped, and no fewer were executed than at
# the base commit.
#
#   scripts/ci/check-test-count.sh [--base=<commit>]
#
# Run it after scripts/ci/test.sh. Several test tools print "no tests" and still exit 0, and a change that deletes tests
# can leave a green check, so the count is read from the tools' own result files and never from a number kept by hand:
# scripts/ci/test.sh writes JUnit XML into test-results/ at the root of the repository (any number of *.xml files, in any
# depth), and this script counts the <testcase> elements that have no <skipped> child. That is the number of tests
# "executed": a test that failed counts, a skipped one does not.
#
# One skipped test at the head fails the check, with or without --base (the base commit is only counted, its skips do not
# matter). "Skipped" is what the result files say, in any of these ways:
#   * a <testcase> with a <skipped> child (bats, pytest, Node.js, Go through a JUnit converter, PHPUnit). A tool may
#     write an expected failure, a "todo" or an incomplete test this way too: they count as skipped;
#   * a <testsuite> or <testsuites> whose "skipped" or "disabled" attribute is not 0 although no <testcase> under it has
#     a <skipped> child;
#   * a <testsuite> with a "file" attribute that names a PHP file and no <testcase> under it whose "class" attribute is
#     the suite's name: PHPUnit writes a test class that is skipped in setUpBeforeClass() this way, and nothing else in the
#     file says it was skipped. PHPUnit does not close that suite before the next class, so the suite of the skipped class
#     can hold the suites and test cases of the classes that ran after it.
#
# It fails when git tracks any file under test-results/ (a result file committed by mistake would be counted in a fresh
# clone even if no test ran; keep test-results/ in .gitignore), when git cannot be asked (not a git repository, or no git),
# when test-results/ is missing or holds no XML file, when a file cannot be read as JUnit XML (a DOCTYPE or an entity
# declaration is refused), when fewer than one test was executed, and when the head has a skipped test.
#
# With --base=<commit> (a pull request) it also runs scripts/ci/test.sh of that commit in a separate checkout, counts
# what that run wrote, and fails when the head executed fewer tests than the base commit. The base count is a number of
# this run, not a file of the repository: nothing a change edits can lower it. If the base commit tracks files under
# test-results/ they are removed from the separate checkout before its tests run (a notice), so the base count is only what
# its own scripts/ci/test.sh wrote: failing on it would block the very change that untracks them, and keeping them would
# inflate the base count. The base has no count (a notice, and only
# the rules on the head apply) when the base commit has no scripts/ci/test.sh, or its run wrote no readable result.
# Without --base (a push to main, a run by hand) only the rules on the head apply. A base commit that is not in the
# clone fails the check: check out the whole history (fetch-depth: 0).
#
# Needs bash, git and python3. Exit status: 0 every rule holds; 1 a rule is broken or a result cannot be read; 2 usage.
set -euo pipefail

NAME="check-test-count"
RESULTS="test-results"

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

# count_results <directory>: prints "files cases skipped executed hidden" on the first line, then one line for each
# skipped test or suite (at most 20), and returns 0; or says why it cannot and returns 1. "hidden" is the number of
# suites that were skipped without any <testcase> saying so (see the head of this file).
count_results() {
    python3 -I - "$1" <<'PYTHON'
import os
import sys
import xml.etree.ElementTree as ET

directory = sys.argv[1]
if not os.path.isdir(directory):
    print("no result directory at %s" % directory, file=sys.stderr)
    sys.exit(1)

paths = []
for folder, _, names in os.walk(directory):
    for name in names:
        if name.endswith(".xml"):
            paths.append(os.path.join(folder, name))
paths.sort()
if not paths:
    print("no *.xml result file under %s" % directory, file=sys.stderr)
    sys.exit(1)

cases = skipped = hidden = 0
found = []


def note(path, what):
    # The names come from the result files: keep each on one short line.
    text = "".join(c if c.isprintable() else " " for c in "%s: %s" % (path, what))
    found.append(text[:300])


def reports_skips(element):
    return any(element.get(key, "").strip() not in ("", "0") for key in ("skipped", "disabled"))


for path in paths:
    shown = os.path.relpath(path, directory)
    try:
        with open(path, "rb") as handle:
            data = handle.read()
    except OSError as error:
        print("%s cannot be read: %s" % (shown, error.strerror), file=sys.stderr)
        sys.exit(1)
    lowered = data.lower()
    if b"<!doctype" in lowered or b"<!entity" in lowered:
        print("%s declares a DOCTYPE or an entity, which is not read" % shown, file=sys.stderr)
        sys.exit(1)
    try:
        root = ET.fromstring(data)
    except ET.ParseError as error:
        print("%s is not well-formed XML: %s" % (shown, error), file=sys.stderr)
        sys.exit(1)
    if root.tag not in ("testsuites", "testsuite"):
        print("%s is not JUnit XML (its root element is <%s>)" % (shown, root.tag), file=sys.stderr)
        sys.exit(1)
    for case in root.iter("testcase"):
        cases += 1
        if any(child.tag == "skipped" for child in case):
            skipped += 1
            note(shown, "%s %s" % (case.get("classname", ""), case.get("name", "")))
    for suite in root.iter():
        if suite.tag not in ("testsuites", "testsuite"):
            continue
        name = suite.get("name", "")
        inner = list(suite.iter("testcase"))
        if reports_skips(suite) and not any(child.tag == "skipped" for case in inner for child in case):
            hidden += 1
            note(shown, "suite %s reports skipped tests that no test case names" % name)
        elif (suite.tag == "testsuite" and suite.get("file", "").endswith(".php")
              and not any(case.get("class") == name for case in inner)):
            # One such suite is one test class. The test cases of other classes under it do not count (see the head).
            hidden += 1
            note(shown, "suite %s holds no test case of its class (a class skipped in setUpBeforeClass is written this way)" % name)

print(len(paths), cases, skipped, cases - skipped, hidden)
for line in found[:20]:
    print(line)
PYTHON
}

report() { # <label> <files> <cases> <skipped> <executed>
    echo "$NAME: $1: $5 executed ($3 test cases, $4 skipped) in $2 result file(s)"
}

# The result files are written by the test run and must not be in the repository. A tracked file there is read as a result
# in every fresh clone, so the count could be met without any test running. Anything git tracks under test-results/ fails the
# check, and so does a repository git cannot be asked about (nothing is passed silently).
if ! tracked=$(git -C "$ROOT" ls-files -- "$RESULTS" 2>/dev/null); then
    fail "cannot ask git whether $RESULTS/ is tracked (this is not a git repository, or git is not installed): the check runs in a clone of the repository"
fi
if [ -n "$tracked" ]; then
    tracked_count=$(printf '%s\n' "$tracked" | wc -l | tr -d ' ')
    fail "git tracks $tracked_count file(s) under $RESULTS/ (first: $(printf '%s\n' "$tracked" | head -n 1)): result files are written by the test run and must not be committed. Remove them from the repository (git rm --cached) and add $RESULTS/ to .gitignore"
fi

if ! head_count=$(count_results "$ROOT/$RESULTS" 2>&1); then
    fail "the head has no readable test result: $head_count. scripts/ci/test.sh has to write JUnit XML into $RESULTS/ at the root of the repository"
fi
read -r head_files head_cases head_skipped head_executed head_hidden <<<"$head_count"
report "head" "$head_files" "$head_cases" "$head_skipped" "$head_executed"
if [ "$head_executed" -lt 1 ]; then
    fail "no test was executed ($head_cases test cases, $head_skipped skipped): a check with no executed test does not pass"
fi
if [ "$head_skipped" -gt 0 ] || [ "$head_hidden" -gt 0 ]; then
    # The prefix keeps a name from the result files from being read as a command of the CI runner.
    tail -n +2 <<<"$head_count" | sed 's/^/  skipped: /' >&2
    fail "the head has skipped tests ($head_skipped skipped test case(s), $head_hidden skipped suite(s) with no test case of their own): a check with a skipped test does not pass"
fi

if [ -z "$base" ]; then
    echo "$NAME: no base commit given: only the rules on the head are applied"
    exit 0
fi

git -C "$ROOT" cat-file -e "$base^{commit}" 2>/dev/null || fail "the base commit $base is not in this clone: check out the whole history (fetch-depth: 0)"
if ! git -C "$ROOT" cat-file -e "$base:scripts/ci/test.sh" 2>/dev/null; then
    echo "::notice::$NAME: the base commit has no scripts/ci/test.sh, so it has no test count: only the rules on the head are applied"
    exit 0
fi

scratch=$(mktemp -d)
cleanup() {
    git -C "$ROOT" worktree remove --force "$scratch/base" >/dev/null 2>&1 || true
    rm -rf "$scratch"
}
trap cleanup EXIT

git -C "$ROOT" worktree add --detach --quiet "$scratch/base" "$base" || fail "cannot check out the base commit $base"
if [ -n "$(git -C "$ROOT" ls-tree -r --name-only "$base" -- "$RESULTS" 2>/dev/null)" ]; then
    echo "::notice::$NAME: the base commit tracks files under $RESULTS/: they are removed from its checkout, so the base count is only what its scripts/ci/test.sh writes"
    rm -rf -- "${scratch:?}/base/$RESULTS"
fi
echo "$NAME: running scripts/ci/test.sh of the base commit to count its tests"
base_status=0
(cd "$scratch/base" && bash scripts/ci/test.sh) || base_status=$?
if [ "$base_status" -ne 0 ]; then
    echo "::warning::$NAME: scripts/ci/test.sh of the base commit exited with $base_status; the result files it wrote are still counted"
fi

if ! base_count=$(count_results "$scratch/base/$RESULTS" 2>&1); then
    echo "::notice::$NAME: the base commit has no readable test result ($base_count), so it has no test count: only the rules on the head are applied"
    exit 0
fi
read -r base_files base_cases base_skipped base_executed _ <<<"$base_count"
report "base" "$base_files" "$base_cases" "$base_skipped" "$base_executed"
if [ "$head_executed" -lt "$base_executed" ]; then
    fail "the head executed $head_executed tests and the base commit $base_executed: a change must not lower the number of executed tests"
fi
echo "$NAME: ok: $head_executed executed at the head, $base_executed at the base commit"
