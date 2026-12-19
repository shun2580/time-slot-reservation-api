#!/usr/bin/env bash
# Checks the exceptions to the image scan, the OpenVEX document .github/image-scan.openvex.json, and refuses
# configuration files of the scanner.
#
#   scripts/ci/check-image-exceptions.sh [--out=<file>]
#
# An exception says why a vulnerability that the scan reports does not affect the image, in the form of an OpenVEX
# statement (https://openvex.dev). The document is one JSON file; with no exception "statements" is an empty list.
# An entry looks like this (the document also needs "@context", "@id", "author", "timestamp" and "version"):
#
#   {
#     "vulnerability": {"name": "CVE-0000-00000"},
#     "products": [{"@id": "pkg:oci/<name>@sha256:<digest of the image>?repository_url=<registry>/<path>"}],
#     "status": "not_affected",
#     "justification": "vulnerable_code_not_present",
#     "impact_statement": "<why the vulnerable code cannot run here>",
#     "timestamp": "2000-01-01T00:00:00Z"
#   }
#
# The check fails when the document cannot be read, is not an OpenVEX document or repeats a key; when a statement's
# status is anything but "not_affected" (affected, under_investigation and fixed do not silence the scan); when the
# the products are not exactly pkg:oci/<name>@sha256:<64 hex digits>, with repository_url as the only qualifier (a
# purl without a digest silences every image of that name, and a tag, a plain reference or a digest alone does not
# match the image Grype scans), or a product has a key other than @id (Grype also reads identifiers and hashes); when a
# statement has subcomponents (Grype does not read them, so they would not narrow the exception to a package) or
# aliases (Grype also silences the vulnerabilities they name); when the
# justification is missing or not one of the five of the OpenVEX specification (component_not_present,
# vulnerable_code_not_present, vulnerable_code_not_in_execute_path,
# vulnerable_code_cannot_be_controlled_by_adversary, inline_mitigations_already_exist); when impact_statement is
# missing or empty; when the vulnerability or the products are missing; when the statement's timestamp is missing,
# cannot be read as a date and time with a zone (RFC 3339) or lies in the future; and when it is more than 90 days
# old. OpenVEX has no expiry field, so a statement lives 90 days from its timestamp: to keep it, check it again and
# write a new timestamp. A statement that expires within 14 days is reported as a warning.
#
# A Grype or Syft configuration file anywhere in the repository (.grype.yaml, .grype.yml, .grype/, .syft.yaml,
# .syft.yml, .syft/) fails the check: it would change what the scan reports.
#
# --out writes one line "<id> TAB <image digest> TAB <last day, UTC>" to <file> for each vulnerability and each image of
# every valid statement.
#
# Needs bash, git and python3 (standard library only). Nothing is fetched.
# Exit status: 0 passed; 1 failed; 2 usage.
set -euo pipefail

NAME="check-image-exceptions"
FILE=".github/image-scan.openvex.json"
MAXIMUM_DAYS=90
WARNING_DAYS=14

usage() {
    echo "usage: scripts/ci/$NAME.sh [--out=<file>]" >&2
}

out=""
for arg in "$@"; do
    case $arg in
        --out=?*) out=${arg#--out=} ;;
        -h | --help) usage; exit 0 ;;
        *) usage; echo "::error::$NAME: unknown argument: $arg" >&2; exit 2 ;;
    esac
done
case $out in
    "" | /*) ;;
    *) out="$PWD/$out" ;;
esac

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)

exec python3 -I - "$ROOT" "$FILE" "$MAXIMUM_DAYS" "$WARNING_DAYS" "$out" <<'PYTHON'
import datetime
import json
import os
import re
import subprocess
import sys

NAME = "check-image-exceptions"
NO_SUBCOMPONENTS = ("subcomponents are not accepted: Grype does not read them, so they would not narrow the "
                    "exception to a package; name the package in impact_statement")
ROOT, FILE = sys.argv[1:3]
MAXIMUM, WARNING = int(sys.argv[3]), int(sys.argv[4])
OUT = sys.argv[5]
JUSTIFICATIONS = (
    "component_not_present",
    "vulnerable_code_not_present",
    "vulnerable_code_not_in_execute_path",
    "vulnerable_code_cannot_be_controlled_by_adversary",
    "inline_mitigations_already_exist",
)
OVERRIDES = re.compile(r"(^|/)\.(grype|syft)(\.ya?ml$|/|$)")
PRODUCT = re.compile(r"pkg:oci/[a-z0-9][a-z0-9._-]*@(sha256:[0-9a-f]{64})(\?repository_url=[a-z0-9][a-z0-9._:/-]*)?")
MOMENT = re.compile(r"\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]\d{2}:\d{2})")

problems = []  # (path, message)


class Repeated(ValueError):
    pass


def no_repeats(pairs):
    keys = [key for key, _ in pairs]
    for key in keys:
        if keys.count(key) > 1:
            raise Repeated(key)
    return dict(pairs)


def moment(value):
    """A timestamp written as RFC 3339 with a zone, as an aware datetime; None when it cannot be read."""
    if not isinstance(value, str) or not MOMENT.fullmatch(value):
        return None
    try:
        parsed = datetime.datetime.fromisoformat(value.replace("Z", "+00:00").replace("z", "+00:00"))
    except ValueError:
        return None
    return parsed if parsed.tzinfo is not None else None


def text(value):
    return isinstance(value, str) and bool(value.strip())


def read_document():
    try:
        with open(os.path.join(ROOT, FILE), encoding="utf-8") as handle:
            document = json.load(handle, object_pairs_hook=no_repeats)
    except OSError as error:
        problems.append("the document cannot be read: %s" % type(error).__name__)
    except UnicodeError:
        problems.append("the document is not UTF-8")
    except Repeated as error:
        problems.append("the document writes the key %s twice" % error)
    except ValueError:
        problems.append("the document is not valid JSON")
    else:
        return document
    return None


def main():
    listing = subprocess.run(["git", "-C", ROOT, "ls-files", "-z"], check=True, capture_output=True).stdout
    overrides = {p for p in listing.decode("utf-8", "surrogateescape").split("\0") if OVERRIDES.search(p)}
    overrides |= {n for n in (".grype.yaml", ".grype.yml", ".grype", ".syft.yaml", ".syft.yml", ".syft")
                  if os.path.lexists(os.path.join(ROOT, n))}
    scanner_files = sorted(overrides)

    now = datetime.datetime.now(datetime.timezone.utc)
    valid, warnings, statements_ok = [], [], 0
    document = read_document()
    if document is not None:
        if not isinstance(document, dict):
            problems.append("the document is not a JSON object")
        else:
            context = document.get("@context")
            if not isinstance(context, str) or not context.startswith("https://openvex.dev/ns"):
                problems.append("this is not an OpenVEX document: @context has to be https://openvex.dev/ns/<version>")
            for key in ("@id", "author"):
                if not text(document.get(key)):
                    problems.append("the document lacks %s" % key)
            version = document.get("version")
            if isinstance(version, bool) or not isinstance(version, int) or version < 1:
                problems.append("version of the document has to be an integer of 1 or more")
            stamp = moment(document.get("timestamp"))
            if stamp is None:
                problems.append("the timestamp of the document is missing or not a date and time with a zone (RFC 3339)")
            elif stamp > now:
                problems.append("the timestamp of the document lies in the future")
            statements = document.get("statements")
            if not isinstance(statements, list):
                problems.append("statements has to be a list ([] when there is no exception)")
                statements = []
            for number, statement in enumerate(statements, 1):
                where = "statement %d" % number
                if not isinstance(statement, dict):
                    problems.append("%s is not an object" % where)
                    continue
                before = len(problems)
                vulnerability = statement.get("vulnerability")
                name = vulnerability.get("name") if isinstance(vulnerability, dict) else None
                if not text(name):
                    problems.append("%s lacks vulnerability.name" % where)
                else:
                    where = "statement %d (%s)" % (number, name)
                digests = []
                products = statement.get("products")
                if not isinstance(products, list) or not products:
                    problems.append("%s lists no product" % where)
                else:
                    for product in products:
                        if not isinstance(product, dict) or not text(product.get("@id")):
                            problems.append("%s: a product lacks @id" % where)
                            continue
                        for key in sorted(k for k in product if k != "@id"):
                            if key == "subcomponents":
                                problems.append("%s: a product has subcomponents; %s" % (where, NO_SUBCOMPONENTS))
                            else:
                                problems.append("%s: a product has the key %s; only @id is accepted (Grype also reads "
                                                "identifiers and hashes of a product)" % (where, key))
                        found = PRODUCT.fullmatch(product["@id"])
                        if found is None:
                            problems.append("%s: the product %s is not of the form pkg:oci/<name>@sha256:<64 hex digits>"
                                            "[?repository_url=<registry>/<path>]; a purl without a digest silences "
                                            "every image of that name, and a tag, a plain reference or a digest alone "
                                            "does not match the scanned image" % (where, json.dumps(product["@id"])))
                        else:
                            digests.append(found.group(1))
                if "subcomponents" in statement:
                    problems.append("%s: %s" % (where, NO_SUBCOMPONENTS))
                if "aliases" in statement or (isinstance(vulnerability, dict) and "aliases" in vulnerability):
                    problems.append("%s: aliases are not accepted: Grype also silences the vulnerabilities they name; "
                                    "write one statement for each id" % where)
                status = statement.get("status")
                if status != "not_affected":
                    problems.append("%s: status is %s; only not_affected is accepted"
                                    % (where, json.dumps(status) if status is not None else "missing"))
                justification = statement.get("justification")
                if justification not in JUSTIFICATIONS:
                    problems.append("%s: justification is %s; use one of %s"
                                    % (where, json.dumps(justification) if justification is not None else "missing",
                                       ", ".join(JUSTIFICATIONS)))
                if not text(statement.get("impact_statement")):
                    problems.append("%s: impact_statement is missing or empty" % where)
                written = moment(statement.get("timestamp"))
                if written is None:
                    problems.append("%s: timestamp is missing or not a date and time with a zone (RFC 3339)" % where)
                else:
                    last = (written + datetime.timedelta(days=MAXIMUM)).astimezone(datetime.timezone.utc)
                    if written > now:
                        problems.append("%s: timestamp lies in the future" % where)
                    elif last < now:
                        problems.append("%s: the statement is older than %d days (its timestamp is %s); check it "
                                        "again and write a new timestamp" % (where, MAXIMUM, statement["timestamp"]))
                    elif last - now <= datetime.timedelta(days=WARNING):
                        warnings.append("%s expires on %s" % (where, last.date().isoformat()))
                if len(problems) == before:
                    statements_ok += 1
                    valid.extend((name, digest, last.date().isoformat()) for digest in sorted(set(digests)))

    for message in warnings:
        print("::warning file=%s::%s: %s" % (FILE, NAME, message))
    for path in scanner_files:
        print("::error file=%s::%s: a configuration file of the scanner would change what the scan reports"
              % (path, NAME))
    for message in problems:
        print("::error file=%s::%s: %s" % (FILE, NAME, message))
    total = len(problems) + len(scanner_files)
    if total:
        print("%s: %d problem(s)" % (NAME, total), file=sys.stderr)
        return 1
    if OUT:
        with open(OUT, "w", encoding="utf-8") as handle:
            for row in valid:
                handle.write("\t".join(row) + "\n")
    print("%s: %d valid exception(s)" % (NAME, statements_ok))
    return 0


sys.exit(main())
PYTHON
