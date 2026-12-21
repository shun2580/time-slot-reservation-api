#!/usr/bin/env bash
# Runs this product's checks: tests, type check, format check, build.
#
#   scripts/ci/test.sh
#
# Checks, in this order: gofmt, go vet, go build, go test. The tests are run with -json and the report is turned into
# JUnit XML (test-results/go.xml), which scripts/ci/check-test-count.sh counts.
# The modules named by go.mod and go.sum are downloaded by go itself (-mod=readonly: go.mod and go.sum are never rewritten).
# The tests of the repositories and of the migrations start a MySQL container through Docker, so Docker must be running.
# When go test passes, scripts/ci/check-go-test-results.sh then fails the checks if any test was skipped, or if a test
# named in scripts/ci/docker-tests.txt (the tests that start a container) did not run and pass.
# The Go toolchain is the one on the PATH (CI installs the version of go.mod); it is never switched or downloaded here.
# Needs go and python3 (standard library only).
# Keep test-results/ out of the repository (.gitignore).
#
# Exit status: 0 every check passed; non-zero otherwise.
set -euo pipefail

export GOTOOLCHAIN=local
export GOFLAGS=-mod=readonly

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)
cd "$ROOT"

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
    echo "::error::test: not formatted with gofmt: $(printf '%s' "$unformatted" | tr '\n' ' ')"
    exit 1
fi
go vet ./...
go build -o /dev/null ./...

mkdir -p test-results
# The report is kept even when a test fails, and the exit status of go test is the one of this script.
status=0
go test -count=1 -json ./... >test-results/go-test.jsonl || status=$?
python3 -I - test-results/go-test.jsonl test-results/go.xml <<'PYTHON'
import json
import re
import sys
import xml.etree.ElementTree as ET

source, target = sys.argv[1], sys.argv[2]
# Characters that XML 1.0 cannot hold.
BAD = re.compile("[^\t\n\r\x20-퟿-�\U00010000-\U0010ffff]")
cases = {}
output = {}
with open(source, encoding="utf-8", errors="replace") as handle:
    for line in handle:
        try:
            event = json.loads(line)
        except ValueError:
            print(line, end="")
            continue
        action = event.get("Action")
        package = event.get("Package", "")
        name = event.get("Test")
        key = (package, name)
        if action in ("output", "build-output"):
            text = event.get("Output", "")
            output.setdefault(key, []).append(text)
            print(text, end="")
        elif name is not None and action in ("pass", "fail", "skip"):
            cases[key] = action

suite = ET.Element("testsuite", name="go test")
for (package, name), result in cases.items():
    case = ET.SubElement(suite, "testcase", classname=package, name=name)
    if result == "skip":
        ET.SubElement(case, "skipped")
    elif result == "fail":
        failure = ET.SubElement(case, "failure", message="failed")
        failure.text = BAD.sub("?", "".join(output.get((package, name), [])))
ET.ElementTree(suite).write(target, encoding="utf-8", xml_declaration=True)
PYTHON
if [ "$status" -eq 0 ]; then
    bash "$here/check-go-test-results.sh" test-results/go-test.jsonl "$here/docker-tests.txt" || status=$?
fi
exit "$status"
