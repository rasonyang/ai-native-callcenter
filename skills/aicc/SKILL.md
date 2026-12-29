---
name: aicc
description: Use a running AI Native Call Center deployment — sign in, issue API keys, author and verify a call flow, publish it, place a test call, and read CDRs and the event stream — through its REST API and the aicc CLI. Use when a task touches call flows, the call platform's API, integrations, campaigns or a deployed stack.
---

# Using an AI Native Call Center deployment

One Go binary serves the REST API, the SSE event stream and the whole web
interface; PostgreSQL and FreeSWITCH run beside it in containers. **The API is
the product**: everything the interface can do is an operation of the OpenAPI
contract the deployment itself serves at `GET /api/v1/openapi.json`, and the
contract is right whenever a screen and it disagree.

This skill covers *using* a deployment. Installing one is
`docs/agent-install.md` in the source repository
(github.com/rasonyang/ai-native-callcenter). Before you upgrade one, read
"Upgrade" near the end of this file.

## Look an operation up in the contract

The contract is too large to read whole. List the operations, then print the
one you need with every schema it refers to; neither needs a credential.

Each block sets `API_BASE` itself, so it works in a fresh shell. The default
is for a local deployment. When `HTTP_BIND` or `HTTP_PORT` is set, change the
first line of each block to the base "Where things are" below gives; for
example, with `HTTP_BIND=192.0.2.11` and the default port, use
`API_BASE=http://192.0.2.11:8080/api/v1`. Without a deployment, use the latest
release's contract by changing that line to
`API_BASE=https://rasonyang.dev/ai-native-callcenter/api`.

```sh
API_BASE=http://127.0.0.1:8080/api/v1
curl -fsS "$API_BASE/openapi.json" | python3 -c '
import json, sys
for path, item in json.load(sys.stdin)["paths"].items():
    for method, op in item.items():
        if "operationId" in op:
            print(method.upper(), path, op["operationId"], "-", op.get("summary", ""))'
```

```sh
API_BASE=http://127.0.0.1:8080/api/v1
curl -fsS "$API_BASE/openapi.json" | python3 -c '
import functools, json, sys
spec, name, out = json.load(sys.stdin), sys.argv[1], {}
def follow(node):
    if isinstance(node, dict):
        ref = node.get("$ref")
        if ref and ref not in out:
            out[ref] = functools.reduce(dict.get, ref[2:].split("/"), spec)
            follow(out[ref])
        node = list(node.values())
    if isinstance(node, list):
        for child in node:
            follow(child)
for path, item in spec["paths"].items():
    for method, op in item.items():
        if "operationId" in op and op["operationId"] == name:
            out[method.upper() + " " + path] = [op, *item.get("parameters", [])]
            follow(list(out.values()))
if not out:
    sys.exit("no operation " + name + ": list the operations first")
print(json.dumps(out, indent=1, ensure_ascii=False))' createFlow
```

## Where things are

- API base: `http://<address>:<port>/api/v1`. Read `HTTP_BIND` and `HTTP_PORT`
  by name in the install directory's `.env`: `grep '^HTTP_BIND=' .env` and
  `grep '^HTTP_PORT=' .env` (default 8080). On the host itself, when
  `HTTP_BIND` is unset, empty or `0.0.0.0`, use `127.0.0.1`; when it names a
  specific address, use that address even on the host itself. Enclose an IPv6
  address in brackets in the URL. From another machine use the bound address
  if reachable, or, with the default bind, the host's LAN address
  (`FS_EXTERNAL_IP` in `.env`); on an install behind an edge SBC
  (`FS_EXTERNAL_IP=127.0.0.2`), use the edge's TLS proxy. The install directory
  is `/opt/aicc` on Linux (root-owned — every read and command goes through
  `sudo`) and `~/.aicc` on macOS. A manual install is where
  `sudo docker compose ls -a` shows its compose files. From any directory:
  `sudo docker exec aicc-aicc-1 aicc <subcommand>` (macOS: both without `sudo`).
- The `aicc` binary exists only inside the `aicc` container; the host has no
  wrapper. From the install directory: `sudo docker compose exec aicc aicc
  <subcommand>` on Linux, the same without `sudo` on macOS. Subcommands:
  `doctor`, `flowadd`, `flowsim`, `useradd`, `apikey`, `passwd`, `skill`,
  `version`, `transcribe-recordings`. `aicc help` lists them; `aicc` alone
  starts the server. A subcommand that reads a file (`flowsim`, `flowadd`)
  reads it inside the container: first `docker compose cp
  ./flow.json aicc:/tmp/flow.json` (and the scenario file), then
  pass `/tmp/flow.json`. The image has no shell or `rm`, so files copied to
  `/tmp` can stay until the container is recreated. Add `-T` to `exec` when
  the output is redirected.
- Sign-in on a demo-seeded install: `admin` with the `AICC_SEED_PASSWORD` from
  `.env`. The person reads it themselves (`sudo grep AICC_SEED_PASSWORD
  /opt/aicc/.env` on Linux, `grep AICC_SEED_PASSWORD ~/.aicc/.env` on macOS);
  when you sign in for them, load it into a variable inside the command that
  uses it and never print it. The session cookie is a credential too: keep the
  cookie jar in a file only you can read (`umask 077; jar=$(mktemp)`, made as
  yourself: curl cannot write a jar `sudo` created), and delete it when the
  task is done. The same password opens the demo agents
  (`amy`, `ben`, `wei`) and `supervisor`.
- `.env` holds the provider key and every password. Never print it whole, and do
  not run what repeats it, not even into a filter: `docker compose config`
  without `--images` or `--services` (read all files `COMPOSE_FILE` in `.env`
  names, the last one wins; the installer's have only defaults), `docker inspect`
  without a `--format` that names one field (`.Config` and `.Config.Env` print
  all), `env` or `printenv` on the host or in a container, `/etc/environment`,
  `/proc/<pid>/environ`. Masking by name is not safe: `AICC_DATABASE_URL` and
  every `*_DSN` hold a password. Read one setting by name,
  `grep '^AICC_PROVIDER=' .env`, or as the container has it:

  ```sh
  docker inspect --format '{{range .Config.Env}}{{if eq (index (split . "=") 0) "AICC_PROVIDER"}}{{.}}{{end}}{{end}}' aicc-aicc-1
  ```

  `docker compose ps -a` shows the stack's state. Never show a key, a
  `*_PASSWORD`, a `*_SECRET*`, a `*_DSN` or `AICC_DATABASE_URL`; a wrong key is
  replaced as `docs/agent-install.md` section 7 says.
- Read and change the deployment's state through the API or the `aicc` CLI:
  numbers are `GET /api/v1/dids`, flows `GET /api/v1/flows`. The database's
  tables are not an interface; do not query or write them.

## API credentials

- A session cookie (a person's browser) and `Authorization: Bearer <key>` are
  equal credentials. Authorization is scopes; each operation's `security`
  block in the contract names them, and a key missing one gets
  `403 INSUFFICIENT_SCOPE`.
- For an API-only or `--no-demo` deployment (no account, no cookie): issue the
  first key from the host with `aicc apikey create -name <name> -scopes <s1,s2,...>`
  (for example `keys:manage,config:read,config:write`; `-scopes` is required
  with no default, and an existing enabled key of the same name is refused).
  `-out <file>` would write the secret inside the `aicc` container, so pipe
  `-json` with `-T` into `python3`: the secret lands in a new mode-0600 host
  file and never appears in output or a transcript:

  ```sh
  (cd /opt/aicc && sudo docker compose exec -T aicc aicc apikey create -name bootstrap -scopes keys:manage,config:read,config:write -json) | python3 -c 'import json,os,sys; s=json.load(sys.stdin)["secret"]; fd=os.open(sys.argv[1],os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600); os.write(fd,s.encode()); os.close(fd)' "$HOME/.aicc-bootstrap.key"
  # macOS: cd ~/.aicc, no sudo
  ```

  A bootstrap key holding `keys:manage` can issue narrower keys with
  `POST /api/v1/api-keys` and then be revoked with
  `POST /api/v1/api-keys/{keyId}/revoke`.
- With a person's account, sign in with `POST /api/v1/auth/login` (the cookie
  `aicc_session`; every mutating request on a cookie also needs a non-empty
  `X-AICC-Csrf` header, which a key request must not send), then issue a key with
  `POST /api/v1/api-keys` (needs `keys:manage`), body
  `{"name": "…", "scopes": ["…"]}`; the `secret` in the answer is returned once
  and cannot be read back. Store it; never print it again, and never put a key in
  a place a transcript or log keeps.
- `x-body-scopes` in the contract adds a scope when a request body names a
  value — `POST /calls` with `kind: AI_OUTBOUND` needs `calls:create:ai` on
  top of `calls:create`.
- To act for one agent, add `X-AICC-Agent-ID: <agentId>` on a key request
  (refused on a session: a signed-in account acts as itself).

## Author, verify and publish a flow

- The content is the person's: ask for the business facts a flow speaks
  (names, opening hours, prices, policies, who takes a transfer) before
  writing them, and never fill a gap with an invented placeholder or an
  example value. If your tool cannot put a question to the person (a question
  prompt that is cancelled, a non-interactive run that tells you to assume),
  ask in your reply and stop there: a flow is not written, simulated or
  published with facts the person has not given. Facts that
  do not change during a call go into the phase instructions. A tool is for
  data that does, served by a business API the deployment already reaches
  (`AICC_BOT_BACKEND_BASE`, or a tool's `http.baseUrl`); do not stand one up
  on the host to give a flow something to call.
- The DSL is `docs/flow-authoring.md` in the source repository; working
  bilingual flows are `internal/seed/flows/` with their scenarios in
  `internal/seed/scenarios/`, and the annotated reference flow is
  `docs/examples/flows/knowledge_support.json`. None of these files is on the
  host or in the image: fetch the one you need, at the tag `aicc version`
  prints. Without a deployment, or when it prints no release tag, use the
  latest release. The guide is too large to read whole. Fetch it once:

  ```sh
  R=https://api.github.com/repos/rasonyang/ai-native-callcenter
  TAG=v0.0.0   # what aicc version prints, or the latest release:
  # TAG=$(curl -fsS $R/releases/latest | python3 -c 'import json,sys; print(json.load(sys.stdin)["tag_name"])')
  curl -fsSL -H 'Accept: application/vnd.github.raw+json' -o /tmp/flow-authoring.md "$R/contents/docs/flow-authoring.md?ref=$TAG"
  printf '%s\n' 'for n; do awk -v n="$n" "/^##+ /{p=(\$2==n||\$2==n\".\")} p" /tmp/flow-authoring.md; done' > /tmp/sec
  ```

  Then print the sections the task needs, one line below per call (more is cut
  off by a tool's output limit), and do not open the file itself:

  ```sh
  sh /tmp/sec 1 2 2.1 2.2 2.3 2.5 2.7   # any flow: its parts
  sh /tmp/sec 5.3 8 9          # any flow: how a call ends, flowsim, the checklist
  sh /tmp/sec 2.4 2.6 4.1      # it calls a business API
  sh /tmp/sec 2.4.1            # ... on another backend, or with a credential
  sh /tmp/sec 4.2 4.3          # ... for a knowledge base, or a slow operation
  sh /tmp/sec 2.8              # it records what the caller says
  sh /tmp/sec 5.2 5.4          # a line said word for word, its own silence limit
  sh /tmp/sec 2.7.1 4.6        # it calls customers (a campaign)
  ```

  `grep '^##' /tmp/flow-authoring.md` lists the rest. Unknown fields are load
  errors, so write only the fields the guide declares.
- Verify before publishing:
  `aicc flowsim -flow flow.json -scenario scenarios.json` replays scripted
  scenarios on the real engine and runtime, with the flow's HTTP tools served
  by an in-process mock backend — no database, switch or model; `-v` prints
  every step. `aicc flowsim -tier 2` puts models in the loop and spends money
  — see "Needs a person" below.
- **The tested file is the result; publish it only when the person asked for
  that.** "Create", "add", "change" and "test", also of a bot on a live number,
  ask for no publish and no draft: `flowsim` reads the file.
- **A reply that reports a passed test of a flow you did not publish ends by
  asking whether to publish it**, also when the person only handed you a file.
  Before the question, say that the flow is not live and what a publish would
  do. If its `id` is the `slug` of a flow on the deployment, name that flow,
  which a publish replaces, and every number that answers with it: filter all of
  `GET /api/v1/dids` by its `flowId`, do not pick them by eye. If that flow has
  `hasUnpublishedChanges` that you did not store in this conversation, its draft
  is somebody's unfinished work, kept in no revision: say what it holds, and
  that a publish discards it or, if your file contains it, puts it live too.
  Publish on a yes to that. After a failed test, report the failure and offer no
  publish.
- A request to publish covers what it names: if it would also replace a live
  flow, touch such a draft or move a number off the flow that answers it now,
  say so and ask first. A cancelled question or a run without a person is a no.
- Store a draft without publishing only when the person says to keep the flow on
  the deployment without going live: `POST /api/v1/flows` (`{slug, name, spec}`),
  or `PUT /api/v1/flows/{flowId}` for one that exists. If its draft is such
  unfinished work, say what it holds and ask before any `PUT`, also when yours
  would keep that edit.
- `aicc flowadd -file flow.json` always publishes, and an `id` already in use
  replaces that flow and its draft; `-did <number>` points a number at it (one
  it creates is inbound only, and `en` without `-language`). Through the API,
  store the tested spec with that `POST` or `PUT` first: `POST
  /api/v1/flows/{flowId}/publish` puts the stored draft live. Calls already
  running keep the revision they started on.
- A number's `language` sets the call's language (greeting and prompt); the
  flow's `global.voice` sets the bot's voice. A call's language never selects
  a provider.

## Place a test call

- The normal path is a phone call: sign in as an agent (the browser phone is
  the web-sip-phone Chrome extension, with the host's address in its Allow
  Sites), then dial `95001` (English) or `95002` (Chinese). Asking the bot for
  a person exercises the transfer into a queue. The demo's simulated customer
  numbers answer too.
- Through the API: `POST /api/v1/calls` (createCall). `kind: AI_OUTBOUND`
  starts the bot on whoever answers, with `did` set to the DID's number (not
  its id) whose flow and caller id the call uses — it needs an outbound endpoint
  (`AICC_OUTBOUND_ENDPOINT`, which a default install does not have),
  `allowOutbound` on the DID and the `calls:create:ai` scope.
  `kind: AGENT_OUTBOUND` (the default) is click-to-dial: the named extension's
  phone rings first. Mint a UUIDv7 `callId` so a retry answers `isDuplicate`
  instead of dialling twice.
- From the switch, with no browser — on the install directory:

  ```sh
  fs() { sudo docker compose exec -T freeswitch sh -c "fs_cli -H 127.0.0.1 -P 18021 -p \"\$FS_ESL_PASSWORD\" -x \"$1\""; }   # macOS: without sudo
  fs 'originate {origination_caller_id_number=1001,aicc_extension=1001}loopback/95001/aicc &playback(silence_stream://20000)'
  ```

## Read what happened

- Live: `GET /api/v1/events` is the one ordered SSE stream (`SseEvent`
  envelope; `Last-Event-ID` resumes, `SYSTEM_RESET` means refetch state over
  REST). Leg events are `PARTY_*`, call-scoped ones `CALL_*`; a leg event goes
  only to the agent whose leg it is, so a key (it needs `calls:read:own`) sees only
  broadcast events unless it holds `calls:read:all` or carries
  `X-AICC-Agent-ID`. With `calls:read:queue` and that header it sees what that
  agent supervises: the calls and agents of the queues the agent staffs. Reference:
  `docs/events.md`.
- Afterwards: `GET /api/v1/cdrs` and `/cdrs/{callId}` — one CDR per
  conversation, bot phase and human phase together. The transcript is
  `/calls/{callId}/transcript`; recordings are listed by
  `/calls/{callId}/recordings` and fetched from `/recordings/{recordingId}/audio`.
  A CDR's `recordingState` says whether to wait for one: read again while it is
  `PENDING`.
- Health: `aicc doctor` — each check prints PASS/WARN/FAIL/SKIP, a FAIL or WARN with a `fix:` line.
  Logs: `docker compose logs aicc freeswitch` from the install directory
  (with `sudo` on Linux).

## Upgrade

1. **Find the procedure.** An install directory with a file `VERSION` is the
   installer's: `docs/agent-install.md` section 7. A git checkout is a manual
   install: `deploy/README.md`, "Upgrading", never the installer.
2. **Read it at the release you install**, with the upgrade notes of every
   release after the running one (a bare heading: none):

   ```sh
   TAG=v0.0.0   # to install
   FROM=v0.0.0  # running: aicc version; if "local", git describe --tags --abbrev=0
   DOC=docs/agent-install.md  # or deploy/README.md
   for f in CHANGELOG.md $DOC; do
     curl -fsSL -H 'Accept: application/vnd.github.raw+json' "https://api.github.com/repos/rasonyang/ai-native-callcenter/contents/$f?ref=$TAG" |
       awk -v f=$FROM '/^## /{x=x||$2==f; p=/^## (v|.*Upgrad)/} /^### /{p=/Upgrade notes/} p&&!x'
   done
   ```
3. **Ask once, before anything stops.** The question itself says from which
   release to which; what the notes of each release, by name, change here; how
   many calls are up (`fs 'show channels count'` counts legs, several to a call)
   and that they end: application and switch move together. "Upgrade it" is no
   yes to that. Do not ask if the person said that calls may be cut and no note
   needs a decision or preparation here. A cancelled question or a run without
   a person is a no.
4. Back up the database first: migrations are forward-only.
5. Then run `aicc doctor` and write this skill again from the new `aicc skill`.

## Needs a person — stop and ask

- Every bot call, and `aicc flowsim -tier 2` (which needs `AICC_LIVE_FLOWSIM=1`
  and `ALIYUN_API_KEY` in the environment and never runs without them), spends
  the provider's quota. "Try it" means `aicc flowsim` first, which is free;
  before the first live call say what you will dial and how many calls, and
  ask. Ask again before repeated, load or soak calls.
- The host and the running stack are not a workbench. Do not install packages,
  leave a process or service running, load a switch module, copy files into a
  container (other than the inputs `flowsim` and `flowadd` read from `/tmp`) or
  restart anything without asking: say what you would change and why, and let
  the person decide.
- A real outbound call rings a real telephone. Test calls go to `95001`/`95002`,
  an agent's softphone or the demo's seeded customer numbers; ask before
  dialling anything else, and never point a campaign at numbers the person has
  not named test numbers.
- Never change `.env`, secrets, the host's network or firewall, or another
  service's ports on your own — state what is needed and let the person
  decide.
- A number is part of the person's plan: which flow or queue answers it,
  whether it may call out, and which number is the default caller id. Set
  what the request names and ask about the rest; do not copy one number's
  settings to another or move the default on your own.
- A publish needs a yes: see "Author, verify and publish a flow".

## When AICC itself is at fault

When a documented fix was tried once and failed, or the deployment contradicts
its contract or its documents (a 500 to a valid request, a value the contract
forbids accepted), take steps 1 to 3 below in the same reply, without asking
first. A wrong key, a busy port, a missing setting or a mistake in a flow is no
defect: give the documented fix, offer no report.

**A security problem** (for example, someone can read or do what their scopes
should not allow) **never goes into a public issue**, nor a draft of one: give
the person the private form and stop there,
https://github.com/rasonyang/ai-native-callcenter/security/advisories/new

1. **Search** the existing issues, a few words at a time: the operation and the
   error code, never anything step 2 leaves out. On a match, name it and draft
   a comment there with what this case adds, not a new issue.

   ```sh
   curl -fsS "https://api.github.com/search/issues?q=repo:rasonyang/ai-native-callcenter+is:issue+create+queue" |
     python3 -c 'import json,sys; [print(i["number"], i["state"], i["title"]) for i in json.load(sys.stdin)["items"]]'
   ```
2. **Draft** it in English: a title, `aicc version`, the host's OS and
   architecture, the steps, what was expected, what happened (no guess at the
   cause) and the `aicc doctor -json` results that matter. Never put in a key,
   a password, a cookie, a telephone number, a transcript, a person's name, or
   an address or domain of the host. Errors, logs and `doctor` carry them:
   write `<address>`, `<domain>`, `<phone>`, `<name>` or `<key>` instead.
3. **Show the whole text** in your reply, title included, ask whether to submit
   it, and end your turn. Only a yes to the text shown counts: not a "report
   it" said before, a cancelled question or a run without a person; then the
   draft stays in your reply and you stop. A changed text is shown again.
4. **Submit** exactly that text, once, if `gh auth status` says `gh` is signed
   in: `gh issue create -R rasonyang/ai-native-callcenter --title … --body-file …`,
   or `gh issue comment <number>` with the same `-R`. Otherwise give the person
   the text and https://github.com/rasonyang/ai-native-callcenter/issues/new
   (or the matching issue's link). Never install `gh` or sign in to anything
   for this.
