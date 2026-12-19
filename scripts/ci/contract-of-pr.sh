#!/usr/bin/env bash
# Finds the approved contract of a pull request, and says whether it can still be trusted.
#
#   scripts/ci/contract-of-pr.sh [--github-output <file>]
#
# A contract is a GitHub issue (labels "contract" and "approved") whose body holds one yaml block. A pull request
# names its contract twice: by its branch (ctr-<N>-<name>) and by one closing line "Closes #N" in its description.
# This script reads the pull request, the contract issue and the history of the "approved" label through the GitHub API,
# and writes down what a later step needs to check the pull request against the contract. It only reads: it calls no
# API that writes, and it never runs anything it has read.
#
# It fails (exit 1, with the reason) when one of these does not hold. Anything it cannot read counts as not holding.
#   - The pull request is not from a fork, and the commit the API reports as its head is the commit the event is about.
#   - The branch is ctr-<N>-<name>, and the description (read from the API now, not taken from the event) has exactly one
#     closing word, written "Closes #N", with the same N.
#   - Issue #N is an issue (not a pull request) of this repository, it is open, and it has the labels contract and approved.
#   - The newest "labeled" or "unlabeled" event of the label approved is "labeled", it was made by a user (not a bot, not
#     through a GitHub App) whose login is the owner of the repository. The owner is read from the event's repository, not
#     from any file a pull request can change.
#   - The issue was not edited after that approval. Approving again after an edit is what makes a contract valid again.
#   - The issue body has exactly one yaml block, strictly written (no duplicate keys, no anchors), a mapping whose id is
#     ctr_<N> and whose criteria is a list that is not empty.
#
# A pull request that is not about a contract passes with a notice (nothing to check) only when its branch does not start
# with "ctr-" and its author is the owner of the repository or dependabot[bot]; a push (to main) has no pull request and
# passes the same way. Any other event, and any other author, fails.
#
# What it reads (environment): GITHUB_EVENT_NAME, GITHUB_EVENT_PATH, GITHUB_HEAD_REF, GITHUB_REPOSITORY,
# GITHUB_REPOSITORY_OWNER, GITHUB_API_URL (default https://api.github.com) and GH_TOKEN (read-only is enough; it is sent
# to the API address only, never printed, and redirects are not followed).
#
# Output: one line of JSON on stdout, or, with --github-output <file>, the lines "applicable=true|false" and
# "contract=<base64 of that JSON>" appended to the file (a description and a contract can hold any character, and base64
# keeps them out of the format of that file). The JSON is
#   {"applicable": false, "reason": "..."}                      nothing to check
#   {"applicable": true, "contract_number": N, "pr_number": n, "head_sha": "...", "base_sha": "...",
#    "contract_yaml": "<the yaml block, without its fence>", "pr_body": "<the description>"}
# head_sha and base_sha come from the event (the base is where the pull request started from the base branch).
#
# Needs bash and python3 with PyYAML. Exit status: 0 read and holds; 1 does not hold or cannot be read; 2 usage.
set -euo pipefail

NAME="contract-of-pr"

fail() {
    echo "::error::$NAME: $1" >&2
    echo "$NAME: $1" >&2
    exit "${2:-1}"
}

github_output=""
while [ $# -gt 0 ]; do
    case $1 in
        --github-output)
            [ $# -ge 2 ] || fail "--github-output needs a file" 2
            github_output=$2
            shift 2
            ;;
        *) fail "unknown argument: $1" 2 ;;
    esac
done

command -v python3 > /dev/null 2>&1 || fail "python3 is needed"

python3 -I - "$github_output" <<'PYTHON'
import base64
import datetime
import http.client
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

try:
    import yaml
except ImportError:
    print("::error::contract-of-pr: PyYAML is needed to read a contract", file=sys.stderr)
    sys.exit(1)

NAME = "contract-of-pr"
OUTPUT_FILE = sys.argv[1]
CONTRACT_LABEL = "contract"
APPROVED_LABEL = "approved"
PAGE = 100
MAX_PAGES = 10
MAX_ANSWER = 8 * 1024 * 1024
MAX_OUTPUT = 900_000  # a step output is limited to 1 MB

SHA_RE = re.compile(r"[0-9a-f]{40}")
OWNER_RE = re.compile(r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})")
REPO_RE = re.compile(r"([A-Za-z0-9](?:[A-Za-z0-9-]{0,38}))/([A-Za-z0-9._-]+)")
CONTRACT_BRANCH_RE = re.compile(r"ctr-([1-9][0-9]{0,8})-[A-Za-z0-9._/-]+")
TIMESTAMP_RE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z")
# every form that could close an issue; reading too many only stops a pull request
CLOSING_RE = re.compile(
    r"(?<![A-Za-z0-9])(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?)(?:\s*:)?\s*[\[<(]?\s*"
    r"(?:(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#[0-9]+|GH-[0-9]+|https?://\S+)",
    re.IGNORECASE,
)
CLOSES_RE = re.compile(r"Closes #([1-9][0-9]{0,8})")
LAST_EDITED_QUERY = (
    "query($owner:String!,$repo:String!,$number:Int!){repository(owner:$owner,name:$repo)"
    "{issue(number:$number){lastEditedAt}}}"
)
NONE = type(None)


class Stop(Exception):
    """A condition does not hold, or could not be read."""


def fail(message):
    print("::error::%s: %s" % (NAME, message), file=sys.stderr)
    print("%s: %s" % (NAME, message), file=sys.stderr)
    sys.exit(1)


def notice(message):
    print("::notice::%s: %s" % (NAME, message), file=sys.stderr)


# ------------------------------------------------------------- strict reading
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
            raise yaml.YAMLError("duplicate key")
        out[key] = loader.construct_object(value_node, deep=True)
    return out


def strict_bool(loader, node):
    if node.value not in ("true", "false"):
        raise yaml.YAMLError("a boolean must be written true or false")
    return node.value == "true"


StrictLoader.add_constructor("tag:yaml.org,2002:map", strict_mapping)
StrictLoader.add_constructor("tag:yaml.org,2002:bool", strict_bool)


def strict_json(text):
    def pairs(items):
        out = dict(items)
        if len(out) != len(items):
            raise ValueError("duplicate key")
        return out

    def constant(_):
        raise ValueError("NaN and Infinity are not allowed")

    return json.loads(text, object_pairs_hook=pairs, parse_constant=constant)


def need(obj, key, *types):
    """obj[key], only when it is there and of exactly one of the types."""
    if type(obj) is not dict or key not in obj:
        raise Stop("the field '%s' is missing" % key)
    if type(obj[key]) not in types:
        raise Stop("the field '%s' has an unexpected type" % key)
    return obj[key]


def need_sha(obj, key):
    value = need(obj, key, str)
    if not SHA_RE.fullmatch(value):
        raise Stop("the field '%s' is not a commit id" % key)
    return value


def need_time(obj, key):
    value = need(obj, key, str)
    if not TIMESTAMP_RE.fullmatch(value):
        raise Stop("the field '%s' is not a time" % key)
    return datetime.datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ")


def need_number(obj, key):
    value = need(obj, key, int)
    if value < 1:
        raise Stop("the field '%s' is not a positive number" % key)
    return value


# ------------------------------------------------------------------ the API
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect)


class Api:
    def __init__(self, root, token, repository):
        self.root = root
        self.token = token
        self.repository = repository

    def call(self, method, url, what, payload=None):
        data = None if payload is None else json.dumps(payload).encode()
        request = urllib.request.Request(url, data=data, method=method)
        request.add_header("Authorization", "Bearer " + self.token)
        request.add_header("Accept", "application/vnd.github+json")
        request.add_header("X-GitHub-Api-Version", "2022-11-28")
        request.add_header("User-Agent", NAME)
        if data is not None:
            request.add_header("Content-Type", "application/json")
        try:
            with OPENER.open(request, timeout=30) as answer:
                raw = answer.read(MAX_ANSWER + 1)
        except urllib.error.HTTPError as error:
            raise Stop("%s: the API answered %d" % (what, error.code))
        except (urllib.error.URLError, http.client.HTTPException, OSError, ValueError) as error:
            raise Stop("%s: the API could not be reached (%s)" % (what, type(error).__name__))
        if len(raw) > MAX_ANSWER:
            raise Stop("%s: the answer is too long" % what)
        try:
            return strict_json(raw.decode("utf-8"))
        except (ValueError, UnicodeDecodeError, RecursionError):
            raise Stop("%s: the answer is not JSON" % what)

    def get(self, path, what, query=""):
        url = "%s/repos/%s/%s" % (self.root, self.repository, path)
        if query:
            url += "?" + query
        return self.call("GET", url, what)

    def pages(self, path, what):
        """Every item of a list, only when the list ends within MAX_PAGES pages."""
        items = []
        for page in range(1, MAX_PAGES + 1):
            batch = self.get(path, what, "per_page=%d&page=%d" % (PAGE, page))
            if type(batch) is not list or len(batch) > PAGE:
                raise Stop("%s: an unexpected answer" % what)
            items.extend(batch)
            if len(batch) < PAGE:
                return items
        raise Stop("%s: the list does not end within %d pages" % (what, MAX_PAGES))

    def graphql(self, variables, what):
        root = self.root
        url = root[: -len("/api/v3")] + "/api/graphql" if root.endswith("/api/v3") else root + "/graphql"
        return self.call("POST", url, what, {"query": LAST_EDITED_QUERY, "variables": variables})


# ------------------------------------------------------------------- reading
def read_event(path):
    try:
        with open(path, encoding="utf-8") as handle:
            doc = strict_json(handle.read())
    except (OSError, ValueError, UnicodeDecodeError, RecursionError):
        raise Stop("the event file cannot be read")
    pull = need(doc, "pull_request", dict)
    return (
        need_number(pull, "number"),
        need_sha(need(pull, "head", dict), "sha"),
        need_sha(need(pull, "base", dict), "sha"),
    )


def closing_number(body):
    found = list(CLOSING_RE.finditer(body))
    if len(found) != 1:
        raise Stop("the description needs exactly one closing reference")
    exact = CLOSES_RE.fullmatch(found[0].group(0))
    following = body[found[0].end(): found[0].end() + 1]
    if exact is None or re.match(r"[A-Za-z0-9_]", following):
        raise Stop("the closing reference is not written 'Closes #N'")
    return int(exact.group(1))


def contract_block(body):
    """The text of the one yaml block of the contract issue."""
    lines = body.splitlines()
    starts = [i for i, line in enumerate(lines) if line.startswith("```yaml")]
    if len(starts) != 1 or lines[starts[0]].rstrip() != "```yaml":
        raise Stop("the contract body does not have exactly one yaml block")
    for end in range(starts[0] + 1, len(lines)):
        if lines[end].startswith("```"):
            return "\n".join(lines[starts[0] + 1: end])
    raise Stop("the yaml block of the contract is not closed")


def check_contract_yaml(text, number):
    try:
        doc = yaml.load(text, Loader=StrictLoader)  # a second document raises
    except (yaml.YAMLError, ValueError, TypeError, RecursionError):
        raise Stop("the contract yaml cannot be read strictly")
    if type(doc) is not dict:
        raise Stop("the contract yaml is not a mapping")
    if doc.get("id") != "ctr_%d" % number:
        raise Stop("the contract id is not ctr_%d" % number)
    criteria = doc.get("criteria")
    if type(criteria) is not list or not criteria:
        raise Stop("the contract has no list of criteria")


def label_names(issue):
    names = set()
    for label in need(issue, "labels", list):
        names.add(need(label, "name", str).lower())
    return names


def latest_approval(api, number):
    history = []
    for event in api.pages("issues/%d/events" % number, "the events of the contract"):
        kind = need(event, "event", str)
        if kind not in ("labeled", "unlabeled"):
            continue
        if need(need(event, "label", dict), "name", str).lower() != APPROVED_LABEL:
            continue
        history.append((need_time(event, "created_at"), need(event, "id", int), event))
    if not history:
        raise Stop("no event shows who approved the contract")
    when, _, event = max(history, key=lambda item: item[:2])
    return when, event


def run():
    event_name = os.environ.get("GITHUB_EVENT_NAME", "")
    if event_name == "push":
        return {"applicable": False, "reason": "a push has no pull request: nothing to check"}
    if event_name != "pull_request":
        raise Stop("the event '%s' is not a pull request or a push" % event_name)

    repository = os.environ.get("GITHUB_REPOSITORY", "")
    owner = os.environ.get("GITHUB_REPOSITORY_OWNER", "")
    head_ref = os.environ.get("GITHUB_HEAD_REF", "")
    root = os.environ.get("GITHUB_API_URL", "https://api.github.com").rstrip("/")
    token = os.environ.get("GH_TOKEN", "")
    event_path = os.environ.get("GITHUB_EVENT_PATH", "")
    if not REPO_RE.fullmatch(repository) or not OWNER_RE.fullmatch(owner):
        raise Stop("the repository or its owner is not given")
    if repository.split("/")[0].lower() != owner.lower():
        raise Stop("the owner is not the owner of the repository")
    if not head_ref:
        raise Stop("the head branch is not given")
    if not re.fullmatch(r"https?://[^\s/?#]+(?:/[^\s?#]*)?", root):
        raise Stop("GITHUB_API_URL is not an http(s) address")
    if not token or re.search(r"\s", token):
        raise Stop("GH_TOKEN is not given")
    if not event_path:
        raise Stop("the event file is not given")

    number, event_head, event_base = read_event(event_path)
    api = Api(root, token, repository)

    pull = api.get("pulls/%d" % number, "the pull request")
    if need_number(pull, "number") != number:
        raise Stop("the answer is not this pull request")
    head = need(pull, "head", dict)
    base = need(pull, "base", dict)
    if need_sha(head, "sha") != event_head:
        raise Stop("the head of the pull request is no longer the commit of this run")
    if need(head, "ref", str) != head_ref:
        raise Stop("the head branch is not the one this run is about")
    head_repo = need(head, "repo", dict)
    base_repo = need(base, "repo", dict)
    if (need(head_repo, "id", int) != need(base_repo, "id", int)
            or need(head_repo, "full_name", str).lower() != repository.lower()
            or need(base_repo, "full_name", str).lower() != repository.lower()):
        raise Stop("the pull request is from a fork")

    if not head_ref.startswith("ctr-"):
        user = need(pull, "user", dict)
        login, kind = need(user, "login", str), need(user, "type", str)
        if (login.lower() == owner.lower() and kind == "User") or (login == "dependabot[bot]" and kind == "Bot"):
            return {"applicable": False,
                    "reason": "the pull request is not about a contract (branch %s): nothing to check" % head_ref}
        raise Stop("a pull request that is not about a contract is from neither the owner nor dependabot")

    match = CONTRACT_BRANCH_RE.fullmatch(head_ref)
    if match is None:
        raise Stop("the branch starts with 'ctr-' and is not written ctr-<N>-<name>")
    contract = int(match.group(1))
    body = need(pull, "body", str, NONE) or ""
    if closing_number(body) != contract:
        raise Stop("the branch and the description name different contracts")

    issue = api.get("issues/%d" % contract, "the contract")
    if need_number(issue, "number") != contract:
        raise Stop("the answer is not the contract issue")
    if not need(issue, "repository_url", str).lower().endswith("/repos/%s" % repository.lower()):
        raise Stop("the contract issue does not belong to the repository")
    if "pull_request" in issue:
        raise Stop("the contract number is a pull request")
    if need(issue, "state", str) != "open":
        raise Stop("the contract issue is not open")
    names = label_names(issue)
    for wanted in (CONTRACT_LABEL, APPROVED_LABEL):
        if wanted not in names:
            raise Stop("the contract issue does not have the '%s' label" % wanted)

    approved_at, approval = latest_approval(api, contract)
    if need(approval, "event", str) != "labeled":
        raise Stop("the approval was removed after it was last added")
    actor = need(approval, "actor", dict)
    if need(actor, "type", str) != "User" or need(actor, "login", str).lower() != owner.lower():
        raise Stop("the approval was not added by the owner of the repository")
    if need(approval, "performed_via_github_app", dict, NONE) is not None:
        raise Stop("the approval was added through a GitHub App")

    owner_name, repo_name = repository.split("/")
    answer = api.graphql({"owner": owner_name, "repo": repo_name, "number": contract}, "the last edit of the contract")
    if type(answer) is not dict or "errors" in answer:
        raise Stop("the query for the last edit failed")
    found = need(need(need(answer, "data", dict), "repository", dict), "issue", dict)
    edited = need(found, "lastEditedAt", str, NONE)
    if edited is not None and need_time(found, "lastEditedAt") > approved_at:
        raise Stop("the contract was edited after the approval: approve it again")

    text = contract_block(need(issue, "body", str, NONE) or "")
    check_contract_yaml(text, contract)
    return {
        "applicable": True,
        "contract_number": contract,
        "pr_number": number,
        "head_sha": event_head,
        "base_sha": event_base,
        "contract_yaml": text,
        "pr_body": body,
    }


try:
    result = run()
except Stop as error:
    fail(str(error))

line = json.dumps(result, sort_keys=True, ensure_ascii=False)
if not result["applicable"]:
    notice(result["reason"])
encoded = base64.b64encode(line.encode("utf-8")).decode("ascii")
if len(encoded) > MAX_OUTPUT:
    fail("the description and the contract are too long to hand on")
if OUTPUT_FILE:
    with open(OUTPUT_FILE, "a", encoding="utf-8") as handle:
        handle.write("applicable=%s\n" % ("true" if result["applicable"] else "false"))
        handle.write("contract=%s\n" % encoded)
else:
    print(line)
PYTHON
