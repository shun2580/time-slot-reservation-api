# Workflows

| Required check | What it does | Where it comes from |
| --- | --- | --- |
| `ci` | Tests (at least one executed, none skipped, and no fewer executed than at the base commit), type check, format check and build of this product; and that the output pasted for each command of the contract is what the command prints on the head commit | `ci.yml` |
| `security` | Secrets, static analysis of the code, lock files and dependency advisories, image digests and known vulnerabilities of the images, the workflows themselves | `security.yml`, also run every day and by hand |
| `ai-review` | Result of the AI review (pass / fail / cannot judge) | A commit status posted by the AI reviewer, not a workflow |
| `ci-attest` | That the successful `ci` and `security` results of the head commit come from real GitHub Actions runs | A commit status posted by a fixed script of the reviewer's GitHub App, not a workflow |

`ci` and `security` are jobs that collect the other jobs of their workflow: they fail unless every one of them succeeded, so a failed or skipped job cannot pass the required check.

## Before the first pull request

The places to fill in are marked `product:`. `ci` and `security` fail until the first two are done.

| File | What to set |
| --- | --- |
| `scripts/ci/test.sh` | The commands that check this product. They write the test results as JUnit XML into `test-results/` (see below) |
| `scripts/ci/scan-code.sh` | `RULE_DIRS`: the Semgrep rules for the languages and frameworks |
| `.github/workflows/ci.yml` | More jobs when needed, each named in the `needs` of `ci` |
| `scripts/ci/audit-dependencies.sh` | An audit for an ecosystem other than Composer and npm; npm workspace members |
| `scripts/ci/check-image-pins.sh` | The prefix of the names of locally built images; directories that are not read |
| `scripts/ci/scan-images.sh` | `BUILDS`: every image this repository builds |
| `.github/dependabot.yml` | One entry per ecosystem the product uses |
| `.github/CODEOWNERS` | The definition files of the dependencies and images |

## What the `ci` job checks about the tests

Several test tools print "no tests" or skip tests and still exit 0, and a change that deletes tests leaves a green check. So after `scripts/ci/test.sh` the `test` job runs `scripts/ci/check-test-count.sh`, which counts the tests from the tools' own result files:

- `scripts/ci/test.sh` writes JUnit XML into `test-results/` at the root of the repository: any number of `*.xml` files, in any depth. Create the directory first (`mkdir -p test-results`): bats and Node.js do not. Keep `test-results/` out of the repository: the check fails when git tracks any file under it.
- The count is the number of `<testcase>` elements that have no `<skipped>` child: a test that failed counts as executed, a skipped one does not. The count is never read from a number kept by hand.
- **One skipped test at the head fails the check** (on a pull request and on a push). The base commit is only counted, so a skip that is there does not block the change that removes it. A test counts as skipped when its `<testcase>` has a `<skipped>` child, or when the result file says in another way that a suite was skipped (the head of the script lists every form it reads).
- It fails when `test-results/` is missing or holds no XML file, when a file is not JUnit XML or cannot be parsed (a DOCTYPE or an entity declaration is refused), and when fewer than one test was executed or one was skipped. It also fails when git tracks any file under `test-results/` (a committed result file would be counted without any test running), and when git cannot be asked (outside a repository, or without git).
- On a pull request it also fails when the head executed fewer tests than the base commit. The base count is made in the same run: the job checks the base commit out into a separate worktree, runs that commit's `scripts/ci/test.sh` there and counts what it wrote. Nothing a change edits can lower it, and no file of the repository holds a baseline to be edited. A change that removes tests on purpose is red until the tests it keeps or adds are at least as many.
- There is no base count (a notice is printed, and only the rules on the head apply: at least one test executed, none skipped) when the base commit has no `scripts/ci/test.sh`, or its run wrote no readable result. This is the first pull request of a product, where the base still holds the placeholder `test.sh`: the head must still execute at least one test, so **the first pull request carries at least one smoke test that really runs.**
- On a push to main there is no base: only the rules on the head apply.
- The cost: on a pull request the tests run twice (head, then base), so the `test` job takes about twice as long and its timeout is 40 minutes. `fetch-depth: 0` is needed so that the base commit is in the clone. The tests of the base commit run in a second checkout of the same repository, so `test.sh` must not depend on a file that is not tracked, and must work from any checkout (derive the repository root from the location of the script).
- The counts are only as honest as `scripts/ci/test.sh` and the XML it writes. The script is under `scripts/ci/`, which needs the code owner's review (see `CODEOWNERS`).

What the tools do when they run no test (measured with bats 1.13.0, pytest 9.0.2, Go 1.23.4, Node.js 24.15.0 and Python 3.14.4):

| Tool | No test at all | Only skipped tests | JUnit XML |
| --- | --- | --- | --- |
| bats | `1..0`, exit 0 | exit 0 | `--report-formatter junit --output <dir>` (the directory must exist) |
| pytest | exit 5 | exit 0 | `--junitxml=<file>` |
| Python `unittest` | exit 5 (`NO TESTS RAN`) | exit 0 | none of its own |
| `go test` | no test file: `[no test files]`, exit 0; a test file with no `Test` function: `[no tests to run]`, exit 0 | exit 0 | none of its own (use a converter such as gotestsum) |
| `node --test` | exit 0 | exit 0 | `--test-reporter=junit --test-reporter-destination=<file>` (the directory must exist) |

PHPUnit was not available to try.

## What the `ci` job checks about the contract's commands

A criterion of a contract with `verify: command` is proved by the output of a command pasted into the pull request. A pasted output can be wrong or made up, so `ci` runs the command again on the head commit and compares. Two jobs do it, and both are named in the `needs` of `ci`; neither is skipped (the `ci` job fails on a skipped job), a pull request with nothing to check passes them with a notice.

| Job | Permissions | What it does |
| --- | --- | --- |
| `contract` | `contents`, `issues` and `pull-requests`, all `read` | Runs `scripts/ci/contract-of-pr.sh`, taken from the **base** commit like the one of `verify` (a pull request cannot make it say "nothing to check"; the first pull request that adds it has none at the base, and a push has no base: both use the one in the checkout): finds the contract from the branch name `ctr-<N>-...` and the one `Closes #N` line of the description, and fails unless the contract issue is open, has the labels `contract` and `approved`, was approved last by the owner of the repository (a user, not a bot or an app), and was not edited after that approval. It runs nothing it reads |
| `verify` | `contents: read` only, and no token | Checks out the head commit of the pull request, takes `scripts/ci/rerun-verify.sh` from the **base** commit (a pull request cannot weaken its own check; the pull request that first adds the script has none at the base, and uses its own with a notice), and runs it with `--check`. It reads what the `contract` job found: `true` is rerun, `false` passes with a notice, and anything else (an empty value included) fails |

A pull request is not about a contract when its branch does not start with `ctr-`. It passes with a notice only when its author is the owner of the repository or `dependabot[bot]`; any other author fails. A push to main has no pull request and passes with a notice.

What `rerun-verify.sh --check` requires:

- Each criterion with `verify: command` has either `run:` (the commands, as written) or `rerun: false` with a `rerun_reason:` (it cannot be run here, for example it reads the CI run itself or needs a network; nothing is run for it and the reviewer reads what was pasted). A criterion with both, with neither, or with `rerun: true` makes the contract unreadable, and the job fails.
- Each `run:` criterion has exactly one block in the description, made by the script and pasted as it is. Do not write or edit it by hand:

  ````markdown
  ```verify-output C1 head=<40 hex> base=<40 hex> exit=0
  <the output>
  ```
  ````

  `head=` is the head commit of the pull request and `base=` the merge base with the base branch. A block for another head, a missing block, a second block, a block of an unknown criterion or of a `rerun: false` criterion all fail.
- Make the blocks with `bash scripts/ci/rerun-verify.sh --emit --contract <file with the contract> --base-ref <commit of the base branch>` on the commit that will be the head, put them into the description, and only then push: the run reads the description as it is when it starts. Editing only the blocks of a description after the run does not run the check again.
- The command is run with `bash --noprofile --norc` at the root of the checkout, with standard input `/dev/null` and an empty environment that holds only `PATH`, a scratch `HOME` and `TMPDIR`, `LANG` and `LC_ALL` (`C.UTF-8`), `TZ=UTC`, `NO_COLOR=1`, `TERM=dumb`, `GIT_CONFIG_NOSYSTEM=1`, `BASE` and `HEAD`. `BASE` is the merge base of the base commit and the head, so `git diff "$BASE...$HEAD"` gives the same on every machine. The token and other secrets are not passed.
- The exit code must be equal, and the output (standard output and error together) must be equal **in full**, after the same normalization of both sides: UTF-8 with CR and CRLF made LF; terminal control sequences removed; the root of the checkout written `<ROOT>` and the scratch directory `<TMP>`; the criterion's `mask:` patterns applied to each line (what they match becomes `<MASK>`); trailing white space and trailing empty lines removed. The check does not pick the lines that matter, because whoever picks could leave a false line outside. Text that changes from run to run (a time, a duration) is hidden only by a `mask:` of the contract, which the owner approves with the contract. A pattern that matches the empty string, any text, or a whole word of letters (`\S+`, `[a-z]+`) is refused.
- A normalized output of more than 200 lines or 16 KiB fails: write the `run:` so that it prints the lines that matter. Each criterion has `timeout_minutes` (1 to 30, default 10) and the limits of all criteria together must not exceed 50 minutes; a run that exceeds its time fails.
- On a mismatch it prints the first line that differs, with both versions (200 characters each). Run the same script by hand to see the whole output.
- The contract and the description are handed from `contract` to `verify` as one output of at most about 100 KB; a longer pair fails in `contract` with that reason.
- `python3` with PyYAML must be on the runner: the script fails when it is not (the safe direction).
- The network is not closed on a runner. A command whose output depends on one (an advisory database, a registry that changes) is a `rerun: false` criterion. A criterion that cannot be rerun is not hidden: the AI review reads what was pasted for it.

The `verify` job does not stop a pull request from changing `.github/workflows/` or `scripts/ci/`: both need the code owner's approval (see `CODEOWNERS`), as for the other checks.

## What the `security` jobs check

| Job | Script | Fails when |
| --- | --- | --- |
| `secrets` | `scan-secrets.sh` | gitleaks finds a secret in the history |
| `code` | `scan-code.sh` | Semgrep CE reports a finding that no exception and no known debt covers: on a pull request or a push the findings the change adds, on the daily run and on a run by hand every finding of the whole tree. The scan reads every tracked file of a language of the rules, tests included (Semgrep's own list of ignored paths is off, and so is its size limit) |
| `code` | `check-code-exceptions.sh` (run by `scan-code.sh`), the known debt | `.github/code-scan-debt.json` is missing, unreadable or malformed; a debt carries a key other than `rule`, `path` and `code` (a debt has no reason); the debts are more or fewer than the `limit`; the bundle is more than 90 days old (an empty bundle does not expire); in a whole-tree run a debt covers no finding; the same finding is in the exceptions and in the debt; and, in a run on a pull request or a push, the limit is higher than at the base commit, the debt lists a finding that the base commit's did not, or the `timestamp` was renewed without lowering the limit |
| `code` | `check-code-exceptions.sh` (run by `scan-code.sh`) | The exceptions file is missing, unreadable or malformed; an exception has a status other than `not_affected`, a justification outside the three of OpenVEX that mean something for code, no `impact_statement`, no readable `timestamp`, a `timestamp` in the future or more than 90 days old; in a whole-tree run an exception covers no finding; a `.semgrepignore`, a submodule or a tracked file of a kind the scan does not read (`UNREAD_CODE` in the script) exists; a scanned file has an inline Semgrep suppression comment (either of its spellings, in any case); Semgrep skipped a file; or a file cannot be parsed (a finding of the rule `semgrep.syntax-error` or `semgrep.partial-parsing`, which an exception can cover) |
| `dependencies` | `audit-dependencies.sh` | A manifest has no tracked lock file, belongs to an ecosystem without an audit, `composer audit` reports an advisory or `npm audit` one of severity high or critical |
| `images` | `check-image-pins.sh` | An image taken from a registry has no digest |
| `images` | `scan-images.sh` | Grype finds a vulnerability of severity Critical with a published fix that no `not_affected` statement covers; a Dockerfile is not in `BUILDS` |
| `images` | `check-image-exceptions.sh` (run by `scan-images.sh`) | The OpenVEX document is missing, unreadable or not OpenVEX; a statement has a status other than `not_affected`, a justification outside the five of OpenVEX, no `impact_statement`, no readable `timestamp`, a `timestamp` in the future or more than 90 days old, a product that is not `pkg:oci/<name>@sha256:<digest>`, `subcomponents` or `aliases`; or a Grype or Syft configuration file exists |
| `workflows` | `lint-workflows.sh` | actionlint or zizmor reports a finding |

The language of a product is not chosen by the template: `dependencies` and `images` look at the tracked files, and a repository without a manifest or an image passes them.

## Exceptions

- Image scan: `.github/image-scan.openvex.json`, an [OpenVEX](https://openvex.dev) document. It records why a vulnerability does not affect the image; it is not a list of risks to put up with. It needs the code owner's approval. A statement has:
  - `vulnerability.name`: the id as the scan prints it.
  - `products`: at least one entry, each only an `@id` of the form `pkg:oci/<name>@sha256:<64 hex digits>`, optionally with `?repository_url=<registry>/<path>` (for example `pkg:oci/nginx@sha256:8eb0…?repository_url=docker.io/library/nginx`). The digest is the one the image is pinned to in the Dockerfile or compose file, so a statement covers that image and no other: Grype does not silence another digest or another image by it, and the scan counts a finding as excepted only when the digest of the scanned image is the one the statement names. Not accepted: a purl without a digest (Grype would silence every image of that name), a tag, a plain reference, a digest alone or a manifest digest (none of them matches the scanned image), and any key of a product besides `@id` (Grype reads `identifiers` and `hashes` as well).
  - An image the repository builds (`BUILDS`) has a new digest on every build, so no statement can name it and its findings cannot be excepted: fix them. With no `--image`, a statement that names the digest of no scanned image fails the scan (for example after the image was updated): change the digest or remove the statement.
  - `subcomponents` and `aliases` are not accepted. Grype does not read `subcomponents`, so a statement covers every package of the image for that vulnerability: name the package and the reason in `impact_statement`. `aliases` would make Grype silence other vulnerabilities as well: write one statement for each id.
  - `status`: `not_affected` only. `affected`, `under_investigation` and `fixed` fail the check.
  - `justification`: one of `component_not_present`, `vulnerable_code_not_present`, `vulnerable_code_not_in_execute_path`, `vulnerable_code_cannot_be_controlled_by_adversary`, `inline_mitigations_already_exist`.
  - `impact_statement`: why, in words a reviewer can check.
  - `timestamp`: when the statement was written or last checked, as a date and time with a zone (`2000-01-01T00:00:00Z`). OpenVEX has no expiry field, so the check fails 90 days after it; a statement within 14 days of that is a warning. To keep a statement, check it again and write a new `timestamp`.
  A statement that matches no finding is reported as a warning: remove it.
- Code scan: `.github/code-scan-exceptions.json`. It records why the code that a rule flags is safe; it is not a list of risks to put up with. It needs the code owner's approval. It is not OpenVEX (a finding is a rule on a line of this repository, not a vulnerability of a package), but an entry has the same discipline. An entry covers one finding and has exactly these keys:
  - `rule`: the id as the scan prints it (`rules.` and the path of the rule).
  - `path`: the tracked file, written from the root, with no wildcard.
  - `code`: the text of the flagged lines, each line trimmed and white space made one space. The check prints it for a finding that has no exception: copy it from there.
  - `status`: `not_affected` only. `justification`: one of `vulnerable_code_not_in_execute_path`, `vulnerable_code_cannot_be_controlled_by_adversary` and `inline_mitigations_already_exist` (the two OpenVEX words that say a component or code is absent do not fit a finding on a tracked line). `impact_statement`: why, in words a reviewer can check.
  - `timestamp`: when the entry was written or last checked, as a date and time with a zone. The check fails 90 days after it; within 14 days of that it is a warning. To keep an entry, check it again and write a new `timestamp`.
  An entry covers neither a whole file nor a whole rule, and a change of the flagged text ends it: the finding is new, and a new entry is a new review. An entry that covers no finding fails the daily run: remove it. Nothing in the repository narrows the scan: an inline Semgrep suppression comment is ignored and fails the check, a `.semgrepignore` or a submodule fails the check, and a file that Semgrep cannot parse is a finding (`semgrep.syntax-error`, `semgrep.partial-parsing`; the entry's `code` is the line the parser stopped at). Tests are read like any other code: a flagged line in a test needs an entry too.
- Known debt of the code scan: `.github/code-scan-debt.json`. It holds the findings that have no reason to be written, and so are not exceptions: an exception says why code is safe, a debt says only that nobody has fixed it yet. The two live in two files and are never mixed (the same finding in both fails). The file is one bundle: `version` 1, `limit`, `timestamp` and `debts`, a list of `{ "rule", "path", "code" }` (the same three as an exception, `code` in the same normal form; no reason, no `status`, no wildcard, no line number). The rules are these:
  - The `limit` is always the number of debts. More debts than the limit fails (a new finding is not added to the debt: fix it, or write an exception that has a real reason); fewer fails too (lower the limit, so that a debt that was paid cannot be used again).
  - A debt covers one finding of that rule on that text in that file. A new place of the same rule, or a second copy of the same text, is a new finding: it is not counted as debt and it fails. A debt that covers no finding in a whole-tree run fails: the code was fixed, so remove the debt and lower the limit.
  - The bundle lives 90 days from its `timestamp`, as an exception does. Fourteen days before the end (from about day 76) the run warns: that is the time to read the whole bundle again. An empty bundle (`limit` 0) does not expire.
  - A run on a pull request or a push reports only what the change adds, so every finding in it is new: the debt covers none of them, and an exception covers one only when the entry is one that the base commit did not have (a second entry for the same rule, file and text counts as new when the base commit had one). So a new copy of a line that is already excepted or in the debt fails until it has an exception of its own, and the old entry does not stretch over it. The daily run reads the whole tree, where each entry covers one finding.
  - On a pull request or a push the debt is compared with the one at the base commit: the limit must not be higher, no debt may be new, and the `timestamp` may be renewed only in a change that lowers the limit. So the debt only goes down, and only a change that pays some of it buys time. A bundle that the base commit does not have is new and is not compared; it is written once, when the scan is first brought to a product, and the owner reads it then.
  - The debt is there to be paid. When a debt is first written, open one contract that pays it down (the findings it names, or a part of them), and open another at each warning until the limit is 0. A contract that pays a debt removes it from the file and lowers the limit in the same change.
  Say how much the documents silence in the description of the change that first brings the scan to a product: `bash scripts/ci/check-code-exceptions.sh` ends with one line that reads like `silenced: excepted with a reason N (inline_mitigations_already_exist a, vulnerable_code_not_in_execute_path b); known debt M (limit M, until 2000-01-01)`, and a run with `--results` says how many findings each document settled. Paste the line.
- Dependency advisories: none. Update the package.
- The code scan on a pull request reads the findings the change adds; the daily run and a run by hand (Actions, Run workflow) read the whole tree, so old code is judged too. A failed daily run is not a check of any pull request, so it is read every morning from the Actions API (a read-only request) and a red run is reported to the owner; a product that does not have such a reader has to watch the notifications of the workflow itself.
- When the Semgrep image in `scan-code.sh` is updated, run the scan by hand before the change is merged and read two things in the output: the scan still reads `tests/` (the count of scanned files includes it), and a planted finding that must fail still fails (a finding under an inline Semgrep suppression comment, a `.semgrepignore`, a file of 1 MB or more, a file that does not parse). The scan relies on `--x-ignore-semgrepignore-files`, a flag that Semgrep marks as internal and may change in any version. One way a finding can go missing has not been checked: a file that Semgrep gives up on because of a timeout. It is not known whether the scan notices that.
- A new fixable Critical vulnerability stops every pull request until it is fixed. Update the image or the package first; add a statement only for what an update cannot remove and what really does not affect the image. After the fix is merged, bring the base branch into the open pull requests.

## Rules for changing a workflow

- `permissions: {}` at the top; each job names the least it needs, normally `contents: read`. No write permission and no secret.
- `actions/checkout` always with `persist-credentials: false`.
- No `pull_request_target` and no `workflow_run`: the code of a pull request never runs in a privileged context.
- Every action is pinned to a full commit SHA; every downloaded tool to a version and a sha256; every image to a digest.
- Keep the workflows thin: the checks live in `scripts/ci/`. Both directories need the code owner's approval.
- `permissions` are not a boundary against someone who can write a workflow; they limit mistakes and a compromised action.

## Notes

- A check can be made required in the ruleset only after it has run once.
- A new check is made required only after a test pull request with a deliberate defect has shown that it fails.
- The scheduled run happens on the default branch only, and GitHub disables it in a public repository after 60 days without activity.
- The GitHub App used by the agents has the "Workflows" permission (not "Administration"), and only the token for `git push` asks for it, so a branch that changes this directory is pushed like any other contract branch. Its pull request needs the code owner's approval to be merged. The approval keeps the change off the default branch; it does not stop a pushed workflow from running on its branch, which is one more reason to keep no repository secrets.
