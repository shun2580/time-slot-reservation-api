#!/usr/bin/env bash
# Fails when a Dockerfile or a compose file of this repository takes an image from a registry without a digest.
#
#   scripts/ci/check-image-pins.sh [--list | --dockerfiles]
#
# What is read: every tracked file that is a Dockerfile (Dockerfile, Dockerfile.*, *.Dockerfile, Containerfile) or a
# compose file (a YAML file with "compose" or "override" in its name, or with a top-level "services" key).
#
# Every reference taken from a registry by default has to be written as name:tag@sha256:<digest>:
#   - in a Dockerfile: FROM, COPY --from and RUN --mount=from=. A reference to an earlier stage of the same file, and
#     "scratch", are not taken from a registry. Variables are replaced by the defaults of the ARG lines before the
#     first FROM, so a FROM that selects a stage by an ARG is a reference to that stage.
#   - in a compose file: image. Variables are replaced by their defaults (${NAME:-default}). The name of an image that
#     a service of the same file builds is not taken from a registry; such a name has to start with the local prefix
#     below and have no "/" and no digest. A "dockerfile:" it names has to be a Dockerfile by the names above.
# What cannot be read for certain (a variable without a default, an image written in a flow mapping, as an alias or as
# a block scalar, dockerfile_inline) fails the check. A repository without any such file passes.
#
# --list prints the references taken from a registry, one per line, sorted and without repeats, instead of the report.
# --dockerfiles prints the paths of the tracked Dockerfiles. scripts/ci/scan-images.sh reads both.
#
# Needs bash, git and python3 (standard library only). Nothing is fetched.
# Exit status: 0 every reference has a digest; 1 one has not, or a file could not be judged; 2 usage.
set -euo pipefail

NAME="check-image-pins"
# product: the names of the images this repository builds itself start with this.
LOCAL_IMAGE_PREFIX="local-"
# product: directories that are not read, each ending in "/" (for example records that are never run). Keep it empty
# when there is no such directory.
EXCLUDED_DIRS=()

usage() {
    echo "usage: scripts/ci/$NAME.sh [--list | --dockerfiles]" >&2
}

mode=report
for arg in "$@"; do
    case $arg in
        --list) mode=list ;;
        --dockerfiles) mode=dockerfiles ;;
        -h | --help) usage; exit 0 ;;
        *) usage; echo "::error::$NAME: unknown argument: $arg" >&2; exit 2 ;;
    esac
done

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$here/../.." && pwd)

exec python3 -I - "$ROOT" "$mode" "$LOCAL_IMAGE_PREFIX" "${EXCLUDED_DIRS[@]}" <<'PYTHON'
import re
import subprocess
import sys

NAME = "check-image-pins"
ROOT, MODE, PREFIX = sys.argv[1:4]
EXCLUDED = tuple(sys.argv[4:])
PINNED = re.compile(r"[^\s@$]+:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}@sha256:[0-9a-f]{64}")
LOCAL_NAME = re.compile(re.escape(PREFIX) + r"[a-z0-9._-]*(:[A-Za-z0-9_][A-Za-z0-9_.-]*)?")
VARIABLE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")

registry = []  # (path, line, reference)
problems = []  # (path, line, message)


class Unresolved(Exception):
    pass


def expand(text, values):
    """Replace variables by their known values or their written defaults."""
    out, i = [], 0
    while i < len(text):
        if text[i] != "$":
            out.append(text[i])
            i += 1
            continue
        if text[i + 1:i + 2] == "$":
            out.append("$")
            i += 2
            continue
        if text[i + 1:i + 2] == "{":
            depth, j = 1, i + 2
            while j < len(text) and depth:
                depth += {"{": 1, "}": -1}.get(text[j], 0)
                j += 1
            if depth:
                raise Unresolved("an unclosed ${")
            inner, i = text[i + 2:j - 1], j
        else:
            match = VARIABLE.match(text, i + 1)
            if not match:
                raise Unresolved("a lone $")
            inner, i = match.group(0), match.end()
        match = VARIABLE.match(inner)
        if not match:
            raise Unresolved("a variable that cannot be read")
        name, rest = match.group(0), inner[match.end():]
        value = values.get(name)
        if rest.startswith(":-"):
            out.append(value if value else expand(rest[2:], values))
        elif rest.startswith("-"):
            out.append(value if value is not None else expand(rest[1:], values))
        elif value is not None and (rest == "" or rest.startswith(("?", ":?"))):
            out.append(value)
        else:
            raise Unresolved("the variable %s has no default" % name)
    return "".join(out)


def unquote(text):
    if len(text) >= 2 and text[0] == text[-1] and text[0] in "\"'":
        return text[1:-1]
    return text


def take(path, line, reference):
    registry.append((path, line, reference))
    if not PINNED.fullmatch(reference):
        problems.append((path, line, "not written as name:tag@sha256:<digest>: %s" % reference))


def logical_lines(text):
    """Join continued lines of a Dockerfile; comment lines are dropped."""
    buffered, start = "", 0
    for number, line in enumerate(text.splitlines(), 1):
        if line.lstrip().startswith("#"):
            continue
        if not buffered:
            start = number
        if line.rstrip().endswith("\\"):
            buffered += line.rstrip()[:-1] + " "
            continue
        buffered += line
        if buffered.strip():
            yield start, buffered.split()
        buffered = ""
    if buffered.strip():
        yield start, buffered.split()


def check_dockerfile(path, text):
    if re.search(r"(?im)^#\s*(escape|syntax)\s*=", text):
        problems.append((path, 1, "a parser directive (escape, syntax) is not supported"))
    arguments, stages, count = {}, set(), 0

    def source(line, value):
        value = unquote(value)
        if value.lower() in stages or (value.isdigit() and int(value) < count - 1):
            return
        take(path, line, value)

    for line, words in logical_lines(text):
        if words[0].upper() == "ONBUILD":
            words = words[1:]
        if not words:
            continue
        instruction, rest = words[0].upper(), words[1:]
        try:
            if instruction == "ARG" and count == 0:
                for token in rest:
                    if "=" in token:
                        key, value = token.split("=", 1)
                        arguments[key] = expand(unquote(value), arguments)
            elif instruction == "FROM":
                operands = [word for word in rest if not word.startswith("--")]
                if not operands:
                    problems.append((path, line, "FROM without an image"))
                    continue
                reference = expand(unquote(operands[0]), arguments)
                if reference != "scratch" and reference.lower() not in stages:
                    take(path, line, reference)
                if len(operands) >= 3 and operands[1].upper() == "AS":
                    stages.add(operands[2].lower())
                count += 1
            elif instruction in ("COPY", "ADD"):
                for token in rest:
                    if token.startswith("--from="):
                        source(line, token[len("--from="):])
            elif instruction == "RUN":
                for token in rest:
                    if token.startswith("--mount="):
                        for part in token[len("--mount="):].split(","):
                            if part.startswith("from="):
                                source(line, part[len("from="):])
        except Unresolved as reason:
            problems.append((path, line, "cannot tell the image: %s" % reason))
    if count == 0:
        problems.append((path, 1, "no FROM line"))


def is_dockerfile(base):
    return re.fullmatch(r"(?i)(dockerfile|containerfile)(\..+)?|.+\.dockerfile", base) is not None


def check_compose(path, text):
    images = []   # (line, written value)
    services = [] # {"build": bool, "image": line or None}
    inside, service_indent, key_indent = False, None, None
    for number, line in enumerate(text.splitlines(), 1):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        if indent == 0:
            inside = re.fullmatch(r"services:\s*(#.*)?", line) is not None
            if line.startswith("services:") and not inside:
                problems.append((path, number, "'services' has to be a block mapping"))
            service_indent = key_indent = None
        elif inside:
            if service_indent is None:
                service_indent = indent
            if indent == service_indent:
                services.append({"build": False, "image": None})
                key_indent = None
            elif services:
                if key_indent is None:
                    key_indent = indent
                if indent == key_indent:
                    if re.match(r"build\s*:", stripped):
                        services[-1]["build"] = True
                    elif re.match(r"image\s*:", stripped):
                        services[-1]["image"] = number
        if re.search(r"[{,]\s*[\"']?(image|dockerfile)[\"']?\s*:", stripped):
            problems.append((path, number, "an image or a Dockerfile in a flow mapping is not supported"))
        if re.match(r"(-\s+)?[\"']?dockerfile_inline[\"']?\s*:", stripped):
            problems.append((path, number, "dockerfile_inline is not supported"))
        named = re.match(r"[\"']?dockerfile[\"']?\s*:(.*)", stripped)
        if named:
            value = unquote(re.split(r"\s+#", named.group(1))[0].strip())
            if not is_dockerfile(value.rsplit("/", 1)[-1]) or "$" in value:
                problems.append((path, number, "this Dockerfile would not be read by its name: %s" % stripped))
        for reference in re.findall(r"docker-image://([^\s\"'\]},]+)", stripped):
            take(path, number, reference)
        if not re.match(r"(-\s+)?[\"']?image[\"']?\s*:", stripped):
            continue
        match = re.fullmatch(r"image:\s+(.+)", stripped)
        value = match.group(1) if match else ""
        if value[:1] in ("\"", "'"):
            quoted = re.fullmatch(r"(\"[^\"]*\"|'[^']*')(\s+#.*)?", value)
            value = unquote(quoted.group(1)) if quoted else ""
        else:
            value = re.split(r"\s+#", value)[0].strip()
        if not value or value[0] in "&*|>#{[!":
            problems.append((path, number, "this form of 'image' is not supported: %s" % stripped))
            continue
        images.append((number, value))

    resolved = []
    for number, value in images:
        try:
            resolved.append((number, expand(value, {})))
        except Unresolved as reason:
            problems.append((path, number, "cannot tell the image: %s" % reason))
    built_lines = {service["image"] for service in services if service["build"]}
    built = {value for number, value in resolved if number in built_lines and LOCAL_NAME.fullmatch(value)}
    for number, value in resolved:
        if value not in built:
            take(path, number, value)


def main():
    listing = subprocess.run(["git", "-C", ROOT, "ls-files", "-z"], check=True, capture_output=True).stdout
    paths = sorted(p for p in listing.decode("utf-8", "surrogateescape").split("\0") if p)
    if EXCLUDED:
        paths = [p for p in paths if not p.startswith(EXCLUDED)]
    if MODE == "dockerfiles":
        for path in paths:
            if is_dockerfile(path.rsplit("/", 1)[-1]):
                print(path)
        return 0
    checked = 0
    for path in paths:
        base = path.rsplit("/", 1)[-1]
        yaml = base.lower().endswith((".yml", ".yaml"))
        if not (yaml or is_dockerfile(base)):
            continue
        try:
            with open("%s/%s" % (ROOT, path), encoding="utf-8") as handle:
                text = handle.read()
        except (OSError, UnicodeError) as error:
            problems.append((path, 1, "cannot be read: %s" % type(error).__name__))
            continue
        if yaml:
            named = re.search(r"(?i)(^|[._-])(compose|override)([._-])", base) is not None
            if not (named or re.search(r"(?m)^services:", text)):
                continue
            check_compose(path, text)
        else:
            check_dockerfile(path, text)
        checked += 1

    if MODE == "list":
        for reference in sorted({reference for _, _, reference in registry}):
            print(reference)
    else:
        for path, line, reference in registry:
            if PINNED.fullmatch(reference):
                print("pinned: %s:%d %s" % (path, line, reference))
    out = sys.stderr if MODE == "list" else sys.stdout
    for path, line, message in problems:
        print("::error file=%s,line=%d::%s: %s" % (path, line, NAME, message), file=out)
    if problems:
        print("%s: %d problem(s) in %d file(s) read" % (NAME, len(problems), checked), file=sys.stderr)
        return 1
    if MODE == "report":
        if checked == 0:
            print("%s: no Dockerfile and no compose file is tracked; nothing to check" % NAME)
        else:
            print("%s: %d reference(s) in %d file(s), all with a digest" % (NAME, len(registry), checked))
    return 0


sys.exit(main())
PYTHON
