#!/usr/bin/env bash
# Reruns the commands of a contract and compares their output with what the pull request body pasted.
#
#   scripts/ci/rerun-verify.sh --lint-contract [--filed] <contract-file>
#   scripts/ci/rerun-verify.sh --emit --contract <contract-file> --base-ref <commit>
#   scripts/ci/rerun-verify.sh --check --contract-json <json-file>
#
# A contract (the body of the contract issue) has a criteria list. A criterion whose "verify" is "command" carries exactly
# one of these:
#   run: <text>            the commands, as written. They are run by "bash --noprofile --norc <file>" at the root of the
#                          checkout. $BASE and $HEAD hold the merge base and the head commit.
#   rerun: false           (with a non-empty "rerun_reason") the commands cannot be rerun here; nothing is run for it.
# and, with "run" only:
#   mask: [<regex>, ...]   at most 10 Python regular expressions, applied to each output line; what they match becomes
#                          <MASK>. A pattern that matches the empty string, any text, or a whole word made of letters (such as
#                          \S+ or [a-z]+, which hide every word) is refused.
#   timeout_minutes: <1..30>   default 10. The limits of all rerun criteria together must not exceed 50 minutes.
# Criteria of any other "verify" kind are not run, and must not carry these fields.
#
# --lint-contract  checks the fields above (and that the file is a contract at all; an id line that still holds the text
#                  "ctr_<issue number>" is accepted, for a contract that is not filed yet). The file is the issue body: it must hold
#                  exactly one yaml block opened by a line that starts with three backticks and "yaml"; a file with no such
#                  line is read as the yaml itself. It also refuses a value of the yaml (the id, a rule, a run:, ...) that still holds a
#                  draft's placeholder in angle brackets, such as <...>, <number>, <BLOB ID OF THE FILE> or <名>, in capitals or
#                  not, and names the field. Not refused: an angle bracket that is not a placeholder, as in "sort < in > out",
#                  "cat <<EOF", "[ 1 < 2 ]", "a<b && c>d", an HTML tag such as <div>, and the "mask" patterns (a regular expression
#                  may hold (?P<name>...)), and a mention of the text "ctr_<issue number>" itself. --filed: the id must be a filed one, ctr_<number>; the placeholder id is not accepted
#                  (for the body of a contract issue that exists).
#                  The optional key "after_merge" (evidence that cannot be taken at the head of the pull request and is read
#                  after the merge) must be a non-empty list of non-empty texts when it is there. A contract without it is judged
#                  as before. --emit and --check do not read it.
# --emit          runs every "run" criterion in the current checkout (the head) and prints, for each, the block that goes
#                  into the pull request body:
#                      ```verify-output <id> head=<40 hex> base=<40 hex> exit=<code>
#                      <output after normalization>
#                      ```
#                  (the fence is longer than any run of backticks in the output). Paste the blocks as they are. --base-ref is
#                  the commit of the branch the pull request goes to; base= is the merge base of it and the head.
# --check          for a pull request: --contract-json is the JSON that scripts/ci/contract-of-pr.sh prints when it finds a
#                  contract. It holds "contract_yaml" (the contract text, read as above), "pr_body", "contract_number" (the
#                  contract issue), "head_sha" and "base_sha" (40 hex each: the head of the pull request and the base commit of
#                  the event). A run of contract-of-pr.sh that says "applicable": false has nothing to check, so it is not given
#                  to this form. This form fails unless the checkout is at "head_sha"; every "run" criterion has exactly
#                  one block in "pr_body" (an unknown id, a second block, a block for a "rerun: false" criterion, a malformed
#                  block all fail); each block names this head and the merge base; and the rerun gives the same exit code and
#                  the same output as the block.
#
# Same output: the exit code is equal, and the output (standard output and error together) is equal in full after this
# normalization, applied to both sides in this order: read as UTF-8; CR and CRLF become LF; terminal control sequences are
# removed; the root of the checkout becomes <ROOT> and the scratch directory of the criterion <TMP>; the "mask" patterns;
# trailing whitespace of each line and trailing empty lines are removed. A normalized output of more than 200 lines or 16 KiB
# fails. A run that exceeds its time fails. Nothing here judges which lines matter: only the contract's "mask" hides text.
#
# Each criterion is run with an empty environment (as "env -i") that has only: PATH (of the caller), HOME and TMPDIR (inside a
# scratch directory that is made for the criterion and removed after it), LANG and LC_ALL=C.UTF-8, TZ=UTC, NO_COLOR=1,
# TERM=dumb, GIT_CONFIG_NOSYSTEM=1, BASE and HEAD; standard input is /dev/null; the criterion text is written to a file and
# never put into a shell expression. The caller's token and other secrets are not passed.
# RERUN_VERIFY_SECONDS_PER_MINUTE (default 60) exists for the tests of this script: it scales one minute of timeout_minutes.
#
# Needs bash, git, python3 and its yaml module. Exit status: 0 ok; 1 a rule is broken or something cannot be read; 2 usage.
set -euo pipefail

NAME="rerun-verify"

if ! command -v python3 >/dev/null 2>&1; then
    echo "::error::$NAME: python3 is not installed"
    echo "$NAME: python3 is not installed" >&2
    exit 1
fi

exec python3 -I - "$@" <<'PYTHON'
import json
import os
import re
import select
import shutil
import signal
import subprocess
import sys
import tempfile
import time

NAME = "rerun-verify"
MAX_LINES = 200
MAX_BYTES = 16 * 1024
RAW_CAP = 4 * 1024 * 1024
DEFAULT_MINUTES = 10
MAX_MINUTES = 30
MAX_TOTAL_MINUTES = 50
MAX_MASKS = 10
HEX40 = re.compile(r"[0-9a-f]{40}")
ID_PATTERN = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,39}")
CONTRACT_ID = re.compile(r"ctr_([1-9][0-9]*)")
PLACEHOLDER_ID = "ctr_<issue number>"
HEADER = re.compile(r"verify-output (\S+) head=([0-9a-f]{40}) base=([0-9a-f]{40}) exit=(0|[1-9][0-9]{0,2})")
ANSI = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]")
KINDS = ("test", "command", "manual")
RERUN_KEYS = ("run", "rerun", "rerun_reason", "mask", "timeout_minutes")


def clean(text, limit=200):
    text = "".join(ch if ch == " " or (ch.isprintable() and ch not in "\r\n") else "?" for ch in str(text))
    return text if len(text) <= limit else text[:limit] + "..."


def fail(message, code=1):
    message = clean(message, 600)
    print("::error::%s: %s" % (NAME, message))
    print("%s: %s" % (NAME, message), file=sys.stderr)
    sys.exit(code)


def usage(message):
    fail(message + " (usage: --lint-contract <file> | --emit --contract <file> --base-ref <commit> | --check --contract-json <file>)", 2)


try:
    import yaml
except ImportError:
    fail("the python yaml module is not installed: it is needed to read a contract")


# ------------------------------------------------------------------ reading a contract
class StrictLoader(yaml.SafeLoader):
    """Duplicate keys, aliases and loose booleans are refused."""

    def compose_node(self, parent, index):
        if self.check_event(yaml.events.AliasEvent) or self.peek_event().anchor is not None:
            raise yaml.YAMLError("anchors and aliases are not allowed")
        return super().compose_node(parent, index)


def strict_mapping(loader, node):
    out = {}
    for key_node, value_node in node.value:
        if key_node.tag != "tag:yaml.org,2002:str":
            raise yaml.YAMLError("every key must be a plain string")
        key = loader.construct_object(key_node, deep=True)
        if key in out:
            raise yaml.YAMLError("duplicate key %s" % key)
        out[key] = loader.construct_object(value_node, deep=True)
    return out


def strict_bool(loader, node):
    if node.value not in ("true", "false"):
        raise yaml.YAMLError("a boolean must be written true or false")
    return node.value == "true"


StrictLoader.add_constructor("tag:yaml.org,2002:map", strict_mapping)
StrictLoader.add_constructor("tag:yaml.org,2002:bool", strict_bool)


def lines_of(text):
    return text.replace("\r\n", "\n").replace("\r", "\n").split("\n")


def yaml_text_of(text):
    """The yaml of a contract text: the one fenced block of an issue body, or the whole text when it has no fence line."""
    lines = lines_of(text)
    openers = [i for i, line in enumerate(lines) if line.startswith("```yaml")]
    if not openers:
        return "\n".join(lines)
    if len(openers) != 1:
        raise ValueError("the contract has %d lines that open a yaml block: exactly one is needed" % len(openers))
    for j in range(openers[0] + 1, len(lines)):
        if re.fullmatch(r"```[ \t]*", lines[j]):
            return "\n".join(lines[openers[0] + 1 : j])
    raise ValueError("the yaml block of the contract is not closed")


def check_mask(pattern):
    if not isinstance(pattern, str) or not pattern:
        raise ValueError("a mask must be a non-empty string")
    try:
        compiled = re.compile(pattern)
    except re.error as error:
        raise ValueError("a mask is not a regular expression (%s): %s" % (error, clean(pattern, 60)))
    if compiled.fullmatch("") or compiled.fullmatch("abc XYZ 123 !?") or compiled.fullmatch("abc") or compiled.fullmatch("Word"):
        raise ValueError("a mask matches the empty text, any text or any word, which hides everything: %s" % clean(pattern, 60))
    return compiled


# A draft's placeholder: "<...>", or "<" + a letter (or any non-ASCII character) + text + ">" on one line, not glued to the end of a
# word or to another "<" (so "a<b && c>d", "<<EOF" and "< in >" are not read as one). Text that holds shell syntax (a quote, $, |, &,
# ;, parentheses, =, a backslash) is not a placeholder. Capitals or not. An HTML tag is let through.
PLACEHOLDER_TEXT = re.compile(
    r"(?<![A-Za-z0-9<])<(?:\.\.\.|\u2026|[A-Za-z\u0080-\U0010ffff](?:[^<>\n$|&;()'\"`\\=]*[^\s<>$|&;()'\"`\\=])?)>"
)
HTML_TAGS = frozenset(
    "a abbr b blockquote body br button code dd div dl dt em footer form h1 h2 h3 h4 h5 h6 head header hr html i img input "
    "label li link main meta nav ol option p pre script section select small span strong style sub sup table tbody td "
    "textarea th thead title tr u ul".split()
)


def find_placeholder(text):
    """Returns (line number, the placeholder) of the first placeholder in a text, or None."""
    for number, line in enumerate(lines_of(text), 1):
        for found in PLACEHOLDER_TEXT.finditer(line):
            inner = found.group(0)[1:-1]
            if inner.rstrip("/") in HTML_TAGS:
                continue
            return number, found.group(0)
    return None


def check_placeholders(node, path, allowed_id):
    """Raises ValueError for the first value of the contract that still holds a draft's placeholder. The "mask" patterns are
    regular expressions and are not read."""
    if isinstance(node, str):
        if allowed_id and path == "id" and node == PLACEHOLDER_ID:
            return
        hit = find_placeholder(node.replace(PLACEHOLDER_ID, ""))  # the named id text, written as a mention, is not a slot
        if hit:
            number, text = hit
            where = path if "\n" not in node.strip("\n") else "%s line %d" % (path, number)
            raise ValueError("%s still holds the placeholder %s: write the real value" % (where, clean(text, 40)))
    elif isinstance(node, dict):
        for key, value in node.items():
            if key != "mask":
                check_placeholders(value, "%s.%s" % (path, key) if path else str(key), allowed_id)
    elif isinstance(node, list):
        for position, item in enumerate(node, 1):
            label = item.get("id") if isinstance(item, dict) and isinstance(item.get("id"), str) else None
            check_placeholders(item, "%s[%s]" % (path, label if label and ID_PATTERN.fullmatch(label) else position), allowed_id)


def read_contract(text, placeholder_id=False):
    """Returns (contract mapping, criteria). Raises ValueError when the contract cannot be read as a contract.

    placeholder_id: the id line may still hold the text "ctr_<issue number>" (a contract that is not filed yet)."""
    try:
        doc = yaml.load(yaml_text_of(text), Loader=StrictLoader)
    except yaml.YAMLError as error:
        raise ValueError("the contract is not readable yaml: %s" % clean(str(error).replace("\n", " "), 160))
    except RecursionError:
        raise ValueError("the contract is nested too deeply")
    if not isinstance(doc, dict):
        raise ValueError("the contract is not a mapping")
    contract_id = doc.get("id")
    if not isinstance(contract_id, str) or not (CONTRACT_ID.fullmatch(contract_id) or (placeholder_id and contract_id == PLACEHOLDER_ID)):
        raise ValueError("the contract has no id of the form ctr_<number>")
    criteria = doc.get("criteria")
    if not isinstance(criteria, list) or not criteria:
        raise ValueError("the contract has no criteria list")
    seen = set()
    result = []
    for position, item in enumerate(criteria, 1):
        if not isinstance(item, dict):
            raise ValueError("criterion %d is not a mapping" % position)
        cid = item.get("id")
        if not isinstance(cid, str) or not ID_PATTERN.fullmatch(cid):
            raise ValueError("criterion %d has no usable id (letters, digits, dot, dash, underscore)" % position)
        if cid in seen:
            raise ValueError("the criterion id %s appears twice" % cid)
        seen.add(cid)
        kind = item.get("verify")
        if kind not in KINDS:
            raise ValueError("criterion %s: verify must be one of test, command, manual" % cid)
        entry = {"id": cid, "kind": kind, "run": None, "masks": [], "minutes": DEFAULT_MINUTES, "reason": None}
        present = [key for key in RERUN_KEYS if key in item]
        if kind != "command":
            if present:
                raise ValueError("criterion %s: %s only belong to a verify: command criterion" % (cid, "/".join(present)))
            result.append(entry)
            continue
        has_run = "run" in item
        has_off = "rerun" in item or "rerun_reason" in item
        if has_run == has_off:
            raise ValueError("criterion %s: a command criterion needs exactly one of run: and rerun: false with rerun_reason:" % cid)
        if has_off:
            if item.get("rerun") is not False:
                raise ValueError("criterion %s: rerun must be written false (or left out, with run:)" % cid)
            reason = item.get("rerun_reason")
            if not isinstance(reason, str) or not reason.strip():
                raise ValueError("criterion %s: rerun: false needs a non-empty rerun_reason" % cid)
            if "mask" in item or "timeout_minutes" in item:
                raise ValueError("criterion %s: mask and timeout_minutes go with run:, not with rerun: false" % cid)
            entry["reason"] = reason.strip()
            result.append(entry)
            continue
        run = item["run"]
        if not isinstance(run, str) or not run.strip():
            raise ValueError("criterion %s: run must be a non-empty text" % cid)
        if "\x00" in run:
            raise ValueError("criterion %s: run holds a NUL" % cid)
        if "rerun_reason" in item:
            raise ValueError("criterion %s: rerun_reason goes with rerun: false" % cid)
        entry["run"] = run if run.endswith("\n") else run + "\n"
        masks = item.get("mask", [])
        if not isinstance(masks, list) or len(masks) > MAX_MASKS:
            raise ValueError("criterion %s: mask must be a list of at most %d patterns" % (cid, MAX_MASKS))
        try:
            entry["masks"] = [check_mask(m) for m in masks]
        except ValueError as error:
            raise ValueError("criterion %s: %s" % (cid, error))
        minutes = item.get("timeout_minutes", DEFAULT_MINUTES)
        if isinstance(minutes, bool) or not isinstance(minutes, int) or not 1 <= minutes <= MAX_MINUTES:
            raise ValueError("criterion %s: timeout_minutes must be a whole number from 1 to %d" % (cid, MAX_MINUTES))
        entry["minutes"] = minutes
        result.append(entry)
    total = sum(e["minutes"] for e in result if e["run"] is not None)
    if total > MAX_TOTAL_MINUTES:
        raise ValueError("the time limits of the rerun criteria add up to %d minutes: at most %d" % (total, MAX_TOTAL_MINUTES))
    return doc, result


# ------------------------------------------------------------------ git
def git(root, *args):
    done = subprocess.run(
        ["git", "-C", root, *args], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=120
    )
    if done.returncode != 0:
        raise ValueError("git %s failed: %s" % (args[0], clean(done.stderr.decode("utf-8", "replace").strip(), 160)))
    return done.stdout.decode("utf-8", "replace").strip()


def checkout_state(base_ref):
    try:
        root = os.path.realpath(git(os.getcwd(), "rev-parse", "--show-toplevel"))
        head = git(root, "rev-parse", "--verify", "HEAD^{commit}")
        base_commit = git(root, "rev-parse", "--verify", base_ref + "^{commit}")
        base = git(root, "merge-base", base_commit, head)
    except (ValueError, subprocess.SubprocessError, OSError) as error:
        fail("cannot read the checkout: %s" % error)
    if not HEX40.fullmatch(head) or not HEX40.fullmatch(base):
        fail("git gave a commit that is not 40 hex digits")
    return root, head, base


# ------------------------------------------------------------------ normalization
def normalize(text, paths, masks):
    text = text.replace("\r\n", "\n").replace("\r", "\n")
    text = ANSI.sub("", text)
    for path, label in sorted(paths, key=lambda pair: -len(pair[0])):
        text = text.replace(path, label)
    lines = []
    for line in text.split("\n"):
        for mask in masks:
            line = mask.sub("<MASK>", line)
        lines.append(line.rstrip())
    while lines and lines[-1] == "":
        lines.pop()
    return lines


# ------------------------------------------------------------------ running one criterion
def run_criterion(entry, root, head, base):
    """Runs one criterion. Returns a dict: status ok/timeout/toolong/error, code, lines."""
    scale = os.environ.get("RERUN_VERIFY_SECONDS_PER_MINUTE", "60")
    try:
        limit = entry["minutes"] * float(scale)
    except ValueError:
        fail("RERUN_VERIFY_SECONDS_PER_MINUTE is not a number")
    scratch = os.path.realpath(tempfile.mkdtemp(prefix="rerun-verify."))
    try:
        for sub in ("home", "tmp"):
            os.mkdir(os.path.join(scratch, sub))
        script = os.path.join(scratch, "run.sh")
        with open(script, "w", encoding="utf-8", newline="\n") as handle:
            handle.write(entry["run"])
        caller_path = os.environ.get("PATH")
        if not caller_path:
            return {"status": "error", "message": "PATH is empty, so nothing can be run"}
        env = {
            "PATH": caller_path,
            "HOME": os.path.join(scratch, "home"),
            "TMPDIR": os.path.join(scratch, "tmp"),
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
            "TZ": "UTC",
            "NO_COLOR": "1",
            "TERM": "dumb",
            "GIT_CONFIG_NOSYSTEM": "1",
            "BASE": base,
            "HEAD": head,
        }
        try:
            proc = subprocess.Popen(
                ["bash", "--noprofile", "--norc", script],
                cwd=root,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                start_new_session=True,
            )
        except OSError as error:
            return {"status": "error", "message": "cannot start bash: %s" % error.strerror}
        status = "ok"
        buf = bytearray()
        deadline = time.monotonic() + limit
        fd = proc.stdout.fileno()
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                status = "timeout"
                break
            ready, _, _ = select.select([fd], [], [], min(remaining, 0.5))
            if ready:
                chunk = os.read(fd, 65536)
                if not chunk:
                    break
                buf += chunk
                if len(buf) > RAW_CAP:
                    status = "toolong"
                    break
            elif proc.poll() is not None:
                break
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        proc.wait()
        proc.stdout.close()
        if status != "ok":
            return {"status": status}
        code = proc.returncode
        if code < 0:
            code = 128 - code
        text = bytes(buf).decode("utf-8", errors="replace")
        lines = normalize(text, [(root, "<ROOT>"), (scratch, "<TMP>")], entry["masks"])
        return {"status": "ok", "code": code, "lines": lines, "paths": [(root, "<ROOT>"), (scratch, "<TMP>")]}
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


def too_long(lines):
    return len(lines) > MAX_LINES or len("\n".join(lines).encode("utf-8")) > MAX_BYTES


def explain(entry, result):
    cid = entry["id"]
    if result["status"] == "timeout":
        return "criterion %s: the run did not finish within %d minute(s) (timeout_minutes)" % (cid, entry["minutes"])
    if result["status"] == "toolong":
        return "criterion %s: the run wrote more than %d bytes" % (cid, RAW_CAP)
    if result["status"] == "error":
        return "criterion %s: %s" % (cid, result["message"])
    if too_long(result["lines"]):
        return "criterion %s: the output has more than %d lines or %d KiB after normalization: write the run: so that it prints less" % (
            cid,
            MAX_LINES,
            MAX_BYTES // 1024,
        )
    return None


# ------------------------------------------------------------------ the blocks of a pull request body
def read_blocks(body):
    """Returns ({id: (head, base, exit, text)}, [problems])."""
    lines = lines_of(body)
    blocks = {}
    problems = []
    i = 0
    while i < len(lines):
        opener = re.match(r" {0,3}(`{3,}|~{3,})(.*)$", lines[i])
        if not opener or (opener.group(1)[0] == "`" and "`" in opener.group(2)):
            i += 1
            continue
        fence, info = opener.group(1), opener.group(2).strip()
        closer = re.compile(" {0,3}" + re.escape(fence[0]) + "{" + str(len(fence)) + ",}[ \\t]*")
        j = i + 1
        while j < len(lines) and not closer.fullmatch(lines[j]):
            j += 1
        closed = j < len(lines)
        words = info.split()
        if words and words[0] == "verify-output":
            match = HEADER.fullmatch(info)
            if not match:
                problems.append("a verify-output block has a header that is not 'verify-output <id> head=<40 hex> base=<40 hex> exit=<code>': %s" % clean(info, 120))
            elif not closed:
                problems.append("the verify-output block of %s is not closed" % match.group(1))
            elif match.group(1) in blocks:
                problems.append("the pull request body has a second verify-output block for %s" % match.group(1))
            elif int(match.group(4)) > 255:
                problems.append("the verify-output block of %s has an exit code above 255" % match.group(1))
            else:
                blocks[match.group(1)] = (match.group(2), match.group(3), int(match.group(4)), lines[i + 1 : j])
        i = j + 1
    return blocks, problems


def render_block(cid, head, base, code, lines):
    longest = max([len(m) for m in re.findall(r"`+", "\n".join(lines))] or [0])
    fence = "`" * max(3, longest + 1)
    return "\n".join(["%sverify-output %s head=%s base=%s exit=%d" % (fence, cid, head, base, code), *lines, fence])


# ------------------------------------------------------------------ the three forms
def read_text(path):
    try:
        with open(path, "rb") as handle:
            return handle.read().decode("utf-8")
    except (OSError, UnicodeError) as error:
        fail("cannot read %s: %s" % (path, getattr(error, "strerror", None) or "not UTF-8"))


def load_contract(path, placeholder_id=False):
    try:
        return read_contract(read_text(path), placeholder_id)
    except ValueError as error:
        fail(str(error))


def do_lint(args):
    filed = args[:1] == ["--filed"]
    if filed:
        args = args[1:]
    if len(args) != 1:
        usage("--lint-contract takes one file (and --filed before it)")
    doc, criteria = load_contract(args[0], not filed)
    if "after_merge" in doc:
        later = doc["after_merge"]
        if not isinstance(later, list) or not later or not all(isinstance(item, str) and item.strip() for item in later):
            fail("after_merge must be a non-empty list of non-empty texts (leave the key out when there is nothing to read after the merge)")
    try:
        check_placeholders(doc, "", not filed)
    except ValueError as error:
        fail(str(error))
    runs = sum(1 for e in criteria if e["run"] is not None)
    off = sum(1 for e in criteria if e["reason"] is not None)
    print("%s: the contract is readable: %d criteria, %d to rerun, %d marked rerun: false" % (NAME, len(criteria), runs, off))


def parse_flags(args, names):
    values = {}
    i = 0
    while i < len(args):
        if args[i] in names and i + 1 < len(args) and args[i] not in values:
            values[args[i]] = args[i + 1]
            i += 2
        else:
            usage("unknown or repeated argument: %s" % clean(args[i], 60))
    for name in names:
        if name not in values:
            usage("%s is needed" % name)
    return values


def do_emit(args):
    values = parse_flags(args, ["--contract", "--base-ref"])
    _, criteria = load_contract(values["--contract"])
    root, head, base = checkout_state(values["--base-ref"])
    out = []
    failed = False
    for entry in [e for e in criteria if e["run"] is not None]:
        result = run_criterion(entry, root, head, base)
        problem = explain(entry, result)
        if problem:
            print("%s: %s" % (NAME, clean(problem, 400)), file=sys.stderr)
            failed = True
            continue
        out.append(render_block(entry["id"], head, base, result["code"], result["lines"]))
    if failed:
        fail("no block was made: see above")
    if not out:
        print("%s: the contract has no criterion to rerun, so there is no block to paste" % NAME, file=sys.stderr)
        return
    print("\n\n".join(out))


def do_check(args):
    values = parse_flags(args, ["--contract-json"])
    try:
        data = json.loads(read_text(values["--contract-json"]))
    except ValueError:
        fail("the contract json file is not JSON")
    if not isinstance(data, dict):
        fail("the contract json file is not an object")
    for key in ("contract_yaml", "pr_body"):
        if not isinstance(data.get(key), str):
            fail("the contract json file has no text field %s" % key)
    number = data.get("contract_number")
    if isinstance(number, bool) or not isinstance(number, int) or number < 1:
        fail("the contract json file has no contract number")
    for key in ("head_sha", "base_sha"):
        if not isinstance(data.get(key), str) or not HEX40.fullmatch(data[key]):
            fail("the contract json file has no 40-digit %s commit" % key)
    try:
        doc, criteria = read_contract(data["contract_yaml"])
    except ValueError as error:
        fail(str(error))
    if doc["id"] != "ctr_%d" % number:
        fail("the contract says %s but the pull request closes issue #%d" % (doc["id"], number))
    root, head, base = checkout_state(data["base_sha"])
    if head != data["head_sha"]:
        fail("the checkout is at %s but the pull request head is %s: check out the head commit" % (head[:12], data["head_sha"][:12]))

    by_id = {e["id"]: e for e in criteria}
    runs = [e for e in criteria if e["run"] is not None]
    for entry in criteria:
        if entry["reason"] is not None:
            print("::notice::%s: criterion %s is not rerun (rerun: false): %s" % (NAME, entry["id"], clean(entry["reason"], 160)))
    blocks, problems = read_blocks(data["pr_body"])
    for cid in sorted(blocks):
        if cid not in by_id:
            problems.append("the verify-output block %s names no criterion of the contract" % cid)
        elif by_id[cid]["run"] is None:
            problems.append("the verify-output block %s is for a criterion that is not rerun" % cid)
    for entry in runs:
        block = blocks.get(entry["id"])
        if block is None:
            problems.append("criterion %s has no verify-output block in the pull request body: make it with --emit and paste it" % entry["id"])
            continue
        if block[0] != head:
            problems.append("criterion %s: the block is for head %s, not the pull request head %s" % (entry["id"], block[0][:12], head[:12]))
        if block[1] != base:
            problems.append("criterion %s: the block is for base %s, not the merge base %s" % (entry["id"], block[1][:12], base[:12]))
    if problems:
        for problem in problems:
            print("::error::%s: %s" % (NAME, clean(problem, 400)))
            print("%s: %s" % (NAME, clean(problem, 400)), file=sys.stderr)
        sys.exit(1)
    if not runs:
        print("::notice::%s: the contract has no criterion to rerun" % NAME)
        return

    bad = 0
    for entry in runs:
        result = run_criterion(entry, root, head, base)
        problem = explain(entry, result)
        if problem:
            print("::error::%s: %s" % (NAME, clean(problem, 400)))
            print("%s: %s" % (NAME, clean(problem, 400)), file=sys.stderr)
            bad += 1
            continue
        _, _, pasted_code, pasted_raw = blocks[entry["id"]]
        pasted = normalize("\n".join(pasted_raw), result["paths"], entry["masks"])
        messages = []
        if pasted_code != result["code"]:
            messages.append("criterion %s: the block says exit=%d but the rerun exited with %d" % (entry["id"], pasted_code, result["code"]))
        if pasted != result["lines"]:
            at = 0
            while at < min(len(pasted), len(result["lines"])) and pasted[at] == result["lines"][at]:
                at += 1
            messages.append(
                "criterion %s: the output differs from the rerun at line %d (pasted: '%s'; rerun: '%s')"
                % (
                    entry["id"],
                    at + 1,
                    clean(pasted[at]) if at < len(pasted) else "<no such line>",
                    clean(result["lines"][at]) if at < len(result["lines"]) else "<no such line>",
                )
            )
        for message in messages:
            print("::error::%s: %s" % (NAME, clean(message, 700)))
            print("%s: %s" % (NAME, clean(message, 700)), file=sys.stderr)
        if messages:
            bad += 1
        else:
            print("%s: criterion %s: the rerun gives the pasted exit code and output (%d line(s))" % (NAME, entry["id"], len(pasted)))
    if bad:
        sys.exit(1)
    print("%s: ok: %d criterion(s) rerun at head %s" % (NAME, len(runs), head[:12]))


def main(argv):
    if not argv:
        usage("a form is needed")
    form, rest = argv[0], argv[1:]
    if form == "--lint-contract":
        do_lint(rest)
    elif form == "--emit":
        do_emit(rest)
    elif form == "--check":
        do_check(rest)
    else:
        usage("unknown form: %s" % clean(form, 60))


main(sys.argv[1:])
PYTHON
