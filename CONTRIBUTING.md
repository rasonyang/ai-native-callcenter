# Contributing

Build, test and API-contract instructions are in the [README](README.md#building).
The rules below cover the questions that come up in issues and pull requests
more than once.

## Pull requests

A pull request is reviewed by a person, one at a time, and most changes to call
behaviour are accepted only after a real call. These rules keep that workable.
They apply the same way to a pull request written by a coding agent: the
account that opens it answers for every line and every claim in it.

- **At most three open pull requests per contributor.** Open the next one when
  one of yours has merged or closed. Reviews come back faster on three than on
  thirty, and what the first review asks for usually applies to the rest.
- **One issue per pull request, and nothing else in it.** No second issue
  because it touches the same file, no commits of another open pull request
  underneath, no reformatting of a file the change does not need. If two issues
  cannot be fixed apart, say why in the description.
- **An undecided issue is not ready for code.** When an issue lists options,
  or says "decide", "not decided", "measure first" or "design first", the next
  step is a comment on the issue: the measurement it
  asks for, or the option you propose and why. Wait for the maintainer's choice
  there. A pull request that picks the option itself is closed unread, however
  good the code is. The same holds for a step the issue puts before the code,
  such as posting numbers or a design note.
- **A pull request closes its issue.** Write `Closes #123` in the description,
  so the issue closes when the pull request merges. The issue's acceptance is
  therefore the pull request's: the description shows each check the issue
  lists as met, or names it under what was not verified. A check only the
  maintainer can make, such as a live call or a run on a real deployment, is
  made before the merge. If part of the issue cannot be done in this pull
  request, say which part and why under its own heading. The maintainer moves
  it to a new issue; the old one still closes at the merge and does not stay
  open for what is left.
- **"Verified" means a command and its output.** Every claim that something was
  run names the exact command and pastes the relevant output, or links the CI
  job that shows it: `go test -race ./internal/x/` with its `ok` line, `make
  test-stress PKG=… RUN=…` with its summary, `make api-check`, the failing run
  on `main` that the new test turns green. A test that also passes with the fix
  removed proves nothing; say how you checked that it fails without the change.
  Database tests skip unless `AICC_TEST_DATABASE_URL` is set, so "tests pass"
  from a run without it is not a claim about the store.
- **Say what was not verified.** If the issue asks for a live call, a run on the
  development stack, a browser check or a fresh-VM install and you could not do
  it, write that under its own heading. A pull request that states its gaps is
  reviewed sooner than one that reads as complete and is not.

## Changelog entries

A pull request that changes behaviour adds its entry as one file in
`changelog.d/`, named `<issue>.<section>.md` (the pull request number when
there is no issue; the sections are `security`, `upgrade`, `breaking`, `added`,
`changed`, `fixed`, `removed` and `ci`; `changelog.d/README.md` has the
details), and never edits `CHANGELOG.md`.
Different pull requests add different files, so they do not conflict.
`make changelog-preview` prints what is pending and `make changelog-check`
validates the files; `make lint` and the `changelog` workflow run the check.

The release step is part of the `release: prepare vX.Y.Z` commit: run
`scripts/changelog.sh release vX.Y.Z`. It writes `## vX.Y.Z - <date>` above the
previous release in `CHANGELOG.md` (the date defaults to today, UTC; pass one
as a second argument to change it) and deletes the fragments. It refuses when
there are no fragments, when the section already exists, or when the check
fails. `scripts/release-notes.sh` reads the section from `CHANGELOG.md` as
before.

## Releases

A release is two Docker Hub images under one tag, `rasonyang/ai-native-callcenter`
and `rasonyang/freeswitch-aicc`, built by `.github/workflows/release.yml`, plus
three assets on the GitHub release of the same tag, built by
`scripts/release-bundle.sh`: `install.sh`, `aicc-deploy-<tag>.tar.gz` and
`checksums.txt`. A full release (no hyphen in the tag) also deploys the API
reference to this repository's GitHub Pages site,
`https://rasonyang.dev/ai-native-callcenter/api/`, built by
`scripts/api-docs.sh` (`make api-docs` renders it from the working tree):
Scalar's read-only page and `docs/openapi.json` byte for byte. Each full
release replaces the whole site, so it holds the latest one's contract only,
with no per-tag archive; a pre-release leaves it as it was. Nothing else is
published.

## Migrations

A migration is not reviewed until it has run. The store tests apply every
migration from zero, roll them all back, re-apply them, and migrate databases
that already hold rows. Database tests (store, seed, httpapi) skip unless
`AICC_TEST_DATABASE_URL` is set; CI sets it. Against the development database
(`make dev-up`):

```sh
AICC_TEST_DATABASE_URL='postgres://aicc:aicc@127.0.0.1:5432/aicc?sslmode=disable' go test -race ./internal/store/
```

- A migration that narrows a CHECK must rewrite existing rows before
  installing the constraint, or PostgreSQL rejects it ("is violated by some
  row") on every deployment with history.
- A migration that changes an enum's allowed values gets a fixture test in
  `internal/store/migrate_test.go` or a sibling `migrate_*_test.go`: migrate
  to the previous version, insert old-shape rows, migrate up, assert.
- After editing `internal/store/sql/*.sql` or a migration, run `sqlc generate`
  at the version pinned as `SQLC_VERSION` in the `Makefile`; `make sqlc-check`
  is the CI gate (regenerate, then an empty git diff).

## Instructions for coding agents

A rule that every coding agent follows goes in `AGENTS.md` (`web/AGENTS.md` for
the design system). `CLAUDE.md` and `web/CLAUDE.md` are an `@AGENTS.md` import,
followed by a section of their own only when a setting applies to Claude Code
alone. No other per-tool instruction file is added to the tree; an agent that
does not read `AGENTS.md` is pointed at it by its user.

`AGENTS.md` stays under 24 KB, because some agents read no more of it. It holds
the rule and names the design document that holds the detail; the detail is
written there, not here.

Claude Code started in the repository root loads the import without asking.
Started in a subdirectory (`cd web && claude`) it asks once per checkout whether
to allow external imports, because the root `AGENTS.md` is then outside its
working directory: answer yes. A no is remembered, and every later session
started below the root runs without the root rules.

## Integrations live outside the tree

This repository is a call center: telephony, queues, the AI leg, the product
API. It is not a home for connectors to other products, and it will not merge a
pull request that adds one — no vendor-named adapter, client, interface, stub,
MCP client or new dependency for a third-party service, however optional the
flag that guards it. That rule is written down in
[`docs/provider-extension.md`](docs/provider-extension.md) for voice engines and
in [`docs/phase1-decisions.md`](docs/phase1-decisions.md) (A6) for everything
cascade-shaped, and it applies the same way to memory stores, CRMs, ticketing
systems and analytics products.

The reason is not a lack of interest. Business-system integration here is
configuration, not code, and the extension points for it already exist:

- **A flow declares HTTP tools** that call the operator's own backend at
  `AICC_BOT_BACKEND_BASE`. The request body can carry the caller number via
  `{slots.caller}`, and a tool's result can be quoted in later phase
  instructions via `{slots.<tool>.<field>}`. The `bill_lookup` tool in
  [`internal/seed/flows/early_collections.json`](internal/seed/flows/early_collections.json)
  is the "look the caller up right after the call starts" pattern; the tool
  shape is documented in [`internal/flow/spec.go`](internal/flow/spec.go).
- **Everything the call center knows is on the REST API** behind an API key:
  call state, user data, CDRs, transcripts, handoff. The contract is
  [`docs/openapi.json`](docs/openapi.json). An external service reads what it
  needs and keeps its own records on its own side.

So an integration with product X is a service you host, sitting behind that
backend URL, plus a flow that names it as a tool. Consent, retention, export and
deletion stay entirely in your product; this repository stays authoritative for
telephony only. If you build one and want people to find it, a link from your
own documentation is the right place for it.

If the tool contract cannot express something your integration needs, open an
issue describing the missing capability in vendor-neutral terms. A generic
gap in the flow DSL or the API is in scope; a hook for one product is not.

## Tests with goroutines, fakes, sockets or timers

A test that waits for another goroutine (a fake server's read loop, a reader
on a socket, a timer) can pass every time on a fast machine and still fail in
CI. The fast machine finishes the racing goroutine before the assertion, so
running the test again and again never opens the window; a 4-vCPU CI runner
busy with the whole suite does. #185, #191, #253, #254 and #256 were all found
that way, and each was a real timing assumption in the test or its harness,
not CI being slow. The fix belongs in the test, never in CI's load or timeouts.

So a pull request that adds or changes such a test runs two checks on the
packages it touches, and its description says so and names the hand-offs the
second check covered:

1. **Stress the packages the way CI loads them.**

   ```sh
   make test-stress PKG=./internal/calleesim RUN=TestCodecIsNegotiatedPerOffer
   ```

   This runs `go test -race -count=20 -cpu 1,2,8` on `PKG` while a looping
   `go test -race ./...` and one busy loop per CPU share a few CPUs with it:
   four pinned with `taskset` on Linux, the efficiency cores on Apple silicon.
   Load alone is not enough on a machine with many cores; the CPUs have to be
   few and busy, as on the runner. `PKG` is required and may name several
   packages, but never `./...`; `RUN`, `COUNT`, `CPU` and `CORES` are optional
   (see `scripts/test-stress.sh`). A pass is evidence, not proof: run it more
   than once, or raise `COUNT` for a fast test.

2. **Inject a sleep at each hand-off.** Find every point where the test
   relies on one goroutine having done something before another looks: a
   frame recorded, a reply written, a socket closed. Add a temporary
   `time.Sleep` of tens of milliseconds there, and confirm the test fails. Fix
   the test or the harness, confirm it passes with the sleep still in place,
   then remove the sleep.

## The web lockfile belongs to npm 11

Node 24 and npm 11 own `web/package-lock.json`. CI (the `web`, `contract` and
`layout` jobs) and the image's `web` stage install with them. `devEngines` in
`web/package.json` makes any other npm major stop with `EBADDEVENGINES`, so a
lock is never written or installed by the wrong one.

The reason is that npm 10 and npm 11 disagree about optional peers, and npm 10
drops the `libc` fields npm 11 writes (#389). A lock written by npm 11 can fail
`npm ci` under npm 10, and one rewritten by npm 10 loses information. After a
web dependency change, commit the lock npm 11 wrote; do not regenerate it from
scratch.

### The lockfile resolves on registry.npmjs.org

Every `resolved` URL in `web/package-lock.json` is on
`https://registry.npmjs.org/`, because the image build and the release install
from it, and a lock that names a mirror pins every machine to that mirror
(#525). `make lint` and the `web` CI job fail otherwise.

npm writes the registry of the machine that ran the install into the entries it
adds. Behind a mirror (`registry=` in `~/.npmrc`) `npm ci` is harmless: it still
works from a lock that names npmjs.org, and fetches through your mirror. Only a
new or changed dependency records the mirror. After `npm install <package>`,
run:

```sh
make web-lock-fix
```

It rewrites the host of every `resolved` and nothing else; `integrity` does not
depend on the host. Review the diff and commit the lock.
