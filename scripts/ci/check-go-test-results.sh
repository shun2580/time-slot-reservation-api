#!/usr/bin/env bash
# Checks the result of "go test -json" for two rules that the count of executed tests does not give.
#
#   scripts/ci/check-go-test-results.sh <go-test.jsonl> <required-tests-file>
#
# 1. No test is skipped. A test that stops with t.Skip, t.Skipf or t.SkipNow fails this check, at any depth.
#    scripts/ci/check-test-count.sh fails on a skipped test too, from the XML that scripts/ci/test.sh writes; this check
#    reads the report of go test itself and so does not depend on that conversion.
# 2. Every test named in <required-tests-file> ran and passed. One test per line: the import path of its package, white
#    space, and the name of the top-level test. An empty line and a line that starts with # are ignored. These are the
#    tests that start a Docker container: they must run in CI, and a test that is missing, renamed or skipped is an error.
#    A file that names no test is an error too, so that emptying the list does not turn the rule off.
#
# <go-test.jsonl> is the output of "go test -json" (scripts/ci/test.sh writes test-results/go-test.jsonl). A line that is
# not JSON (a build error, for instance) is ignored; go test itself fails in that case.
#
# Needs bash and python3 (standard library only). Exit status: 0 both rules hold; 1 a rule is broken or a file cannot be
# read; 2 usage.
set -euo pipefail

NAME="check-go-test-results"

if [ "$#" -ne 2 ]; then
    echo "usage: scripts/ci/check-go-test-results.sh <go-test.jsonl> <required-tests-file>" >&2
    exit 2
fi

exec python3 -I - "$1" "$2" <<'PYTHON'
import json
import sys

NAME = "check-go-test-results"
results_path, required_path = sys.argv[1], sys.argv[2]


def fail(message):
    print("::error::%s: %s" % (NAME, message))
    print("%s: %s" % (NAME, message), file=sys.stderr)
    sys.exit(1)


try:
    with open(required_path, encoding="utf-8") as handle:
        required_lines = handle.read().splitlines()
except OSError as error:
    fail("cannot read the list of required tests %s: %s" % (required_path, error.strerror))

required = []
for number, line in enumerate(required_lines, 1):
    text = line.strip()
    if not text or text.startswith("#"):
        continue
    fields = text.split()
    if len(fields) != 2 or "/" in fields[1]:
        fail("%s line %d is not '<import path> <top-level test name>': %s" % (required_path, number, text))
    required.append((fields[0], fields[1]))
if not required:
    fail("%s names no test: the list of required tests must not be empty" % required_path)

try:
    handle = open(results_path, encoding="utf-8", errors="replace")
except OSError as error:
    fail("cannot read the result %s: %s" % (results_path, error.strerror))

final = {}
skipped = []
with handle:
    for line in handle:
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict):
            continue
        action = event.get("Action")
        name = event.get("Test")
        if name is None or action not in ("pass", "fail", "skip"):
            continue
        key = (event.get("Package", ""), name)
        final[key] = action
        if action == "skip":
            skipped.append("%s %s" % key)

problems = []
for entry in skipped:
    problems.append("skipped: %s" % entry)
for package, name in required:
    result = final.get((package, name))
    if result != "pass":
        problems.append("required test did not pass: %s %s (%s)" % (package, name, result or "no result"))

if problems:
    for problem in problems:
        print("::error::%s: %s" % (NAME, problem))
        print("%s: %s" % (NAME, problem), file=sys.stderr)
    sys.exit(1)

print("%s: ok: no skipped test, and %d required test(s) passed" % (NAME, len(required)))
PYTHON
