#!/usr/bin/env bash
# Checks the exceptions to the code scan, .github/code-scan-exceptions.json, and the known debt of the code scan,
# .github/code-scan-debt.json, refuses override files of the scanner, and settles the findings of a Semgrep run against
# the exceptions and the debt.
#
#   scripts/ci/check-code-exceptions.sh [--unread=<glob>]... [--lowercase-only=<glob>]...
#                                       [--base=<commit>] [--results=<Semgrep JSON> --mode=whole|diff]
#
# An exception says why a finding that the scan reports does not make the code unsafe. It has the shape of an OpenVEX
# statement (the status, the justification and the impact_statement of scripts/ci/check-image-exceptions.sh), but it is
# not OpenVEX: a finding is a rule that fires on a line of this repository, not a vulnerability of a package. The
# document is one JSON file; with no exception "exceptions" is an empty list. An entry looks like this and has no other
# key:
#
#   {
#     "rule": "<the check_id as Semgrep prints it in the JSON: it starts with rules.>",
#     "path": "<the tracked file, from the root of the repository, with no wildcard>",
#     "code": "<the text of the flagged lines, as the check prints it when the finding has no exception>",
#     "status": "not_affected",
#     "justification": "inline_mitigations_already_exist",
#     "impact_statement": "<why the flagged code is safe here, in words a reviewer can check>",
#     "timestamp": "2000-01-01T00:00:00Z"
#   }
#
# An entry covers one finding: the same rule, in the same file, on lines whose text is the same (every line trimmed,
# runs of white space made one space, lines joined by a line feed). A line number is not part of it, so a change above
# the line does not break the entry; a change of the text does, and then the finding is new. An entry cannot name a
# whole file or a whole rule. Two findings of the same rule on the same text need two entries.
#
# The check fails when the document cannot be read, repeats a key or has a key that is not listed; when an entry lacks
# a key or has one that is not listed; when the status is anything but "not_affected"; when the justification is
# not one of the three of the OpenVEX specification that mean something for a rule that flags code
# (vulnerable_code_not_in_execute_path, vulnerable_code_cannot_be_controlled_by_adversary,
# inline_mitigations_already_exist; the other two say a component or code is absent, which a finding on a tracked
# line cannot be); when the impact_statement is empty; when the path is not a plain relative path or
# the code is empty or not in its normal form; when the timestamp is missing, is not a date and time with a zone
# (RFC 3339), lies in the future or is more than 90 days old. An entry lives 90 days from its timestamp: to keep it,
# check it again and write a new timestamp. An entry that expires within 14 days is reported as a warning.
#
# Four things in the repository could narrow what the scan reads, and each fails the check: a .semgrepignore at any depth
# of the tracked files, or in the root; a submodule (Semgrep does not read into one); a tracked file whose name matches
# an --unread glob (code of an extension Semgrep does not read, matched without regard to case) or whose extension is not
# written in lower case while its lower-case name matches a --lowercase-only glob (Semgrep knows .php, not .PHP, and a
# web server may run both); and, with --results, an inline Semgrep suppression comment (either spelling, in any case)
# in a file that was scanned (the scan switches the comment off itself; it is refused so that nobody thinks
# it works), and a file that Semgrep skipped.
#
# With --results the findings of the Semgrep run are read. A finding that no valid entry covers fails the check, and it
# is printed with the text an entry needs. A file that Semgrep cannot parse (an error "Syntax error" or "PartialParsing")
# hides its findings, so it is a finding too: the rule is semgrep.syntax-error or semgrep.partial-parsing and the lines
# are the lines of the error, so an entry can cover it when the parser is wrong (new syntax) and the file is right. A run that reports an error of level error fails, and so does a whole-tree run that scans no file. --mode=whole is for a run
# A file that Semgrep gave up on (an error of type Timeout or Out of memory, even at level warn) fails the run too. In a run with --mode=diff a
# parse error is reported for every changed file, so one that an entry or a debt of the base commit already covers
# (same rule, file and text) is not new and passes; a parse error without such an entry still fails.
# over the whole tree: an entry that covers no finding fails too (the code was fixed or changed: remove it).
# --mode=diff is for a run that reports only what a change adds (it needs --base=<commit>, the commit that the run
# compared with): every finding in it is new, so the debt covers none of them, and an exception covers a finding only
# when the entry is one that the base commit did not have (an entry is counted: a second entry for the same rule, file
# and text is new when the base commit had one). Without that, a new copy of a line that is already excepted or in the
# debt would be covered by the entry of the old line, because the old finding is not in the run to use it. An unused
# entry is only counted, because the old findings are not in that run.
#
# The known debt is a second document, .github/code-scan-debt.json, for a finding that has no reason to be written (so
# it is not an exception) and is not fixed yet. It never carries a reason and is never mixed with the exceptions. It is
# one bundle with a limit, a timestamp and a list:
#
#   { "version": 1, "limit": <integer>, "timestamp": "<RFC 3339 with a zone>",
#     "debts": [ { "rule": "...", "path": "...", "code": "..." } ] }
#
# A debt names one finding the way an exception does (rule, path, and the text of the flagged lines in the same normal
# form; no line number, no wildcard) and has no other key. The limit is always the number of debts: more debts than the
# limit fails (a new finding is not added to the debt: fix it or write an exception that has a real reason), and fewer
# debts than the limit fails too (lower the limit, so that a debt that was paid is not available again). A debt that
# covers no finding in a whole-tree run fails (remove it and lower the limit). The same finding (rule, path, code) in the
# exceptions and in the debt fails. A new place of a rule that the debt knows is a new finding and is not covered. The
# bundle lives 90 days from its timestamp (14 days before that it is reported as a warning, and that is the time to read
# the whole bundle again and pay some of it); an empty bundle does not expire. With --base=<commit> (a pull request, a push)
# the debt is compared with the one of that commit, and the check fails when the limit is higher, when a debt is not in
# the old list, or when the timestamp is renewed without lowering the limit: the debt only goes down, and only a change that
# pays some of it buys time. When the commit has no debt document, the document is new and is not compared.
#
# Every run that passes prints one line that says how many findings are silenced and by what: the exceptions by
# justification, and the debt with its limit and its last day. Run the script with no argument to read it.
#
# Needs bash, git and python3 (standard library only). Nothing is fetched.
# Exit status: 0 passed; 1 failed; 2 usage.
set -euo pipefail

NAME="check-code-exceptions"
FILE=".github/code-scan-exceptions.json"
DEBT_FILE=".github/code-scan-debt.json"
MAXIMUM_DAYS=90
WARNING_DAYS=14

usage() {
    echo "usage: scripts/ci/$NAME.sh [--base=<commit>] [--results=<Semgrep JSON> --mode=whole|diff]" >&2
}

results=""
mode=""
base=""
unread=""
for arg in "$@"; do
    case $arg in
        --unread=?*) unread="$unread${arg#--unread=}"$'\n' ;;
        --lowercase-only=?*) unread="$unread=${arg#--lowercase-only=}"$'\n' ;;
        --results=?*) results=${arg#--results=} ;;
        --base=?*) base=${arg#--base=} ;;
        --mode=whole | --mode=diff) mode=${arg#--mode=} ;;
        -h | --help) usage; exit 0 ;;
        *) usage; echo "::error::$NAME: unknown argument: $arg" >&2; exit 2 ;;
    esac
done
if [ -n "$results" ] && [ -z "$mode" ]; then
    usage; echo "::error::$NAME: --results needs --mode=whole or --mode=diff" >&2; exit 2
fi
if [ -z "$results" ] && [ -n "$mode" ]; then
    usage; echo "::error::$NAME: --mode is for --results" >&2; exit 2
fi
if [ "$mode" = diff ] && [ -z "$base" ]; then
    usage; echo "::error::$NAME: --mode=diff needs --base=<commit>: it tells the new entries from the old ones" >&2; exit 2
fi
case $results in
    "" | /*) ;;
    *) results="$PWD/$results" ;;
esac

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)

exec python3 -I - "$ROOT" "$FILE" "$MAXIMUM_DAYS" "$WARNING_DAYS" "$results" "$mode" "$unread" "$DEBT_FILE" "$base" <<'PYTHON'
import datetime
import fnmatch
import json
import os
import posixpath
import re
import subprocess
import sys

NAME = "check-code-exceptions"
ROOT, FILE = sys.argv[1:3]
MAXIMUM, WARNING = int(sys.argv[3]), int(sys.argv[4])
RESULTS, MODE = sys.argv[5:7]
UNREAD = [glob for glob in sys.argv[7].split("\n") if glob]
DEBT, BASE = sys.argv[8:10]
STATUS = "not_affected"
JUSTIFICATIONS = (
    "vulnerable_code_not_in_execute_path",
    "vulnerable_code_cannot_be_controlled_by_adversary",
    "inline_mitigations_already_exist",
)
KEYS = ("rule", "path", "code", "status", "justification", "impact_statement", "timestamp")
DEBT_KEYS = ("rule", "path", "code")
DEBT_DOCUMENT_KEYS = {"version", "limit", "timestamp", "debts"}
IGNORE_FILE = re.compile(r"(^|/)\.semgrepignore$")
# Written in two parts, here and in the message below, so that this script does not refuse itself when a rule that
# reads any kind of file makes it a scanned file. Adjacent parts are one string: what is refused is the same.
SUPPRESSION = re.compile("no" "sem", re.IGNORECASE)
ERROR_LINE = re.compile(r"Syntax error at line (.+?):(\d+):")
GIVEN_UP = re.compile(r"time\s*-?out|out\s*[ _-]?of\s*[ _-]?memory", re.IGNORECASE)
MOMENT = re.compile(r"\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]\d{2}:\d{2})")
RULE = re.compile(r"[A-Za-z0-9_.-]+")
PLAIN_PATH = re.compile(r"[^\x00-\x1f\\*?\[\]{}!]+")

problems = []  # (path or None, message)
warnings = []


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


def normal(lines):
    """The normal form of the flagged lines: each line trimmed, white space made one space, joined by a line feed."""
    return "\n".join(" ".join(line.split()) for line in lines)


def load(path, what):
    try:
        with open(path, encoding="utf-8") as handle:
            return json.load(handle, object_pairs_hook=no_repeats)
    except OSError as error:
        problems.append((None, "%s cannot be read: %s" % (what, type(error).__name__)))
    except UnicodeError:
        problems.append((None, "%s is not UTF-8" % what))
    except Repeated as error:
        problems.append((None, "%s writes the key %s twice" % (what, error)))
    except ValueError:
        problems.append((None, "%s is not valid JSON" % what))
    return None


def locate(entry, kind, number, file):
    """Check the rule, the path and the code of an exception or of a debt. Returns its label for the messages."""
    rule, path, code = entry["rule"], entry["path"], entry["code"]
    where = "%s %d" % (kind, number)
    if isinstance(rule, str) and RULE.fullmatch(rule):
        where = "%s %d (%s)" % (kind, number, rule)
    else:
        problems.append((file, "%s: rule has to be one rule id, as Semgrep prints it" % where))
    if not (isinstance(path, str) and PLAIN_PATH.fullmatch(path) and not path.startswith("/")
            and posixpath.normpath(path) == path and ".." not in path.split("/")):
        problems.append((file, "%s: path has to be one tracked file, written from the root, with no wildcard" % where))
    elif not isinstance(rule, str) or RULE.fullmatch(rule):
        where += " " + path
    if not (isinstance(code, str) and code.strip() and code == normal(code.split("\n"))):
        problems.append((file, "%s: code is empty or not in its normal form (trimmed lines, single spaces)" % where))
    return where


def read_exceptions(now):
    """The valid entries as a list of (key, number, last day, justification) and the number of the entries."""
    document = load(os.path.join(ROOT, FILE), "the document " + FILE)
    valid = []
    if document is None:
        return valid, 0
    if not isinstance(document, dict) or set(document) != {"version", "exceptions"}:
        problems.append((FILE, "the document has to be an object with the keys version and exceptions only"))
        return valid, 0
    version = document["version"]
    if isinstance(version, bool) or version != 1:
        problems.append((FILE, "version of the document has to be the integer 1"))
    entries = document["exceptions"]
    if not isinstance(entries, list):
        problems.append((FILE, "exceptions has to be a list ([] when there is no exception)"))
        return valid, 0
    for number, entry in enumerate(entries, 1):
        where = "exception %d" % number
        if not isinstance(entry, dict):
            problems.append((FILE, "%s is not an object" % where))
            continue
        before = len(problems)
        for key in sorted(set(entry) - set(KEYS)):
            problems.append((FILE, "%s has the key %s, which is not listed" % (where, key)))
        for key in KEYS:
            if key not in entry:
                problems.append((FILE, "%s lacks %s" % (where, key)))
        if len(problems) != before:
            continue
        rule, path, code = entry["rule"], entry["path"], entry["code"]
        where = locate(entry, "exception", number, FILE)
        if entry["status"] != STATUS:
            problems.append((FILE, "%s: status is %s; only %s is accepted"
                             % (where, json.dumps(entry["status"]), STATUS)))
        if entry["justification"] not in JUSTIFICATIONS:
            problems.append((FILE, "%s: justification is %s; use one of %s"
                             % (where, json.dumps(entry["justification"]), ", ".join(JUSTIFICATIONS))))
        if not text(entry["impact_statement"]):
            problems.append((FILE, "%s: impact_statement is empty" % where))
        written = moment(entry["timestamp"])
        last = None
        if written is None:
            problems.append((FILE, "%s: timestamp is not a date and time with a zone (RFC 3339)" % where))
        else:
            last = (written + datetime.timedelta(days=MAXIMUM)).astimezone(datetime.timezone.utc)
            if written > now:
                problems.append((FILE, "%s: timestamp lies in the future" % where))
            elif last < now:
                problems.append((FILE, "%s: the exception is older than %d days (its timestamp is %s); check it again "
                                 "and write a new timestamp" % (where, MAXIMUM, entry["timestamp"])))
            elif last - now <= datetime.timedelta(days=WARNING):
                warnings.append((FILE, "%s expires on %s" % (where, last.date().isoformat())))
        if len(problems) == before:
            valid.append(((rule, path, code), number, last.date().isoformat(), entry["justification"]))
    return valid, len(entries)


def whole_number(value):
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


def read_debt(now):
    """The known debt: None when the document cannot be read, else a dict with the valid debts and what the
    comparison with a base commit needs. The count of the debts against the limit and the bundle's last day are judged."""
    document = load(os.path.join(ROOT, DEBT), "the document " + DEBT)
    if document is None:
        return None
    if not isinstance(document, dict) or set(document) != DEBT_DOCUMENT_KEYS:
        problems.append((DEBT, "the document has to be an object with the keys version, limit, timestamp and debts only"))
        return None
    version = document["version"]
    if isinstance(version, bool) or version != 1:
        problems.append((DEBT, "version of the document has to be the integer 1"))
    entries = document["debts"]
    if not isinstance(entries, list):
        problems.append((DEBT, "debts has to be a list ([] when there is no debt)"))
        return None
    limit = document["limit"]
    if not whole_number(limit):
        problems.append((DEBT, "limit has to be a whole number, 0 or more"))
    written = moment(document["timestamp"])
    last = None
    if written is None:
        problems.append((DEBT, "timestamp is not a date and time with a zone (RFC 3339)"))
    elif written > now:
        problems.append((DEBT, "timestamp lies in the future"))
    elif entries:
        last = (written + datetime.timedelta(days=MAXIMUM)).astimezone(datetime.timezone.utc)
        if last < now:
            problems.append((DEBT, "the debt is older than %d days (its timestamp is %s): pay some of it, lower the "
                             "limit and write a new timestamp" % (MAXIMUM, document["timestamp"])))
        elif last - now <= datetime.timedelta(days=WARNING):
            warnings.append((DEBT, "the debt expires on %s: read it again and pay some of it" % last.date().isoformat()))
    valid = []
    named = []
    for number, entry in enumerate(entries, 1):
        where = "debt %d" % number
        if not isinstance(entry, dict):
            problems.append((DEBT, "%s is not an object" % where))
            continue
        before = len(problems)
        for key in sorted(set(entry) - set(DEBT_KEYS)):
            problems.append((DEBT, "%s has the key %s, which is not listed (a debt carries no reason)" % (where, key)))
        for key in DEBT_KEYS:
            if key not in entry:
                problems.append((DEBT, "%s lacks %s" % (where, key)))
        if len(problems) != before:
            continue
        if all(isinstance(entry[key], str) for key in DEBT_KEYS):
            named.append((entry["rule"], entry["path"], entry["code"]))
        locate(entry, "debt", number, DEBT)
        if len(problems) == before:
            valid.append(((entry["rule"], entry["path"], entry["code"]), number))
    if whole_number(limit):
        if len(entries) > limit:
            problems.append((DEBT, "the debt lists %d finding(s) but the limit is %d: a new finding is not added to the "
                             "debt; fix it, or write an exception that has a real reason" % (len(entries), limit)))
        elif len(entries) < limit:
            problems.append((DEBT, "the limit is %d but the debt lists %d finding(s): lower the limit to %d, so that a "
                             "debt that was paid cannot be used again" % (limit, len(entries), len(entries))))
    return {"valid": valid, "limit": limit if whole_number(limit) else None, "count": len(entries),
            "written": written, "last": last, "named": named}


def read_old_debt():
    """The debt document of the base commit as (limit, written, named entries); None when that commit has no such
    document; False (with a problem) when it has one that cannot be read."""
    if subprocess.run(["git", "-C", ROOT, "cat-file", "-e", BASE + "^{commit}"], capture_output=True).returncode:
        problems.append((DEBT, "--base is not a commit of this repository"))
        return False
    listed = subprocess.run(["git", "-C", ROOT, "ls-tree", "--name-only", BASE, "--", DEBT],
                            capture_output=True, check=True).stdout
    if not listed.strip():
        return None
    shown = subprocess.run(["git", "-C", ROOT, "show", "%s:%s" % (BASE, DEBT)], capture_output=True)
    try:
        if shown.returncode:
            raise ValueError
        document = json.loads(shown.stdout.decode("utf-8"), object_pairs_hook=no_repeats)
        written = moment(document["timestamp"])
        named = [(entry["rule"], entry["path"], entry["code"]) for entry in document["debts"]]
        if not (whole_number(document["limit"]) and written and all(
                isinstance(part, str) for item in named for part in item)):
            raise ValueError
    except (ValueError, KeyError, TypeError, UnicodeError):
        problems.append((DEBT, "the debt document of the base commit cannot be read, so the debt cannot be compared"))
        return False
    return document["limit"], written, named


def read_old_exceptions():
    """The exceptions of the base commit as {(rule, path, code): number of entries}. None when it cannot be read (a
    problem is added): then no exception is told old or new."""
    if subprocess.run(["git", "-C", ROOT, "cat-file", "-e", BASE + "^{commit}"], capture_output=True).returncode:
        problems.append((FILE, "--base is not a commit of this repository"))
        return None
    listed = subprocess.run(["git", "-C", ROOT, "ls-tree", "--name-only", BASE, "--", FILE],
                            capture_output=True, check=True).stdout
    if not listed.strip():
        return {}
    shown = subprocess.run(["git", "-C", ROOT, "show", "%s:%s" % (BASE, FILE)], capture_output=True)
    old = {}
    try:
        if shown.returncode:
            raise ValueError
        document = json.loads(shown.stdout.decode("utf-8"), object_pairs_hook=no_repeats)
        for entry in document["exceptions"]:
            key = (entry["rule"], entry["path"], entry["code"])
            if not all(isinstance(part, str) for part in key):
                raise ValueError
            old[key] = old.get(key, 0) + 1
    except (ValueError, KeyError, TypeError, UnicodeError):
        problems.append((FILE, "the exceptions of the base commit cannot be read, so the new entries cannot be told "
                         "from the old ones"))
        return None
    return old


def compare_debt(debt):
    """The debt only goes down: against the document of the base commit (a pull request, a push)."""
    if not BASE or debt is None:
        return
    old = read_old_debt()
    if old is None:
        print("%s: the base commit has no %s: the document is new and is not compared" % (NAME, DEBT))
        return
    if old is False:
        return
    old_limit, old_written, old_named = old
    if debt["limit"] is not None and debt["limit"] > old_limit:
        problems.append((DEBT, "the limit rose from %d to %d: the debt only goes down" % (old_limit, debt["limit"])))
    left = list(old_named)
    for number, key in enumerate(debt["named"], 1):
        if key in left:
            left.remove(key)
        else:
            problems.append((DEBT, "the debt lists a finding that the debt of the base commit did not (%s %s): "
                             "a new finding is not added to the debt" % (key[0], key[1])))
    if (debt["written"] is not None and debt["written"] > old_written and debt["limit"] is not None
            and debt["limit"] >= old_limit and debt["limit"] > 0):
        problems.append((DEBT, "the timestamp was renewed without lowering the limit (%d): only a change that pays "
                         "some of the debt buys time" % debt["limit"]))


def narrowing():
    """What in the repository could narrow the scan, as (path, message)."""
    listing = subprocess.run(["git", "-C", ROOT, "ls-files", "-s", "-z"], check=True, capture_output=True).stdout
    found = []
    tracked = []
    for record in listing.decode("utf-8", "surrogateescape").split("\0"):
        if not record:
            continue
        meta, _, path = record.partition("\t")
        tracked.append(path)
        if meta.split(" ")[0] == "160000":
            found.append((path, "a submodule: Semgrep does not read into one, so the code in it is not scanned"))
    for path in sorted({p for p in tracked if IGNORE_FILE.search(p)}):
        found.append((path, "a .semgrepignore would change what the code scan reads"))
    if os.path.lexists(os.path.join(ROOT, ".semgrepignore")) and ".semgrepignore" not in tracked:
        found.append((".semgrepignore", "a .semgrepignore would change what the code scan reads"))
    for glob in UNREAD:
        lower_only = glob.startswith("=")
        glob = glob.lstrip("=").lower()
        for path in tracked:
            name = path.rsplit("/", 1)[-1]
            if not fnmatch.fnmatchcase(name.lower(), glob):
                continue
            if lower_only and name.rsplit(".", 1)[-1] == name.rsplit(".", 1)[-1].lower():
                continue
            found.append((path, "the name matches %s: the code scan does not read a file of this kind, so it would "
                          "scan nothing here" % glob))
    return found


def flagged(path, first, last):
    """The normal form of lines first..last of a file, or None when they cannot be read."""
    try:
        with open(os.path.join(ROOT, path), encoding="utf-8", errors="replace") as handle:
            lines = handle.read().split("\n")
    except OSError:
        return None
    if not 1 <= first <= last <= len(lines):
        return None
    return normal(lines[first - 1:last])


def settle(valid, debts, old=None):
    """Match the findings of a Semgrep run with the valid exceptions and then with the valid debts. Returns the counts.
    In a diff run old is given ({key: entries of the base commit}) and the debts are not used: every finding of such a
    run is new, so only an entry that the base commit did not have may cover it."""
    document = load(RESULTS, "the Semgrep output")
    if document is None:
        return None
    if (not isinstance(document, dict) or not isinstance(document.get("results"), list)
            or not isinstance(document.get("errors"), list) or not isinstance(document.get("paths"), dict)):
        problems.append((None, "the Semgrep output is not a Semgrep JSON report (results, errors and paths are needed)"))
        return None
    parse_errors = []  # (rule, path, first line, last line)
    for error in document["errors"]:
        level = error.get("level") if isinstance(error, dict) else None
        kind = error.get("type") if isinstance(error, dict) else None
        label = json.dumps(kind)[:80]
        where = error.get("path") if isinstance(error, dict) and isinstance(error.get("path"), str) else None
        head = kind if isinstance(kind, str) else kind[0] if isinstance(kind, list) and kind else None
        if level == "error":
            problems.append((where, "Semgrep reported an error: %s" % label))
        elif isinstance(head, str) and GIVEN_UP.search(head):
            # A file that Semgrep gave up on (a timeout, no memory) is not scanned whatever the level of the report says;
            # it is listed as skipped as well, and this line fails the run even if that list ever leaves it out.
            problems.append((where, "Semgrep gave up on this file (%s, level %s): code in it is not scanned"
                             % (head, level or "none")))
        elif kind == "Syntax error" and where:
            seen = ERROR_LINE.match(str(error.get("message")))
            line = int(seen.group(2)) if seen else 0
            parse_errors.append(("semgrep.syntax-error", where, line, line))
        elif isinstance(kind, list) and kind and kind[0] == "PartialParsing":
            for span in (kind[1] if len(kind) > 1 and isinstance(kind[1], list) else []):
                try:
                    parse_errors.append(("semgrep.partial-parsing", span["path"], span["start"]["line"], span["end"]["line"]))
                except (KeyError, TypeError):
                    parse_errors.append(("semgrep.partial-parsing", where or "", 0, 0))
        else:
            warnings.append((where, "Semgrep reported a %s: %s" % (level or "problem", label)))
    skipped = document["paths"].get("skipped")
    if not isinstance(skipped, list):
        problems.append((None, "the Semgrep output does not list the skipped files (run Semgrep with --verbose)"))
    else:
        parsed = {path for _, path, _, _ in parse_errors}
        for item in skipped:
            path = item.get("path") if isinstance(item, dict) else None
            reason = item.get("reason") if isinstance(item, dict) else "unknown"
            # A file that cannot be parsed is listed as skipped and as an error; the error is judged below as a finding.
            if reason == "analysis_failed_parser_or_internal_error" and path in parsed:
                continue
            problems.append((path, "Semgrep skipped this file (%s): code in it is not scanned" % reason))
    for path in document["paths"].get("scanned", []):
        try:
            with open(os.path.join(ROOT, path), encoding="utf-8", errors="replace") as handle:
                for number, line in enumerate(handle, 1):
                    if SUPPRESSION.search(line):
                        problems.append((path, "line %d has an inline no" "semgrep comment: it does not work here "
                                         "(--disable-no" "sem), so remove it and, if the finding is a false one, add an "
                                         "exception" % number))
        except OSError:
            pass
    # A run over the whole tree that reads no file is broken; a run over a change that touches no code reads none.
    if MODE == "whole" and not document["paths"].get("scanned"):
        problems.append((None, "Semgrep scanned no file"))
    pool = {}
    for key, number, last in valid:
        pool.setdefault(key, []).append((number, last))
    owed = {}
    in_debt = set()
    seen_before = set()
    dropped = 0
    carried = {}  # a diff run: the entries and debts of the base commit, which may cover a parse error that was there
    if old is not None:
        # A finding of a diff run is new: the debt and the entries of the base commit belong to the lines that were
        # there already, whose findings are not in this run. A parse error is the one exception: Semgrep reports it
        # for every changed file, new or not, so an error that the base commit already carried (an entry or a debt of
        # the same rule, file and text) is not new. A parse error that has no such entry left is judged as before.
        in_debt = {key for key, _ in debts}
        seen_before = {key for key, count in old.items() if count}
        for key, count in old.items():
            items = pool.get(key, [])
            cut = min(count, len(items))
            carried.setdefault(key, []).extend(("exception", number) for number, _ in items[:cut])
            del items[:cut]
            dropped += cut
        for key, number in debts:
            carried.setdefault(key, []).append(("debt", number))
        debts = []
    for key, number in debts:
        owed.setdefault(key, []).append(number)
    covered = uncovered = known = 0
    judged = []
    for finding in document["results"]:
        try:
            judged.append((finding["check_id"], posixpath.normpath(finding["path"]),
                           finding["start"]["line"], finding["end"]["line"]))
        except (KeyError, TypeError):
            problems.append((None, "a finding of the Semgrep output has no rule, path or lines"))
            uncovered += 1
    judged = [item + (False,) for item in judged]
    judged += [(rule, posixpath.normpath(path), first, last, True) for rule, path, first, last in parse_errors]
    for rule, path, first, last, parsing in judged:
        code = flagged(path, first, last)
        spent = pool.get((rule, path, code))
        before = carried.get((rule, path, code)) if parsing and code is not None else None
        if before:
            kind, number = before.pop(0)
            if kind == "exception":
                dropped -= 1
                covered += 1
            else:
                known += 1
            print("known since the base commit (%s %d): %s:%d %s" % (kind, number, path, first, rule))
        elif code is not None and spent:
            number, until = spent.pop(0)
            covered += 1
            print("excepted until %s (exception %d): %s:%d %s" % (until, number, path, first, rule))
        elif code is not None and owed.get((rule, path, code)):
            number = owed[(rule, path, code)].pop(0)
            known += 1
            print("known debt (debt %d): %s:%d %s" % (number, path, first, rule))
        else:
            uncovered += 1
            shown = json.dumps(code) if code is not None else "(the lines cannot be read)"
            problems.append((path, "no exception covers the finding of %s at line %d; to except it, an entry needs "
                             "rule %s, path %s and code %s (the debt takes no new finding)"
                             % (rule, first, json.dumps(rule), json.dumps(path), shown)))
            if (rule, path, code) in in_debt:
                problems.append((path, "the finding at line %d is a new copy of a line that the known debt carries: the "
                                 "debt takes no new finding and an exception cannot carry the text of a debt, so fix "
                                 "this copy" % first))
            elif (rule, path, code) in seen_before:
                problems.append((path, "the finding at line %d is a new copy of a line that an exception of the base "
                                 "commit covers: that entry is for the line that is already there, so this copy needs an "
                                 "exception of its own (one more entry, with its reason) or a fix" % first))
    unused = [(key, number) for key, items in pool.items() for number, _ in items]
    unpaid = [(key, number) for key, numbers in owed.items() for number in numbers]
    if MODE == "whole":
        for (rule, path, _), number in sorted(unused, key=lambda item: item[1]):
            problems.append((FILE, "exception %d (%s %s) covers no finding: the code is fixed or changed, remove it"
                             % (number, rule, path)))
        for (rule, path, _), number in sorted(unpaid, key=lambda item: item[1]):
            problems.append((DEBT, "debt %d (%s %s) covers no finding: the code is fixed or changed, remove it and "
                             "lower the limit" % (number, rule, path)))
    return len(judged), covered, uncovered, len(unused) + dropped, known, len(unpaid)


def silenced(valid, debt):
    """The line that says how many findings the documents silence, and by what."""
    words = [(word, sum(1 for key, number, last, why in valid if why == word)) for word in JUSTIFICATIONS]
    reasons = ", ".join("%s %d" % item for item in words if item[1]) or "none"
    if debt is None or debt["limit"] is None:
        owed = "unknown"
    else:
        owed = "%d (limit %d%s)" % (debt["count"], debt["limit"],
                                    ", until " + debt["last"].date().isoformat() if debt["last"] else "")
    return "%s: silenced: excepted with a reason %d (%s); known debt %s" % (NAME, len(valid), reasons, owed)


def main():
    now = datetime.datetime.now(datetime.timezone.utc)
    refused = narrowing()
    valid, total = read_exceptions(now)
    debt = read_debt(now)
    if debt is not None:
        both = {key for key, _, _, _ in valid} & {key for key, _ in debt["valid"]}
        for rule, path, _ in sorted(both):
            problems.append((DEBT, "the finding of %s in %s is in the exceptions and in the debt: a finding is one or "
                             "the other" % (rule, path)))
    compare_debt(debt)
    counts = None
    if RESULTS:
        old = read_old_exceptions() if MODE == "diff" else None
        if MODE != "diff" or old is not None:
            counts = settle([item[:3] for item in valid], debt["valid"] if debt else [], old)

    for path, message in warnings:
        print("::warning file=%s::%s: %s" % (path or FILE, NAME, message))
    for path, message in refused:
        print("::error file=%s::%s: %s" % (path, NAME, message))
    for path, message in problems:
        print("::error file=%s::%s: %s" % (path or FILE, NAME, message))
    failed = len(problems) + len(refused)
    if failed:
        print("%s: %d problem(s)" % (NAME, failed), file=sys.stderr)
        return 1
    if counts is None:
        print("%s: %d valid exception(s)" % (NAME, len(valid)))
    else:
        found, covered, _, unused, known, unpaid = counts
        if known:
            print("%s: %d finding(s), all settled (excepted %d, known debt %d); %d exception(s) and %d debt(s) not used "
                  "in this run (%s)" % (NAME, found, covered, known, unused, unpaid, MODE))
        else:
            print("%s: %d finding(s), all excepted (%d); %d exception(s) not used in this run (%s)"
                  % (NAME, found, covered, unused, MODE))
    print(silenced(valid, debt))
    return 0


sys.exit(main())
PYTHON
