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
(github.com/rasonyang/ai-native-callcenter).

## Where things are

- API base: on the host itself `http://127.0.0.1:8080/api/v1` (the port is
  `HTTP_PORT` in the install directory's `.env`, default 8080). From another
  machine it is the host's LAN address (`FS_EXTERNAL_IP` in `.env`), or, on an
  install behind an edge SBC (`FS_EXTERNAL_IP=127.0.0.2`), the edge's TLS
  proxy. The install directory is `/opt/aicc` on Linux (root-owned — every
  read and command goes through `sudo`) and `~/.aicc` on macOS.
- The `aicc` binary exists only inside the `aicc` container; the host has no
  wrapper. From the install directory: `sudo docker compose exec aicc aicc
  <subcommand>` on Linux, the same without `sudo` on macOS. Subcommands:
  `doctor`, `flowadd`, `flowsim`, `useradd`, `apikey`, `passwd`, `skill`,
  `version`, `transcribe-recordings`. `aicc` with no subcommand starts the
  server; for the list of subcommands run `aicc help`. A subcommand that reads
  a file (`flowsim`, `flowadd`) reads it inside the container: first `docker
  compose cp ./flow.json aicc:/tmp/flow.json` (and the scenario file), then
  pass `/tmp/flow.json`. Add `-T` to `exec` when the output is redirected.
- Sign-in on a demo-seeded install: `admin` with the `AICC_SEED_PASSWORD` from
  `.env`. The person reads it themselves (`sudo grep AICC_SEED_PASSWORD
  /opt/aicc/.env` on Linux, `grep AICC_SEED_PASSWORD ~/.aicc/.env` on macOS);
  when you sign in for them, load it into a variable inside the command that
  uses it and never print it. The session cookie is a credential too: keep the
  cookie jar in a file only you can read (`umask 077; jar=$(mktemp)`, made as
  yourself: curl cannot write a jar `sudo` created), and delete it when the
  task is done. The same password opens the demo agents
  (`amy`, `ben`, `wei`) and `supervisor`.
- `.env` holds the provider key and every password. Read a setting by its
  name (`grep '^AICC_PROVIDER=' .env`), never the whole file, and never show
  the value of a key or a `*_PASSWORD`; a wrong key is replaced as
  `docs/agent-install.md` section 7 says.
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
  Running the binary directly on a host, `-out <file>` writes only the secret to
  a new mode-0600 file and prints only the rest. On the compose stack, `-out`
  writes inside the `aicc` container, so pipe `-json` on the host with `-T`
  into `python3` so the secret lands directly in a new mode-0600 host file and
  never appears in output or a transcript:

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
- The DSL is `docs/flow-authoring.md` in the source repository,
  https://github.com/rasonyang/ai-native-callcenter (read it at the tag
  `aicc version` prints, the one this binary was built from); working
  bilingual flows are `internal/seed/flows/` with their scenarios in
  `internal/seed/scenarios/`, and the annotated reference flow is
  `docs/examples/flows/knowledge_support.json`. None of these files is on the
  host or in the image: fetch them from the repository, do not search the
  host for them. Unknown fields are load errors, so write only the fields the
  document declares.
- Verify before publishing:
  `aicc flowsim -flow flow.json -scenario scenarios.json` replays scripted
  scenarios on the real engine and runtime, with the flow's HTTP tools served
  by an in-process mock backend — no database, switch or model. Scenario and
  `expect` fields are in docs/flow-authoring.md section 8; `-v` prints every
  step. `aicc flowsim -tier 2` puts models in the loop and spends money — see
  "Needs a person" below.
- Publish with `aicc flowadd -file flow.json -did <number>`: it loads,
  publishes and points a number at the flow (a number it creates is inbound
  only; rerunning with the same slug updates and republishes). Through the
  API: `POST /api/v1/flows` (`{slug, name, spec}`) stores a draft,
  `PUT /api/v1/flows/{flowId}` replaces it, `POST
  /api/v1/flows/{flowId}/publish` puts it live. Calls already running keep the
  revision they started on; a publish appends one.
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
