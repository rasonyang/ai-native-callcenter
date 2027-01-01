# Deployment guide

This stack runs the whole product on one host: PostgreSQL, FreeSWITCH and the
application, seeded with a demo dataset.
[Several hosts on one database](#several-hosts-on-one-database) is a setup of
its own.

There are two ways to install it:

- [The one-line installer](#install-with-one-command) downloads a release's
  deploy bundle, writes `.env` with generated secrets, starts the published
  images and checks the result with `aicc doctor`. Start here.
- [The manual compose quick start](#manual-install-with-compose) runs the same
  stack from a git checkout. Use it to build from source, or where the
  installer refuses the host.

The platforms verified so far are listed in the
[support matrix](one-line-installer.md#supported-platforms). On macOS, read
[Running on macOS](#running-on-macos) first: what works depends on the
container runtime.

## Install with one command

Linux (as root, into `/opt/aicc`):

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh
```

macOS (as yourself, into `~/.aicc`):

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh
```

Options go after `sh -s --`, for example
`curl -fsSL …/install.sh | sudo sh -s -- --provider qwen --no-demo`.

`releases/latest` is the latest full release. A pre-release (a tag with a
hyphen, such as `v0.2.0-rc.1`) is never `latest`: download its own script
from `releases/download/<tag>/install.sh`, or pass `--version <tag>`.

**Before it changes anything, it checks the host.** Each failed check prints a
stable tag (`FAIL PREFLIGHT_…`), what is wrong and the command that fixes it,
then stops with nothing written or started (one exception: the architecture
check of an image the registry could not be read for runs after the pull, when
the release's files and `.env` are already written; no container is created or
changed). `--check` runs only these checks.
They cover: Docker Engine 24.0.0 or later and Compose 2.24.4 or later (not the
snap package, not rootless), on macOS Docker Desktop or Colima 0.9.0 or later
with the `grpc` port forwarder and, for those two runtimes only, at least 4
CPUs and 4 GiB in the VM (on Linux the installer checks neither the CPUs nor
the memory of the host, so a host that is too small passes the preflight),
both images published for this host's architecture (read from the registry
with `docker manifest inspect`, which does not use the daemon's
`registry-mirrors`: when the registry cannot be reached directly the installer
warns, and checks the architecture after the pull instead; a tag the registry
says does not exist still stops it), no other stack named
`aicc`, the stack's ports free, and on Linux an active ufw or firewalld
allowing the stack's ports ([Ports and firewall](#ports-and-firewall)). On
Linux a port counts as taken only by a listener that would collide with the
stack: one on the wildcard (`0.0.0.0`, `[::]`) or on the address the stack
binds that port on (the switch's SIP, 5066, 7443 and media ports and the bot's
media ports on `FS_LOCAL_IP`, the metrics, ESL and PostgreSQL ports on
`127.0.0.1`); the web port and the bot's SIP port bind the wildcard, so any
listener on them counts. A
listener on another address (an edge SBC on `127.0.0.3:5060` beside a switch
on `127.0.0.2`) does not, and a failure names the address that holds the
port.

**What it asks, and what it works out itself:**

- The LAN address the switch binds and advertises: inferred from the default
  route's interface, skipping loopback, link-local and TUN-proxy addresses
  (198.18.0.0/15). The switch stays on the LAN and public traffic reaches it
  through an edge SBC, so `--external-ip <ip>` (for when the inference is
  wrong) must be one of this host's own addresses: its LAN address, or a
  loopback address an SBC on the same host forwards to (127.0.0.2 counts, as
  part of 127.0.0.0/8). Any other address, a NAT's or a public one, is refused
  with `PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST`. On Linux the address you give is
  also `FS_LOCAL_IP`, where the switch and the bot bind.
- The voice provider (`--provider openai|grok|qwen|gateway|doubao|gemini|none`) and
  its key. The key is read from the environment (`OPENAI_API_KEY`,
  `XAI_API_KEY` for grok, `ALIYUN_API_KEY` for qwen, `DOUBAO_API_KEY`,
  `GEMINI_API_KEY`, `REALTIME_API_KEY` plus `AICC_PROVIDER_ENDPOINT` for gateway) or asked for at
  the terminal with the input hidden. With `sudo`, keep an exported key with
  `sudo --preserve-env=<KEY_NAME>` (`sudo -E` is ignored by sudo-rs, the
  default sudo on Ubuntu 26.04); gateway needs both of its variables kept,
  `sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT`. `none` runs
  without a bot: calls to the bot numbers go to their queues. A rerun keeps the
  provider `.env` names; `--provider P` switches the install to P and, with P's
  key exported, replaces the key in `.env`, so neither needs an editor
  ([choosing the voice provider](one-line-installer.md#choosing-the-voice-provider)).
- Secrets: `POSTGRES_PASSWORD`, `ESL_PASSWORD`, `LUA_PASSWORD` and
  `AICC_SEED_PASSWORD` are generated (32 random characters each) and written
  to `<dir>/.env`, mode 0600 — root-owned on Linux, so only `sudo` reads it;
  the operator's own file on macOS. With the demo seed (the default), the
  installer prints the admin password once, in the run that completes the
  first install (a run that fails before that, on the image pull for
  example, leaves it to the next run); afterwards it is
  `AICC_SEED_PASSWORD` in that file, and the installer prints the
  command that reads it: `sudo grep AICC_SEED_PASSWORD /opt/aicc/.env` on
  Linux, `grep AICC_SEED_PASSWORD ~/.aicc/.env` on macOS. An install made with
  `--no-demo` seeds no account, so the installer prints the `aicc useradd`
  command that creates the first administrator instead (as root on Linux).

`--yes` never prompts: it accepts confirmations and fails on any value it
would have had to ask for.

**Options:**

| Option | Meaning |
|---|---|
| `--provider P` | `openai`, `grok`, `qwen`, `gateway`, `doubao`, `gemini` or `none`. The first install chooses; on a later run it switches the install to P, and with P's key exported it replaces the key in `.env` ([how to change the provider](one-line-installer.md#choosing-the-voice-provider)) |
| `--external-ip IP` | One of this host's own addresses: its LAN address, or a loopback address an edge SBC on this host forwards to; anything else is refused (`PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST`). On a rerun, rewrites the address in `.env`. On Linux it is also `FS_LOCAL_IP` |
| `--version TAG` | The release to install. Default: the release the script came from |
| `--no-demo` | Do not seed the demo dataset (`AICC_SEED` empty). Use it for production |
| `--upgrade` | Back up the database, then move an install to `--version` |
| `--uninstall` | Stop and remove the containers; keep the data volumes, `.env` and backups |
| `--purge` | With `--uninstall`: also delete the data volumes and the install directory |
| `--check` | Run the preflight checks only; change nothing |
| `--install-docker` | Linux: install Docker Engine with `get.docker.com` first (you confirm after it is downloaded) |
| `--yes`, `-y` | Never prompt |

**Where it installs.** `/opt/aicc` on Linux (run as root), `~/.aicc` on macOS
(run as yourself, never as root). The directory holds the release's compose
files and mounted configuration, `VERSION`, `.env` and, after an upgrade,
`backups/`. `.provider-fingerprint` is the digest of the provider, its key, its
endpoint and its model that the last run proved with a real provider session —
mode 0600, a digest and never the key — and a run whose doctor passes without
opening a session leaves it as it is; delete it and the next run proves the key
once more. While
a first install has not completed the directory also holds a small
`.first-install-pending` file (the release tag): it tells the next run that it
is still the first install, and the installer removes it once that run has
printed the admin password. Do not delete it by hand.
Linux uses `compose.linux.yml` (host networking), macOS
`compose.macos.yml` (one shared network namespace); `COMPOSE_FILE` in `.env`
names them, so plain `docker compose …` in that directory addresses the stack.
Compose reads `.env` first, and on Linux that file is root-only, so there the
command is `sudo docker compose …`, even for a user in the `docker` group; on
macOS it runs without `sudo`.

**Running it again.**

- **Rerun** (same command): repairs or restarts the install. It adds only the
  keys `.env` lacks, never regenerates a secret, and leaves unchanged
  containers alone. A rerun never changes the address: if the host's address
  moved, it warns and `aicc doctor` fails with `EXTERNAL_IP_NOT_ON_HOST`.
- **`--external-ip <ip>`**: writes the new address into `.env` and recreates
  what depends on it.
- **`--upgrade`**, run with the new release's script or with
  `--version <tag>`: writes a `pg_dump` of the database to
  `<dir>/backups/aicc-<old tag>-<time>.dump` first, then installs the new
  bundle and images; the application migrates at startup. It refuses a
  downgrade: migrations are forward-only.
- **`--uninstall`**: removes the containers and keeps the data volumes, `.env`
  and `backups/`; rerunning the installer starts the same data again.
- **`--uninstall --purge`**: also deletes the data volumes and the install
  directory, after a confirmation. The images and Docker itself stay (Docker
  too when `--install-docker` installed it). List the stack's images with
  `docker image ls` (`rasonyang/ai-native-callcenter`,
  `rasonyang/freeswitch-aicc`, `postgres`) and remove each with
  `docker image rm <repository>:<tag>`.

No anonymous Docker volume belongs to the stack: every container's volumes are
named below, and `docker volume ls` after `--uninstall --purge` shows nothing
the stack created. Releases up to v0.9.3 gave `lua-role` and the switch's
`storage` directory a volume nobody named, and `--uninstall` left both behind
when it removed the containers. On upgrade, rerun and `--uninstall` the
installer removes the ones its own containers still hold, a switch `storage`
volume only if it is empty (otherwise it keeps it and prints the command that
moves the files into `fs-storage`). Docker does not record which stack made an
anonymous volume, so ones an earlier `--uninstall` already orphaned cannot be
told from other software's; they are empty, and the installer only counts them.
List them with `docker volume ls --filter dangling=true --filter
label=com.docker.volume.anonymous`, check each with `docker volume inspect`,
and remove what you recognise with `docker volume rm <name>`.

### A host that cannot reach Docker Hub

On a network where Docker Hub does not answer (a host in mainland China, for
example), point the Docker daemon at a registry mirror before running the
installer. In `/etc/docker/daemon.json`:

```json
{ "registry-mirrors": ["https://docker.m.daocloud.io"] }
```

Then `sudo systemctl restart docker` and run the installer as usual. Nothing
else changes: the images are still the published ones, pulled through the
mirror.

- The preflight reads each image's manifest straight from Docker Hub, which
  the mirror does not serve. Each read times out, so the installer waits
  about a minute and a half, prints one warning per image, and carries on:
  the architecture is checked after the pull instead. The warnings are
  expected on such a host, on reruns too.
- `--install-docker` downloads from `get.docker.com`, which may not answer on
  the same network. Install Docker Engine from your distribution's or your
  cloud vendor's package mirror first, then run the installer without the
  option.

### aicc doctor

The installer ends by running `aicc doctor` inside the application container.
Run it again at any time:

```sh
# Linux
cd /opt/aicc && sudo docker compose exec aicc aicc doctor --host-addrs <ip>
# macOS
cd ~/.aicc && docker compose exec aicc aicc doctor --host-addrs <ip>
```

`--host-addrs` is the host's address (comma-separated if several; an entry may
be an IPv4 range such as `127.0.0.0/8`, which is how the installer passes
Linux's loopback, where 127.0.0.2 is local though `ip addr` lists only
127.0.0.1); on macOS
the container cannot see the Mac's interfaces, so without it the address check
is judged against the wrong host. Each line is `PASS`, `WARN`, `FAIL` or `SKIP`, the
check's name and a message; a `FAIL` or `WARN` also carries a code and a `fix:`
line. The exit status is 1 if and only if a check failed; a `WARN` (a working
deployment that will not do what its operator expects) does not change it. `--skip-provider` leaves out
the provider session; the installer passes it when the provider, its key, its
endpoint and its model are the same as in the last run that opened one, so that
a plain rerun opens no paid session ([choosing the voice
provider](one-line-installer.md#choosing-the-voice-provider)). `--json` prints
the results as JSON. `--wait <duration>` (for example `--wait 60s`) keeps
asking for up to that long until the application is ready and its switch link
is up, and gives a just-recreated `aicc_bot` gateway up to 45 seconds to answer
again; `0` (the default) asks once.

| Check | Code on failure |
|---|---|
| `app` | `APP_NOT_READY` |
| `switch_link` | `SWITCH_DOWN` |
| `database` | `DB_UNREACHABLE` |
| `migrations` | `DB_MIGRATIONS_PENDING` |
| `schema` | `DB_SCHEMA_NEWER` |
| `switch_reachable` | `SWITCH_UNREACHABLE` |
| `switch_auth` | `SWITCH_AUTH_REJECTED` |
| `sip_profiles` | `SWITCH_PROFILE_DOWN` |
| `switch_uuid` | `SWITCH_UUID_NOT_V7` |
| `bot_gateway` | `BOT_GATEWAY_DOWN` |
| `outbound_endpoint` | `OUTBOUND_ENDPOINT_UNSET` (a `WARN`, not a failure) |
| `outbound_gateway` | `OUTBOUND_GATEWAY_MISSING` (a `WARN`, not a failure) |
| `external_ip` | `EXTERNAL_IP_NOT_ON_HOST` |
| `external_ip_advertised` | `EXTERNAL_IP_STALE` |
| `recording_storage` | `RECORDING_UPLOAD_FAILED` |
| `recording_spool` | `RECORDING_SPOOL_NOT_CLEARABLE`, `RECORDING_SPOOL_NOT_SHARED` |
| `provider_key` | `PROVIDER_KEY_MISSING` |
| `provider_session` | `PROVIDER_SESSION_FAILED`, `PROVIDER_SESSION_SLOW` (a `WARN`, not a failure) |
| `switch_rtp_range` | `SWITCH_RTP_RANGE_INVALID`, `SWITCH_RTP_RANGE_NARROW` (a `WARN`, not a failure) |
| `bot_rtp_range` | `BOT_RTP_RANGE_OVERLAPS_SWITCH` |
| `bot_rtp_ephemeral` | `BOT_RTP_RANGE_EPHEMERAL` (a `WARN`, not a failure) |
| `dnc_country_code` | `DNC_COUNTRY_CODE_UNSET` (a `WARN`, not a failure) |

`recording_storage` applies to the S3 recording backend with a spool directory,
the only mode in which this application uploads. It checks the bucket exists
(it never creates it), then uploads a few bytes under `_aicc/selfcheck/` the
way a recording is uploaded, reads them back and deletes them. It is a `SKIP`
for the filesystem backend, for no recording storage and for S3 without a spool
(the switch uploads directly, so the application writes nothing). It is the only
check that writes anywhere, and it removes what it wrote. See
[Recordings](#recordings) for what the store must accept.

`recording_spool` applies to the S3 recording backend with a spool directory
and to the filesystem backend when `AICC_RECORDING_RETENTION_DAYS` is greater
than zero; it is a `SKIP` for no recording storage, for S3 without a spool and
for the filesystem backend with retention off. With an S3 spool the switch
removes its own copy of a booked recording when the application asks; on the
filesystem backend retention makes the same ask for an expired recording the
application cannot unlink. The check has the switch write a small probe file in
its recordings directory, looks for it under `AICC_RECORDING_DIR`, has the
switch remove it and looks again. It fails with
`RECORDING_SPOOL_NOT_CLEARABLE` when the switch cannot write or remove there, or
when the switch image predates the script that does it (update the switch
image), and with `RECORDING_SPOOL_NOT_SHARED` when the switch wrote the probe
and the application does not see it (the volume the switch records into is not
mounted at `AICC_RECORDING_DIR`). The probe file is named `.aicc-spool-probe-`
and a token, and is removed on every path the check controls.

`switch_uuid` asks the switch to mint a UUID and requires version 7: the
switch mints the call id of every inbound DID call, and the database refuses
any other. It needs FreeSWITCH 1.11 or later with `uuid-version=7` in
`switch.conf.xml` (the shipped image has both). The application checks the same
at every switch connect, and `/readyz` answers 503 with a `switch-uuid:
NOT_V7 ...` line while the switch does not mint v7.

`dnc_country_code` warns when `AICC_DEFAULT_COUNTRY_CODE` is not set (the
application's default, `1`, applies) and the do-not-call list holds a number
outside `+1`: national numbers are then completed to `+1` for the do-not-call
check, contact import and the bot's take_message callback numbers, and a
national number from another country stops matching its list entry. Set
`AICC_DEFAULT_COUNTRY_CODE` to your country's code.

`switch_rtp_range` reads the switch's configured `rtp-start-port` and
`rtp-end-port` over ESL and prints them with the number of legs they carry
(one RTP/RTCP pair each). It fails with `SWITCH_RTP_RANGE_INVALID` when the end
is below the start, a value is outside 1-65535 or is not a number, or the range
holds no pair; the fix is to set `RTP_START` and `RTP_END` (the switch's
`FS_RTP_START_PORT` and `FS_RTP_END_PORT`) to a valid range and recreate the
switch. It warns with `SWITCH_RTP_RANGE_NARROW` when the bot is enabled and the
legs are fewer than 2 x `AICC_BOT_MAX_CALLS`; widen the range (and publish it)
or lower `AICC_BOT_MAX_CALLS`. It does not test that RTP reaches the switch.

`bot_rtp_range` fails with `BOT_RTP_RANGE_OVERLAPS_SWITCH` when the bot's
`AICC_BOT_RTP_PORT_LOW`/`AICC_BOT_RTP_PORT_HIGH` range shares a port with the
switch's `rtp-start-port`/`rtp-end-port`: the switch and the bot would then
both hand out the same UDP port. The fix is to move one of them (the defaults,
`20000-25999` for the switch and `26000-29999` for the bot, do not overlap; a
switch left on FreeSWITCH's built-in `16384-32768` does). `/readyz` answers 503
with a `bot-rtp-range: OVERLAPS_SWITCH bot=<low>-<high> switch=<start>-<end>`
line while they overlap. `bot_rtp_ephemeral` warns with
`BOT_RTP_RANGE_EPHEMERAL` when the bot's range overlaps the operating system's
ephemeral port range in the application's network namespace, because a
short-lived socket can then take a port the bot means to use.

Two of those are the outbound path a campaign needs: `outbound_endpoint` warns
when `AICC_OUTBOUND_ENDPOINT` is empty (the deployment can take calls in but
cannot place one), and `outbound_gateway` warns when the endpoint names a
gateway the switch does not have — a typo, or a gateway file that never loaded
— and lists the gateways it does have. It also warns when the gateway is there
but the switch would not place a call through it, naming the state it is in
(`FAIL_WAIT`, `UNREGED`, `DOWN`): a carrier gateway that registers can answer
pings and still fail every call, and one that never registers (`NOREG`) is
dialable only while it answers the switch's OPTIONS pings, so a `NOREG` gateway
whose ping status is `DOWN` warns too.

### Next: an agent's browser phone

1. Install the web-sip-phone extension from the
   [Chrome Web Store](https://chromewebstore.google.com/detail/dkhaojcfjdcdpldokeokajkmambkbacp).
2. In the extension, add the host's address (`<ip>`) to its Allow Sites.
3. Open `http://<ip>:8080` and sign in as an agent (`wei`, `amy` or `ben`;
   the password is `AICC_SEED_PASSWORD` in `.env` — root-owned on Linux, where
   `sudo grep AICC_SEED_PASSWORD /opt/aicc/.env` reads it).
4. Press **Sign in** on the phone bar. The agent's device counts as registered
   only after this ([#37](https://github.com/rasonyang/ai-native-callcenter/issues/37)).
5. Dial `95001` (English) or `95002` (Chinese) to reach the bot. The agent's
   phone is in the `aicc` dialplan context, which hands any enabled number of
   the platform's own to the same doorway a carrier's caller uses; a number
   that is not one of them is dialled out through the trunk, if there is one.

### Ports and firewall

| Overlay | Switch media (RTP) | Bot media | How ports reach the stack |
|---|---|---|---|
| `compose.linux.yml` (installer, Linux) | `20000-25999/udp` (3,000 legs) | `26000-29999/udp`, bot SIP `6060` | Host networking: the switch and the application bind the host's addresses; the one published port is PostgreSQL on `127.0.0.1:15432` (`PG_HOST_PORT`), loopback only |
| `compose.macos.yml` (installer, macOS) | `20000-20199/udp` (100 legs) | not published | The `netns` container publishes 8080/tcp, 5060/udp+tcp, 5066/tcp and the RTP range |
| none (manual quick start) | `20000-20099/udp` (50 legs) | not published | Published by the switch and application containers |

`RTP_START` and `RTP_END` in `.env` move the switch's range; on macOS each
published port costs a forwarder in the VM, so widen it with care.

The switch allocates one RTP/RTCP pair per media leg (the even port is RTP, the
odd port above it RTCP), and the end port is inclusive. A call holds two legs,
the caller and the agent or the `aicc_bot` gateway; a supervisor's eavesdrop
adds one. A range of N legs therefore carries about N/2 calls. Loopback legs
hold none. An odd end port, as in the defaults, keeps the last pair's RTCP port
inside the published range; the switch logs one `Rounding odd end port` warning
at the first call, which is expected.

When the range is the limit, the switch logs `No audio RTP ports available!`:
a leg it places fails with `DESTINATION_OUT_OF_ORDER` before any INVITE is
sent, and an INVITE it receives is answered `488` (`INCOMPATIBLE_DESTINATION`).
The application then logs an ERROR
`switch out of RTP ports` (with `legId`, `callId` when known, `media` and
`fix`) and counts `aicc_switch_rtp_ports_exhausted_total{media}`.
`aicc doctor`'s `switch_rtp_range` check prints the range and the legs it
carries.

On Linux with an active ufw or firewalld, the preflight fails with
`PREFLIGHT_FIREWALL` until these are allowed (and prints the exact commands):
`8080/tcp`, `5060/tcp`, `5060/udp`, `5066/tcp`, `5080/tcp`, `5080/udp`,
`7443/tcp` and the RTP range `20000-25999/udp`. For ufw:

```sh
for r in 8080/tcp 5060/tcp 5060/udp 5066/tcp 5080/tcp 5080/udp 7443/tcp 20000:25999/udp; do sudo ufw allow "$r"; done
```

For firewalld:

```sh
sudo firewall-cmd --permanent --add-port=8080/tcp --add-port=5060/tcp --add-port=5060/udp \
    --add-port=5066/tcp --add-port=5080/tcp --add-port=5080/udp --add-port=7443/tcp \
    --add-port=20000-25999/udp && sudo firewall-cmd --reload
```

The bot's ports (6060, `26000-29999/udp`) need no rule: only the switch on the
same host sends to them, and the application accepts SIP, RTP and RTCP only
from the addresses in `AICC_BOT_ALLOWED_PEERS` (loopback and `FS_LOCAL_IP`).
The [production checklist](production-checklist.md) covers narrowing SIP and
RTP to the phones that need them.

## Manual install with compose

The fallback: the same stack from a git checkout, without the installer.

### Prerequisites

- A Linux host with [Docker Engine](https://docs.docker.com/engine/install/)
  and the Compose plugin, v2 or later (`docker compose version` works). On
  macOS, see [Running on macOS](#running-on-macos).
- A Qwen key (`ALIYUN_API_KEY`), or an OpenAI key outside mainland China.
- The address phones use to reach this host.

### Quick start

**1. Get the stack and copy the example config.**

```sh
git clone --depth 1 --branch v0.10.0 https://github.com/rasonyang/ai-native-callcenter
cd ai-native-callcenter/deploy
cp .env.example .env
```

Compose builds and mounts files from this checkout, so run it from `deploy/`.
The branch is the release tag, the same tag as `AICC_IMAGE` and
`AICC_FS_IMAGE` in step 3: the database init script, the switch's confined
role and its simulated dialplan and directory are mounted from the checkout,
and they must belong to the release the images come from.

**2. Set two values in `deploy/.env`.**

```ini
FS_EXTERNAL_IP=<the address phones reach this host at>
ALIYUN_API_KEY=<key>
```

- `FS_EXTERNAL_IP` is required. Compose refuses to start without it. A wrong
  value lets a phone register but it hears no audio.
- Outside mainland China, set `AICC_PROVIDER=openai` and `OPENAI_API_KEY`
  instead of `ALIYUN_API_KEY`.
- Put the key in `deploy/.env`. The `.env` at the repository root is not read
  by the stack, and a key exported in your shell does not reach the
  application either: compose passes provider keys to it only from
  `deploy/.env`.
- Without a key, everything works except the bot: it never answers, every call
  to a bot number goes straight to that number's queue, and the caller hears
  hold music until an agent picks up.
- Every other setting has a default. Every password is `aicc@123`. Change
  them before others can reach the host
  ([production checklist](production-checklist.md)).

**3. (Optional) Use the published images instead of building.** By default the
first start builds the application from this checkout (a few minutes; later
starts take seconds). To skip the build, uncomment these two lines in `.env`:

```ini
AICC_IMAGE=rasonyang/ai-native-callcenter:v0.10.0
AICC_FS_IMAGE=rasonyang/freeswitch-aicc:v0.10.0
```

- The application image contains the executable with the SPA embedded;
  `docker compose pull` is all it takes to get the product onto a host.
- Use exact tags. There is no `latest`.
- Both images must carry the same release tag. The application's migrations and
  the switch's Lua scripts share the `luacc.*` contract; a mismatched pair
  breaks phone registration.

**4. Start the stack and check it.**

```sh
docker compose up -d
docker compose ps -a            # three running, lua-role exited (0)
docker compose logs aicc | grep 'esl connected'
# {"level":"INFO","msg":"esl connected","addr":"freeswitch:18021"}
docker compose logs aicc | grep -c 'API_KEY is not set'
# 0
docker compose exec postgres psql -U aicc aicc -Atc \
    'select max(version_id) from goose_db_version where is_applied'
# the highest number under internal/store/migrations/ in this checkout
```

- `postgres` and `freeswitch` show `(healthy)`; `aicc` shows `Up`. It has no
  healthcheck, so `Up` is the whole of what `ps` says about it.
- `freeswitch` shows `Restarting`: the switch does not start until it can log in
  to its databases, and Docker keeps trying. The switch serves nothing until
  then. `docker compose logs freeswitch` names the variables whose DSN fails
  (`refusing to start: cannot log in with …`), never their values. If the
  database is running, the user, the password or the database name is wrong, or
  the DSN asks for TLS (`sslmode`) that the server or its certificate does not
  satisfy. A switch that was waiting for its database starts by itself once it
  is there.
- `lua-role` exited non-zero: the application never migrated. Read
  `docker compose logs aicc`.
- A few `esl connect failed … connection refused` warnings before
  `esl connected` are normal on the first start: the switch starts last, after
  `lua-role`, and the application retries until it is up.
- The switch's first boot logs `[ERR]` lines such as
  `NATIVE SQL ERR [no such table: channels]` and, from mod_pgsql,
  `relation "members" does not exist`. They are expected: the switch probes
  its core tables in the new `fs-db` volume and mod_callcenter probes its
  tables in the empty `aicc_fs` database, then creates what is missing.
- Count other than `0`: the provider key did not reach the application. The
  counted line names the variable. The application still starts, but the bot
  does not answer.

After any change to `.env`, run `docker compose up -d`. It recreates the
containers whose settings changed. `docker compose restart` does not re-read
`.env`.

**5. Open `http://<host>:8080`** and sign in as `admin` / `aicc@123`.

## Running on macOS

On macOS, containers run inside a Linux VM. A port published on the Mac is
forwarded into the VM, and the phone's SIP and media reach the switch from an
address of the VM's network instead of the phone's own. The switch treats every
phone except loopback as behind NAT: it advertises `FS_EXTERNAL_IP` in the SDP
and sends its media to the address the phone's media arrives from. `network_mode: host` and macvlan networks attach to
the VM, not to the Mac's network, so they do not help.

A call that connects with no audio in one direction is the failure to look
for. On a bot number the bot leg ends after 5 s without caller audio and the
caller is moved to the number's fallback queue
([Troubleshooting](#troubleshooting)).

The one-line installer uses `compose.macos.yml` on macOS: a placeholder
container, `netns`, owns one network namespace on the compose network and
publishes every port (8080/tcp, 5060/udp+tcp, 5066/tcp and the RTP range
`20000-20199/udp`, 200 ports); the application and the switch join it. The
installer supports Docker Desktop and Colima; OrbStack, Podman and Rancher
Desktop are refused (`PREFLIGHT_RUNTIME_UNSUPPORTED`).

### Colima

Colima's default `ssh` port forwarder forwards TCP only: SIP over UDP and all
media never reach the switch. The `grpc` port forwarder forwards UDP too. It
needs Colima 0.9.0 or later (the `--port-forwarder` flag); 0.10.3 is the
oldest version verified
([support matrix](one-line-installer.md#supported-platforms)).
Start the VM with it, with at least 4 CPUs and 4 GiB:

```sh
colima start --port-forwarder grpc --cpu 4 --memory 4
```

The installer refuses a profile with the `ssh` forwarder
(`PREFLIGHT_COLIMA_PORT_FORWARDER`), with too few resources
(`PREFLIGHT_RESOURCES`), or started with `--network-address`
(`PREFLIGHT_COLIMA_NETWORK_ADDRESS`); each failure prints the `colima stop`
and `colima start` line that fixes it. Phones register at the Mac's LAN
address.

**Manual only: a VM address instead of port forwarding.** With the manual
compose quick start (not with the installer, which refuses it), the VM can get
its own address and phones point at it:

```sh
colima start --vm-type vz --network-address
colima list        # the ADDRESS column, e.g. 192.168.64.11
```

In `deploy/.env`:

```ini
FS_EXTERNAL_IP=<the ADDRESS from colima list>
```

Then follow the quick start from step 4. Phones register at
`<FS_EXTERNAL_IP>:5060` over UDP, and the web interface is at
`http://<FS_EXTERNAL_IP>:8080`. SIP and media then reach the switch with the
phone's real address, as on a Linux host.

- If the profile already runs without `--network-address`, run `colima stop`,
  then the `colima start` line above.
- The VM address is on a network shared between the Mac and its VMs. Only
  softphones on the same Mac can reach it. Phones on other hosts need the VM
  bridged onto the LAN (Colima `--network-mode bridged`, which requires
  `socket_vmnet`); this is not verified.

### Docker Desktop

The installer supports Docker Desktop (Settings > Resources: at least 4 CPUs
and 4 GB of memory). An earlier manual setup was verified on an Intel Mac with
Docker Desktop and softphones on the same Mac. For the manual quick start, in
`deploy/.env`:

```ini
FS_EXTERNAL_IP=<the Mac's own LAN address>
```

Then follow the quick start from step 4. Phones register at
`<FS_EXTERNAL_IP>:5060` over UDP, and the web interface is at
`http://<FS_EXTERNAL_IP>:8080`.

- Phones on other hosts are not verified with Docker Desktop.
- `sofia status profile internal reg` shows a Docker gateway address as the
  phone's `IP` (`10.130.0.1` or `192.168.65.1`). That is expected here.

For phones on other hosts, or for anything beyond a trial, run the stack on a
Linux host or a Linux VM with a bridged network adapter.

## Demo data

`AICC_SEED` defaults to `demo`, so the first start fills an empty database.
Later boots add only what is missing: an account or extension that already
exists keeps its password and role. `AICC_SEED_PASSWORD` (default `aicc@123`)
is the password the seed gives the accounts and extensions it creates.

| | |
|---|---|
| Accounts | `admin` (administrator), `supervisor` (supervisor), `wei` / `amy` / `ben` (agents). Password `AICC_SEED_PASSWORD` (`aicc@123`) |
| Extensions | `amy` 1000, `wei` 1001, `ben` 1002, `supervisor` 1003 (the phone to listen in, whisper and barge from). SIP password `AICC_SEED_PASSWORD` (`aicc@123`), readable through `GET /extensions/{id}/password`. A signed-in agent's browser phone gets its own credentials from the platform; the static password is for a hand-configured phone while nobody is signed in at that extension |
| Queues | `support-en` on 7001 (`wei`, `amy`), `support-zh` on 7002 (`ben`). `supervisor` staffs both, because a supervisor sees the calls and agents of the queues they staff; no queue offers them a call until they sign in and go ready |
| Customers | 18 numbers a SIP phone can register as: 13800000001–13800000009 and (212) 555-0101 – (212) 555-0109. Password `AICC_SEED_PASSWORD` (`aicc@123`), registrar `<FS_EXTERNAL_IP>:5060`, domain `<FS_EXTERNAL_IP>`. A number is unreachable until a phone registers as it |
| History | Seven deterministic days of calls, queue events and presence, for the wallboard and reports |

Six published bilingual flows, each on an English, a Chinese and a US number (a seventh, for campaigns, is described below the table):

| Flow | English | Chinese | US |
|---|---|---|---|
| NovaNet support | 95001 | 95002 | 800-555-0199 |
| StarCom mobile after-sales | 95011 | 95012 | 800-555-0191 |
| NovaNet broadband plan change | 95021 | 95022 | 800-555-0192 |
| NovaNet early collections | 95031 | 95032 | 800-555-0193 |
| StarCom field-service appointment | 95041 | 95042 | 800-555-0194 |
| StarCom lead qualification | 95051 | 95052 | 800-555-0195 |

- 800-555-0199 is the main line and the caller ID for outbound calls.
- A seventh flow, StarCom campaign lead follow-up, is for outbound campaigns
  only: it has no way to a person, and it answers on 95061 (English) and 95062
  (Chinese), which take no inbound calls. No campaign is seeded; create one on
  95061 or 95062 and import contacts with `name`, `product` and `offer` slots.
- The dialled number selects the flow and the language.
- Five of the six flows call a business backend. Without
  `AICC_BOT_BACKEND_BASE` pointing at a running `cmd/aicc-mockbackend`, their
  tools fail and the bot offers a transfer instead. This is expected
  ([docs/dev-stack.md](../docs/dev-stack.md)).

**A campaign needs a carrier**, even on this stack. It dials its contacts
through a gateway the switch has, so it needs a gateway file in
the switch's `conf/sip_profiles/external/` and `AICC_OUTBOUND_ENDPOINT` set to the
dial string that renders a number into that gateway, such as
`sofia/gateway/pstn_gateway/%s`. With the endpoint empty, `POST
/campaigns/{id}/start` answers `409 OUTBOUND_NOT_CONFIGURED` and dials nothing:
better than a campaign whose every attempt fails and is retried for hours.
[carrier.md](carrier.md) sets up both, from the files in the install directory
(`compose.carrier.yml` and the examples under `freeswitch/examples/`), and
`aicc doctor` warns about each while it is missing (see
[aicc doctor](#aicc-doctor)).

The stack's country code is `86` while `.env` does not mention
`AICC_DEFAULT_COUNTRY_CODE` — the same value it has always set, so upgrading
cannot change how a deployment's national numbers match the do-not-call list —
and a national number in an imported list is completed to `+86` before it is
dialled. A deployment elsewhere sets its own in `.env`
(`AICC_DEFAULT_COUNTRY_CODE=1`, say). A blank `AICC_DEFAULT_COUNTRY_CODE=` line
is not the same as no line: the stack passes it through as unset, and the
application's own default, `1`, applies, not `86` (`aicc doctor` warns about
that when the do-not-call list holds numbers outside `+1`). A number written with its code
(`+8613800000001`) is taken as written on either, and a campaign may set
`defaultCountryCode` for its own contacts.

**Remove or re-seed the demo data:**

```sh
AICC_SEED=fresh docker compose up -d aicc   # remove what the seed created
docker compose up -d aicc                   # seed again
```

- `fresh` is the only way back to an empty product once the volume exists.
- It removes only seeded data. Real calls placed on this stack stay.
- Seeding again restores accounts, queues, flows and numbers, but not the
  history. History is only generated into an empty ledger.

## Make a test call

**1. Register a customer phone.** In any SIP softphone, register as
`2125550101` / `aicc@123` at `<FS_EXTERNAL_IP>:5060`, domain
`<FS_EXTERNAL_IP>`. The phone is now (212) 555-0101. Do this first: an
unregistered number is unreachable.

**2. Call the customer as agent wei.**

1. Install the [web-sip-phone](https://github.com/rasonyang/web-sip-phone)
   Chrome extension. It needs no configuration.
2. Sign in as `wei` / `aicc@123`. The platform issues the browser its own SIP
   credentials and passes them to the extension.
3. Follow the onboarding card in the cockpit: allow this site, allow the
   microphone. The card disappears when the phone chip in the softphone bar
   shows ready.
   For many agents, [Chrome policy](chrome-policy.md) does this instead.
4. Open the keypad, type `2125550101`, press Dial. Dialling out does not need
   *Go ready*. This is the agent's keypad reaching the simulated public network
   the demo data registers these numbers on; it is not a campaign, needs no
   carrier and no `AICC_OUTBOUND_ENDPOINT`.

wei's phone rings first and auto-answers, then the customer phone rings showing
800-555-0199. Answer it. The call appears on the wallboard and ends as a CDR.

Going *ready* requires a registered phone; an agent without one is refused.

**3. Call in as the customer.** From the customer phone, dial `8005550199`. The
bot answers in English as NovaNet support. Ask for a person: the call goes to
`support-en` and rings wei once wei has picked *Go ready*. 95001 and 95002 are
the same flow; 95002 greets in Chinese.

**Without a phone**, place the same call from inside the switch:

```sh
docker compose exec freeswitch fs_cli -P 18021 -p aicc@123 \
    -x "originate {aicc_harness=true}loopback/95001/public &playback(silence_stream://20000)"
# +OK <uuid>
docker compose logs aicc | grep 'ai conversation started'
# {"level":"INFO","msg":"ai conversation started",…,"provider":"qwen","language":"en"}
```

- `-p` is the `ESL_PASSWORD` value; `aicc@123` is its default.
- `-ERR UNALLOCATED_NUMBER` means no enabled number `95001` exists.
- The `ai conversation started` line names the provider that answered. The
  call then appears under CDRs, and its transcript starts with the bot's
  greeting.

## What is running

| Container | Role |
|---|---|
| `postgres` | PostgreSQL 18. Holds `aicc` and mod_callcenter's `aicc_fs` |
| `aicc` | The application: REST API, event stream, embedded SPA, and the SIP endpoint for AI calls |
| `lua-role` | Runs once, creates the confined role the switch reads the database with, and exits |
| `freeswitch` | FreeSWITCH v1.11.5, this repository's own image |

Volumes: `postgres-data`, `recordings` (written by the switch, read by the
application), `fs-db`, `fs-log`, `fs-storage` (the switch's voicemail
directory; this product's dialplan does not use it, a deployment's own may),
`app-logs`. `lua-role` mounts a tmpfs where its image would otherwise create an
anonymous volume.

Published ports (on `HTTP_BIND` or `SIP_BIND`):

| Port | Use |
|---|---|
| 8080/tcp | API, event stream and web interface |
| 5060/udp, 5060/tcp | SIP signalling |
| 5066/tcp | Browser phone WebSocket transport |
| 20000-20099/udp | Media to phones off this host |

ESL, the metrics listener, and the AI leg's SIP and RTP are not published.

The switch reaches the AI leg through the gateway `aicc_bot`. `sofia status`,
`GET /system/health` and the administrator's Overview show it as `NOREG`. That
is by design: it is not a registering trunk, and FreeSWITCH sends calls to it
without registration. Its health is the OPTIONS ping the application answers:
with the AI leg on, `sofia status gateway aicc_bot` shows `Status UP`.
`/system/health` reports `isUp: true` for a `NOREG` trunk; it does not
reflect the ping. With the AI leg off — an install made with
`--provider none`, or `AICC_BOT_ENABLED=false` — nothing answers the
ping, so the gateway shows `Status DOWN` and the switch logs
`Ping failed aicc_bot with code 503`. That reading is expected, not a fault:
`aicc doctor` skips `bot_gateway` as "the AI leg is off". To turn the AI leg
on, rerun the installer with `--provider <name>`: it removes the
`AICC_BOT_ENABLED=false` line, writes the provider and, with the key exported,
the key ([choosing the voice
provider](one-line-installer.md#choosing-the-voice-provider)). By hand, remove
the `AICC_BOT_ENABLED=false` line from `.env` (or set it to `true`), make sure
`.env` names `AICC_PROVIDER` and its key, then run `docker compose up -d`;
`docker compose restart` does not re-read `.env`. The gateway turns `UP` at its
next answered ping,
within 30 seconds of the application coming up; `aicc doctor --wait 60s` waits
for it (the duration is how long it keeps asking; `0` asks once).

## Common commands

```sh
docker compose logs -f aicc                             # application logs
docker compose exec freeswitch fs_cli -P 18021 -p aicc@123   # -p is ESL_PASSWORD
docker compose exec postgres psql -U aicc aicc
docker compose down                                     # stop
docker compose down -v                                  # stop and delete all data
```

From the repository root, `make stack-up` starts this stack, seeded, and
`make stack-config` validates its compose files: the base, each overlay and
the stamped release overlay.

## Configuration

Stack settings in `deploy/.env`:

| Variable | Meaning |
|---|---|
| `FS_EXTERNAL_IP` | Required. The address phones reach this host at |
| `POSTGRES_PASSWORD`, `LUA_PASSWORD`, `ESL_PASSWORD` | Default `aicc@123` |
| `AICC_SEED` | Default `demo`. Empty seeds nothing; `fresh` removes what the seed created. Empty it on a host others can reach ([production checklist](production-checklist.md)) |
| `SWITCH_DOMAIN` | The switch's domain. Default `FS_EXTERNAL_IP`. The application uses the same value |
| `SIP_DOMAIN` | Digest realm and registration domain for agents' browser phones. Default `SWITCH_DOMAIN`. Leave it unless you separate the two |
| `SIP_WSS_URL` | Where the browser phone connects. Default `ws://<FS_EXTERNAL_IP>:5066/`. Behind TLS, set the proxy's `wss://…` URL ([production checklist](production-checklist.md)). It is sent to the phone, not typed into it |
| `HTTP_BIND`, `HTTP_PORT`, `SIP_BIND` | Listen addresses for the published ports |
| `RTP_START`, `RTP_END` | Media port range. Configures the switch and publishes the ports |
| `AICC_SUBNET`, `AICC_APP_IP` | The compose network and the application's fixed address in it (the switch dials the bot at this address). Change together |
| `AICC_IMAGE`, `AICC_FS_IMAGE` | Unset: build the application from this checkout. Set to `rasonyang/ai-native-callcenter:<tag>` and `rasonyang/freeswitch-aicc:<tag>` to pull. Same release tag on both (they share the `luacc.*` contract; mismatched tags break phone registration). `AICC_FS_IMAGE` defaults to the switch of this checkout's release. Exact tags only; no `latest` |

**Application settings.** Any other `AICC_*` line in `deploy/.env` is passed to
the application unchanged: provider keys, `AICC_TRANSCRIBE_*`,
`AICC_BOT_BACKEND_BASE`, `AICC_S3_*`, and so on. The full list is the
repository's [`.env.example`](../.env.example). Two rules:

- An empty value means unset, so a non-empty default cannot be blanked.
  `AICC_SEED` is the exception in this stack: compose itself reads it, so no
  line means `demo` and `AICC_SEED=` means seed nothing.
- Everything after the first `=` is the value, including comments.

The wiring keys in `docker-compose.yml` are set under `environment:`, which
overrides `env_file:`, so `.env` cannot break them.

**Time zone.** `AICC_TIME_ZONE` is the deployment's time zone, an IANA name
such as `Asia/Shanghai`; unset, it is `UTC`. The bot is told today's date and
weekday in it in its standing instructions (and says a date in the caller's
language, keeping the same day and never adding a weekday of its own). The call records export
(`GET /cdrs/export`) writes each call's start date and time in it, and the
call records listing (`GET /cdrs`) returns it as `timeZone`, so a day picked on
the screen or by an integration selects the same calls as the file exported
for that day, whatever zone the browser is in. The reports (`GET /reports/daily` and the
Reports page) cut their days and take "today" in it too. One export covers at most two
calendar months of that zone. The recordings of the same filter download as
one zip archive (`GET /cdrs/recordings/export`, "Export recordings" on the
Call records screen) with the same window rule, at most 150 recordings, the
call list as `calls.csv` and a `manifest.csv` saying per call whether its audio
is included. Numbers of `AICC_DEFAULT_COUNTRY_CODE` are
written in national form in the file. An unknown zone name refuses startup.

**Transcription.** Live transcription of the human phase is off by default.
To turn it on, set in `deploy/.env`:

```ini
AICC_TRANSCRIPTION_ENABLED=true
AICC_STREAM_ADDR=0.0.0.0:8090
AICC_STREAM_PUBLIC_URL=ws://aicc:8090/stream
AICC_STREAM_SECRET=<a long random string>
# qwen only:
AICC_TRANSCRIBE_ENDPOINT=wss://<workspace-id>.cn-beijing.maas.aliyuncs.com/api-ws/v1/inference
```

- The application refuses to start with transcription on and
  `AICC_STREAM_PUBLIC_URL` or `AICC_STREAM_SECRET` empty.
- `AICC_STREAM_ADDR` defaults to loopback, which the switch in another
  container cannot reach. The port is not published.
- On `qwen`, `AICC_TRANSCRIBE_ENDPOINT` is required: the workspace id is part
  of the hostname, so there is no default. On other providers it is optional.
- `AICC_TRANSCRIPTION_ENABLED` also tells the switch to refuse to start
  without mod_audio_stream, so it must be a line in `deploy/.env`, not only in the
  application's environment.

**Voice provider.** One provider answers every call, chosen at startup. A
call's language does not select it. `AICC_PROVIDER` takes `openai`, `grok`, `qwen`,
`gateway`, `doubao` or `gemini`, each with its own credential. The installer
chooses it on a first install and switches it on a later run with `--provider
<name>`, which comments out the settings that belonged to the provider it
leaves ([choosing the voice
provider](one-line-installer.md#choosing-the-voice-provider)).

- `grok` uses `XAI_API_KEY` (xAI Grok Voice, `grok-voice-3.0`, over the same
  Realtime protocol as openai). If transcription is on, set
  `AICC_TRANSCRIBE_PROVIDER` (also `qwen`), since xAI has no recogniser here.
- `doubao` uses `DOUBAO_API_KEY` (ByteDance full-duplex dialogue API).
- On `doubao`, the client pins the model, so `AICC_PROVIDER_MODEL`
  is ignored. If transcription is on, set `AICC_TRANSCRIBE_PROVIDER` (also
  required on `gateway`).
- `gemini` uses `GEMINI_API_KEY` (Google Live API, model `gemini-4-live`). The
  client pins the model, so `AICC_PROVIDER_MODEL` is ignored; if transcription
  is on, set `AICC_TRANSCRIBE_PROVIDER` (`qwen` or `openai`). A dropped
  connection ends the call: there is no reconnect.
- On `doubao`, every terminal phase of a flow needs an `announce`; publishing a
  flow without one is refused.

See [the provider notes](../docs/provider-extension.md).

**API.** The API is at `/api/v1` on the same port.
[docs/openapi.json](../docs/openapi.json) is the contract. For example,
`POST /auth/login` with `{"username":"admin","password":"aicc@123"}` is
`http://<host>:8080/api/v1/auth/login`.

- API keys are not configured in `.env`.
- For a headless (API-only) deployment — including one started with `AICC_SEED=`
  and no accounts — issue the first key from the host with `aicc apikey create`
  (`-scopes` is required, no default; `-name` must not match an existing enabled
  key). Because `-out <file>` writes inside the `aicc` container, pipe `-json`
  on the host with `-T` into `python3` so the secret goes straight to a new
  mode-0600 file on the host:

  ```sh
  docker compose exec -T aicc aicc apikey create -name bootstrap -scopes keys:manage,config:read,config:write -json | python3 -c 'import json,os,sys; s=json.load(sys.stdin)["secret"]; fd=os.open(sys.argv[1],os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600); os.write(fd,s.encode()); os.close(fd)' ./bootstrap.key
  ```

  (On a Linux one-line install in `/opt/aicc`, prefix `docker compose` with
  `sudo`.) A bootstrap key with `keys:manage` can issue narrower keys through
  `POST /api/v1/api-keys` and be revoked through
  `POST /api/v1/api-keys/{keyId}/revoke`. When running the `aicc` binary
  directly on a host, pass `-out <file>` to write only the secret to a new
  mode-0600 file and omit it from stdout.
- With a person's account, issue keys with `POST /api/v1/api-keys`, named and
  scoped, using the administrator's session.
- Requests that write with a session cookie must carry an `X-AICC-Csrf` header
  (any value). Bearer-key requests need not.

## Recordings

- Default (`AICC_RECORDING_BACKEND=FS`): the switch writes to the shared
  `recordings` volume and the application serves from it.
- Files are `recordings/YYYY/MM/DD/<call_id>.wav`, stereo: caller left, bot or
  agent right; on a call an agent placed, agent left, customer right.
- Retention is a product setting, applied by an hourly job that sweeps at
  startup and then hourly.
- S3-compatible storage: set `AICC_RECORDING_BACKEND=S3` and the `AICC_S3_*`
  lines in `.env`. With a spool directory (`AICC_RECORDING_DIR`) the switch
  records locally and the application uploads each recording on hangup, books
  it, then clears the spool copy (the switch removes its own copy when the
  application asks; see below); without one the switch uploads straight into
  the store and the application only confirms the object arrived. Playback is
  not a redirect: the application downloads the object from the store and
  serves it itself.
- **The switch clears the spool, not the application.** The switch creates the
  dated directories with a mode only its own user can write in, so the
  application, which reads the `recordings` volume through the switch's group
  and mounts it read-only, can never unlink a file there. After it has booked a
  recording (S3 with a spool), or when retention deletes an expired recording
  (FS), it tries its own removal first and on refusal asks the switch to remove
  the file and the empty dated directories (the switch's `aicc_spool.lua`, run
  as the switch's user); after a successful switch reply it checks its own path
  is gone before stamping the row, and spaces switch-assisted deletions so one
  sweep pass does not keep the switch's ESL connection busy back to back.
  Nothing in the stack needs to be made writable. A same-user native install
  deletes locally and needs no switch for this. This
  needs a switch image that carries the script, so upgrade both images
  together. A natively installed switch needs the same script in its script
  directory (`freeswitch/scripts/aicc_spool.lua`), and its recordings directory
  must be an absolute local path. At every connect to the switch the
  application runs the same probe as `recording_spool` (with an S3 spool, or
  with FS when retention is on) and logs one ERROR, "recording spool check
  failed: spool copies of booked recordings will stay on disk", with
  `cause=NOT_CLEARABLE` or `cause=NOT_SHARED` if it fails; calls still work and
  recordings are still stored, only the spool copy or expired files stay.
- What the store must accept. The upload is a single PUT, at any size, signed
  with the file's SHA-256 in `X-Amz-Content-Sha256`. It is the same request on
  HTTP and HTTPS: the client library would otherwise stream the body as
  `aws-chunked` over HTTP (some S3-compatible stores answer "Aws
  MultiChunkedEncoding is not supported.") and send an unsigned payload over
  HTTPS. There is no multipart upload. Playback, the direct-upload
  confirmation and retention need GET, HEAD and DELETE on the bucket.
- Proof, not assumption. With a spool, the application uploads, reads back and
  deletes a probe object under `_aicc/selfcheck/` at every start and logs an
  ERROR ("recording storage self-check failed: recordings will not be stored")
  if the store refuses it; calls still work. `aicc doctor` runs the same probe
  as `recording_storage` (`RECORDING_UPLOAD_FAILED`).
- **A file left in the spool is a recording that could not be booked.** On the
  hangup the application uploads the file and writes the recording's row; the
  local copy goes only after the row exists. If either step fails, the log says
  `recording not ingested` (or `could not book the recording`) with the call id,
  the key and the reason, and `aicc_recording_ingest_failures_total{reason}`
  counts it (`MISSING`, `PERMISSION`, `TIMEOUT`, `STORE`, `LEDGER`). A call that
  never started recording is not an error and is not counted.
- The application retries on its own: every minute it looks at the spool
  (or, on the filesystem backend, at the files of today and yesterday) for
  recordings older than five minutes with no row, backs off from one minute to
  an hour between attempts for the same file, and gives up after ten attempts,
  logging one ERROR that says the retries are exhausted. A file that is still
  unbooked after a pass is counted in `aicc_recording_spool_unbooked`. A
  recording the sweep books is logged as `recording booked from the spool`.
- To ingest by hand, fix the cause the log names (credentials, the endpoint,
  the database), then restart the application: it forgets the attempt counts
  and retries every file in the spool from scratch. Leave the files in place;
  deleting one deletes the recording.

## Several hosts on one database

Several hosts can share one PostgreSQL database. Each host runs one application
and its own switch; together they have one set of agents, queues, contacts,
call records and reports. A call belongs to the host whose switch carries it.
An agent belongs to none: a queue on any switch can ring any agent.

```text
phones, carriers ── edge (SBC) ──┬── host 1: switch + application ──┐
                                 └── host 2: switch + application ──┼── PostgreSQL
browsers, API clients ── front proxy ── every application           └── S3 store
```

The parts that are not in this stack, all of them required:

- **A PostgreSQL 18 server** that every host reaches, in place of the bundled
  container.
- **An S3-compatible store** for the recordings ([Recordings](#recordings)),
  with the bucket already created. The application refuses to start with an
  instance id and `AICC_RECORDING_BACKEND=FS`.
- **An edge** that phones and carriers come in through. A phone registers
  through it, never on a switch's own WebSocket port, because only then can
  every switch ring it. FreeSBC does this: list every switch in its
  `edge.switch`
  ([Multiple switches](https://github.com/rasonyang/freesbc/blob/main/docs/edge.md#multiple-switches-edgeswitch)).
  It drops requests from a switch that is not listed. The rest of its
  configuration is as in [the single-host guide](single-host-sbc.md).
- **A front proxy** that API clients and browsers go through
  ([what it must do](#what-the-front-proxy-must-do)). The applications do not
  talk to each other.

The hosts run Linux and use the [manual install](#manual-install-with-compose);
the one-line installer sets up a single host with the bundled database.

### Set it up

**1. Create the databases, before any host starts.** `aicc_fs` holds the
switches' queue and registration tables. A switch does not start without it.

```sql
CREATE ROLE aicc LOGIN CREATEROLE PASSWORD '<POSTGRES_PASSWORD>';
CREATE DATABASE aicc OWNER aicc;
CREATE DATABASE aicc_fs OWNER aicc;
```

`CREATEROLE` is for the `lua-role` job, which creates `aicc_lua`, the role the
switches read with.

**2. On every host, get the stack** as in [Quick start](#quick-start), step 1,
with the same release tag everywhere, and save this beside `docker-compose.yml`
as `compose.cluster.yml`:

```yaml
services:
  postgres: !reset null
  aicc:
    depends_on: !reset null
    environment:
      AICC_DATABASE_URL: "host=${DB_HOST:?} port=5432 dbname=aicc user=aicc password='${POSTGRES_PASSWORD:?}'"
      AICC_INSTANCE_ID: ${INSTANCE_ID:?}
  lua-role:
    depends_on: !override
      aicc:
        condition: service_started
    extra_hosts: ["postgres:${DB_HOST:?}"]
  freeswitch:
    environment:
      AICC_LUA_DSN: "pgsql://host=${DB_HOST:?} dbname=aicc user=aicc_lua password='${LUA_PASSWORD:?}'"
      AICC_CC_DSN: &fs "pgsql://host=${DB_HOST:?} dbname=aicc_fs user=aicc password='${POSTGRES_PASSWORD:?}'"
      FS_CALLCENTER_DSN: *fs
      # One registration table for every switch.
      FS_SOFIA_INTERNAL_DSN: *fs
      FS_CALLCENTER_INSTANCE_ID: ${INSTANCE_ID:?}
```

The switch uses TLS to the database when the server offers it, and clear text
when it does not. To require TLS, add one of these inside the quotes of both
`pgsql://` DSNs:

- `sslmode=require` encrypts, and does not check who answers.
- `sslmode=verify-full sslrootcert=/etc/aicc/db-ca.crt` also checks that the
  server's certificate comes from that CA and carries `DB_HOST`. Save the CA
  certificate as `db-ca.crt` beside `docker-compose.yml`, readable by everyone
  (`chmod 644`), and mount it under `freeswitch:` in `compose.cluster.yml`:

  ```yaml
      volumes:
        - ./db-ca.crt:/etc/aicc/db-ca.crt:ro
  ```

**3. Write `.env` on every host.** These lines are the host's own:

```ini
FS_EXTERNAL_IP=192.0.2.11
FS_LOCAL_IP=192.0.2.11
HTTP_BIND=192.0.2.11
INSTANCE_ID=sw1
```

- The three addresses are the host's own, on the network it shares with the
  edge, the front proxy and the database.
- `INSTANCE_ID` names the application and its switch: lower-case letters,
  digits, `_` and `-`, at most 64. No two hosts share one; a second application
  with an id in use refuses to start. Do not change it later.

Everything else is the same on every host, except the
[limits counted per host](#limits-counted-per-host). **Nothing compares it
between hosts:**

```ini
COMPOSE_FILE=docker-compose.yml:compose.linux.yml:compose.cluster.yml
AICC_IMAGE=rasonyang/ai-native-callcenter:<tag>
AICC_FS_IMAGE=rasonyang/freeswitch-aicc:<tag>
DB_HOST=192.0.2.20
POSTGRES_PASSWORD=<the password of step 1>
LUA_PASSWORD=<a password>
ESL_PASSWORD=<a password>
AICC_SEED=
AICC_SEED_PASSWORD=<a password>
SWITCH_DOMAIN=cc.example.com
SIP_WSS_URL=wss://<the edge>:7443/
AICC_SECURE_COOKIES=true
AICC_RECORDING_BACKEND=S3
AICC_S3_ENDPOINT=<host>:<port>
AICC_S3_ACCESS_KEY=<key>
AICC_S3_SECRET_KEY=<secret>
AICC_S3_BUCKET=aicc-recordings
AICC_S3_SSL=true
AICC_PROVIDER=openai
OPENAI_API_KEY=<key>
```

- `DB_HOST` is an IP address, because `extra_hosts` takes nothing else. For a
  database that has only a name, write the name into the DSNs and its address
  into `extra_hosts`.
- `SWITCH_DOMAIN` is the domain phones register under. With another one on one
  host, that switch does not find the phones and its queues ring nobody.
- `AICC_SEED` is empty: unset, it is `demo`.
- `AICC_SEED_PASSWORD` is needed with an empty seed too. The switch itself has
  18 SIP accounts, the simulated customers of the [demo data](#demo-data), and
  this is their password. Unset, it is the published `aicc@123`, and anyone who
  reaches the edge can register as one of them.
- The provider, `AICC_TIME_ZONE`, `AICC_DEFAULT_COUNTRY_CODE`,
  `AICC_OUTBOUND_HOURS`, `AICC_CAMPAIGN_FREQUENCY_WINDOW`,
  `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` and the trunk
  ([carrier.md](carrier.md)) are the same too. With different values, two hosts
  decide differently about the same contact.

**4. Start every host**, in any order or together: `docker compose up -d`. One
application applies the migrations and the others wait for it. A switch that
shows `Restarting` cannot log in to its databases yet
([Quick start](#quick-start), step 4). Create the first administrator on one
host:

```sh
docker compose exec aicc aicc useradd -username admin -password '<password>' -role ADMIN
```

**5. Check every host.** `curl -s http://127.0.0.1:9090/readyz` says
`switch: up`. There is no `postgres` service here: where this guide uses
`docker compose exec postgres psql`, run `psql` against the server.

### Move a single host to this layout

Its database and its recordings move with it. Do this after step 1, before any
host starts on the new database:

1. On the old host, still with its old `.env`, stop the calls, write the
   database to a file and take the stack down. The volumes stay.

   ```sh
   docker compose stop aicc freeswitch
   docker compose exec -T postgres pg_dump -U aicc --no-owner --no-acl aicc > aicc.sql
   docker compose down
   ```

2. Load the file into the new, empty database:

   ```sh
   psql -h <DB_HOST> -U aicc -d aicc -v ON_ERROR_STOP=1 -f aicc.sql
   ```

3. **If the host kept its recordings on its own disk
   (`AICC_RECORDING_BACKEND=FS`, the default), copy them into the bucket before
   it starts with `S3`.** They are in the volume `aicc_recordings`
   (`docker volume inspect aicc_recordings` shows where), as
   `YYYY/MM/DD/<call id>.wav`. The object's key is that same path, with nothing
   before it. Compare the number of files with the number of objects.

   With `S3` the application takes this volume for its upload buffer: within
   minutes of the start it deletes every file whose recording is in the
   database, **without uploading it**. A recording that was not copied is lost,
   and playing it answers `404`.
4. Go on with steps 2 to 5, without creating the first administrator: the
   accounts came with the database. Accounts and extensions keep their
   passwords, whatever `AICC_SEED_PASSWORD` says now: change any that still has
   the published `aicc@123`.
5. A campaign that was running before `INSTANCE_ID` was set is dialled by
   nobody. Pause it and resume it once.

### What the front proxy must do

- Send an operation on a call to the application whose switch carries it. The
  others answer `404 CALL_NOT_FOUND`.
- Keep a `callId` of `POST /calls` on one application, from the request until
  the call's record exists. Until then another one would dial it again.
- Hold one event stream (`GET /events`) per application and distribute the
  events to its clients, **to each client only what its own identity would
  receive** ([Who receives what](../docs/events.md#who-receives-what)). A stream
  opened with `calls:read:all` carries the events of every agent and every call,
  and the application cannot filter them for the proxy's clients. An application
  answers a `Last-Event-ID` that another
  one issued with `SYSTEM_RESET`.
- Merge what each application answers about its own calls only: `GET /calls`,
  `GET /calls/waiting`, `GET /calls/mine`, and whether an agent is on a call:
  `isOnCall`, `currentCallId` and `availability` in `GET /agents`,
  `availability` in `GET /agent/presence`.
- Choose the application for a campaign's start and resume, and send that
  campaign's other requests to the same one. **The application that serves the
  start or the last resume dials the campaign.** To move a campaign, pause it
  and resume it through another application; this works when the first one is
  gone.
- After a queue is created, changed or deleted, and when an application comes
  back, call `POST /queues/reload` on every other application, or on the one
  that came back. It needs an API key with the scope `queues:reload` and nothing
  else.
- After a queue is deleted or disabled, call it on **every** application, the
  one that served the change too. A switch keeps the queue while a caller waits
  in it, the answer names it in `kept`, and nothing retries. Call it again on
  that application until `kept` is empty.

It is also the TLS and cookie proxy of the
[production checklist](production-checklist.md).

### Limits counted per host

Each application counts these on its own, so two hosts together can use twice
what you set:

| Limit | Set it to |
|---|---|
| Calls ringing at once for campaigns: `AICC_OUTBOUND_MAX_RINGING` (default 100) | Each host's share, in its `.env` |
| The provider's quota: `AICC_PROVIDER_SESSION_LIMIT` and `AICC_PROVIDER_TOKEN_LIMIT`, or their `_RPM` forms. Some providers have a default (`.env.example`) | Each host's share, in its `.env` |
| A number's outbound lines: `maxOutboundChannels` | One stored value that every host applies: the number's lines divided by the hosts that dial from it |

The shares may differ between hosts. Together they must not pass the total.

### Take a host out of service

For maintenance, a restart or a changed setting. This is not a way to
[upgrade](#upgrading).

1. Pause the host's campaigns and resume them through another application.
2. Take its switch out of the edge's pool:
   `freesbc switch delete <ip:port> --apply`. New calls go to the other hosts.
   Calls that are up go on, but this switch can no longer ring a phone through
   the edge: a caller still in its queues, or handed over by the bot, reaches
   no agent. Choose a moment when nobody is waiting.
3. Wait until its calls have ended, then `docker compose down`.
4. To bring it back: `docker compose up -d`, wait until `/readyz` says
   `switch: up`, call `POST /queues/reload` on it, and add the switch to the pool
   again (`freesbc switch add <ip:port> --apply`).

A phone that registered through this host stays reachable from the others.

### When a host dies

Its calls end. Take its switch out of the edge's pool, because the edge goes on
trying it, and pause and resume its campaigns through another application.

An agent who was in a queue call on that switch stays `In a queue call` and gets
no queue calls. Release them by hand on any other host, with the switch's
command line (`docker compose exec freeswitch fs_cli -P 18021 -p <ESL_PASSWORD>`):

```text
callcenter_config agent list
callcenter_config agent set state <agent> Waiting
callcenter_config tier set state <queue> <agent> Ready
```

The third command is for each of the agent's queues
(`callcenter_config tier list`). Starting a switch on this database releases
them too.

An agent who was in **any** call on that host, not only a queue call, cannot
sign out: `409 AGENT_ON_CALL` from every application, also after the commands
above. This ends when the host is back, or when a supervisor signs the agent out
with `POST /agents/{agentId}/force-logout` on any other host (scope
`agent:manage`). The agent can then sign in again.

## Upgrading

An install made by the one-line installer upgrades with `--upgrade`
([Running it again](#install-with-one-command)). For a manual install, first
back up the database, while the old release still runs: migrations are
forward-only, so this file is the only way back. If the command fails or the
file is empty, stop here.

```sh
(umask 077; docker compose exec -T postgres pg_dump -U aicc -Fc aicc > ~/aicc-before-<tag>.dump) && ls -l ~/aicc-before-<tag>.dump
```

[Several hosts on one database](#several-hosts-on-one-database) have no
`postgres` service. There, back up once, before `docker compose down` on the
hosts, with a `pg_dump` of the server's version or newer:

```sh
(umask 077; pg_dump -h <DB_HOST> -U aicc -Fc aicc > ~/aicc-before-<tag>.dump) && ls -l ~/aicc-before-<tag>.dump
```

Then move the checkout to the new release tag, because compose mounts files
from it:

```sh
git fetch --depth 1 origin tag <tag> && git checkout <tag>
```

- Published images: change `AICC_IMAGE` and `AICC_FS_IMAGE` to the same tag,
  then `docker compose pull --policy missing && docker compose up -d`. The pull
  skips every image already on the host, so `postgres:18` stays as it is. To
  move to a newer PostgreSQL 18 image, run
  `docker compose pull --policy always postgres && docker compose up -d`, which
  restarts the database.
- Built from the checkout: `docker compose up -d --build`.

A stack with a carrier ([carrier.md](carrier.md)) keeps it through `--upgrade`:
the installer leaves `compose.carrier.yml` in `COMPOSE_FILE`, the `PSTN_GATEWAY_*`
lines of `.env` and the operator's files in `carrier/` as they are.

Migrations run at startup and are forward-only. Applications that start together
take turns, so one of them migrates. Without `AICC_INSTANCE_ID`, a second
application on the same database refuses to start.

[Several hosts on one database](#several-hosts-on-one-database) are upgraded
together, for a patch release too: `docker compose down` on every host, which
ends every live call, then the new tag and `docker compose up -d` on every host.
An application older than the database's schema refuses to start, but one that is
still running when another migrates keeps running until its next restart.

[freeswitch/README.md](../freeswitch/README.md) covers installing the switch by
hand instead of pulling it.

## Troubleshooting

- **Calls were recorded but do not show a recording.** Look for
  `recording not ingested` or `could not book the recording` in
  `docker compose logs aicc`, and for files still under the spool directory
  (`recordings/YYYY/MM/DD/`). They are retried every minute; see
  [Recordings](#recordings) for what the metrics say and how to re-run them.
- **`could not remove the spool copy of a booked recording; the sweep retries`
  (S3 with a spool).** The recording is uploaded and booked; only the local
  copy stays, and the volume grows with every call. The log line names both
  causes: the application's own removal is refused (expected, see
  [Recordings](#recordings)) and the switch's was too or never answered. Run
  `aicc doctor`: `RECORDING_SPOOL_NOT_CLEARABLE` means the switch image has no
  `aicc_spool.lua` (pull the switch image of the application's tag) or the
  switch cannot remove in its recordings directory;
  `RECORDING_SPOOL_NOT_SHARED` means the switch and the application are not
  looking at the same directory. Files already left behind are removed by the
  same sweep once it works, and by hand otherwise.
- **Retention leaves expired recordings on disk (`cannot delete a recording's
  audio`).** On the filesystem backend the application removes the file itself
  first and, when the compose stack's read-only mount or the switch's 0750
  directories refuse it, asks the switch through `aicc_spool.lua`; a failure
  names both the application's and the switch's cause. The row stays live and
  the next sweep retries it. Run `aicc doctor`.
- **A call to a bot number only plays hold music.** The bot session did not
  start, and the caller went to the number's fallback queue with nobody
  staffed. Find the reason with
  `docker compose logs aicc | grep -E 'could not run|conversation failed'`.
- **The bot answers but the caller never hears the greeting.** The carrier's
  media path opened after the greeting was spoken. The application logs
  `first bot audio queued before the first inbound packet` with
  `answerToFirstAudioMs`, and `first media` with `answerToFirstMediaMs` once
  media arrives (`aicc_bot_first_media_ms`, `aicc_bot_first_audio_ms{before_media}`).
  Compare `answerToFirstAudioMs` with `answerToFirstMediaMs` from the `first
  media` line: a short gap is normal, and media that opens after the greeting
  has played is the fault described here. Set `AICC_BOT_GREETING_MEDIA_WAIT`
  (`0` waits for the first inbound RTP however long, `3s` waits for it or
  3 s) so the greeting is asked for only after media has started; unset keeps
  the greeting immediate.
- **Every AI call fails with `i/o timeout` or `context deadline exceeded`
  while `aicc doctor` passes now and then.** The session with the provider
  opens in two steps (the dial and upgrade, then the provider confirming it),
  each with 3 s, and a slow route to the provider (a proxy, a distant region)
  can use all of it. `aicc doctor`'s `provider_session` reports both steps
  against that per-step budget and warns (`PROVIDER_SESSION_SLOW`) when either
  step takes more than half of its budget, naming which step was slow; the log
  line `provider session did not open within its budget` names it. Fix the
  route, or set `AICC_PROVIDER_DIAL_TIMEOUT` (1s to 15s, each step): every bot
  call can wait up to twice that long, in silence, for the provider before the
  greeting.
- **A silent caller is prompted too soon or too late.** The dead-air timeout
  (the wait after the bot's last word before the flow gets `NO_INPUT`) is 8 s by
  default; set `AICC_BOT_NO_INPUT_TIMEOUT` (2s to 60s) to change it. The log
  line `dead air` shows it as `afterMs`.
- **A call is hung up in silence.** A bot call in which neither side has been
  audible for `AICC_BOT_SILENCE_LIMIT` (30s by default) is ended with
  `hangupCause=SILENCE_LIMIT` and is not counted as contained. The bot played
  no audio and the caller said nothing and pressed nothing, whatever the flow
  does: look at the provider's turns (`aicc_bot_silence_limit_calls_total` by
  provider). Unset, it is 30s, or `AICC_BOT_NO_INPUT_TIMEOUT` plus 22s when
  that is longer. A value you set must be longer than
  `AICC_BOT_NO_INPUT_TIMEOUT` plus 10s and shorter than
  `AICC_BOT_MAX_CALL_DURATION`; there is no off.
- **AI calls are wrapped up after five minutes.** That is the default
  `AICC_BOT_MAX_CALL_DURATION` (300s), the most a bot serves one call, and
  the limit of a flow that sets no `maxDurationSec`. Raise the setting (60s to
  3600s) and set the flow's `maxDurationSec` up to it. The log line
  `ai conversation started` shows the limit a call runs with as `maxDuration`.
- **A call ends by itself after an hour with an agent, or a minute after
  `AICC_BOT_MAX_CALL_DURATION` with a bot.** The switch ends every call at the deployment's maximum, even
  when the application cannot: 60 s after `AICC_BOT_MAX_CALL_DURATION` while a
  bot serves it, `AICC_AGENT_MAX_CALL_DURATION` (default 3600s, up to 86400s)
  from the first queue entry, or from the agent's answer on a call the agent
  placed. The application logs `the switch ended a call at the deployment's
  maximum call duration` with the `callId` and the `side` (`BOT` or `AGENT`) and
  counts it in `aicc_call_max_duration_kills_total`; the call's `hangupCause` is
  `MAX_CALL_DURATION` when it was with a person. A `BOT` one means the
  application's own ending did not run: read that call's log. For agent calls
  that legitimately run longer, raise `AICC_AGENT_MAX_CALL_DURATION`; the
  application gives the switch the new value when it next connects to it.
- **The bot speaks, then about 5 s later the call goes to a queue.** The
  caller's audio does not reach the switch, so the bot leg receives no media
  and ends. The application logs `media went dead` (media that was flowing
  stopped; `AICC_BOT_RTP_DEAD_TIMEOUT`) or, if no packet ever arrived,
  `media never started` after `AICC_BOT_FIRST_MEDIA_TIMEOUT` (30 s); the switch logs
  `aicc_inbound: bot leg vanished` and transfers the caller to the number's
  fallback queue. Check, in order
  (`docker compose exec freeswitch fs_cli -P 18021 -p aicc@123`):
  1. The `c=` line in the SDP of the switch's `200 OK` to the phone must be an
     address the phone can reach, normally `FS_EXTERNAL_IP`. In an interactive
     `fs_cli`, run `sofia profile internal siptrace on`, place the call, read
     the `200 OK` it prints, then `sofia profile internal siptrace off`. A
     container address (`10.130.x.x`) there means the internal profile treats
     the phone as local: its `local-network-acl` must be `aicc_sip_local`
     (`conf/sip_profiles/internal.xml` in the switch image).
  2. `FS_EXTERNAL_IP` is the address the phone dials.
  3. The `RTP_START`–`RTP_END` UDP range reaches the switch: open in the
     firewall on a Linux host; on a Mac, see
     [Running on macOS](#running-on-macos).

  In `sofia status profile internal reg`, a Docker gateway address as the
  phone's `IP` (`10.130.0.1` by default) means the runtime forwards the port
  through its own proxy. It is expected on Docker Desktop and is not by itself
  a fault.
- **A softphone registers but hears nothing.** Same cause in the other
  direction: the switch's media does not reach the phone, or the phone drops
  it. Check the same things as above.
- **A browser phone answers and the call ends at once with
  `INCOMPATIBLE_DESTINATION`.** If the switch logs `NO candidate ACL defined,
  Defaulting to wan.auto` and then `no suitable candidates found`, its internal
  profile has no `apply-candidate-acl` and refuses the phone's private
  addresses. The phone then works only while it can reach a STUN server.
  Upgrade the switch image, or on a switch with a configuration of its own add
  `<param name="apply-candidate-acl" value="any_v4.auto"/>` to
  `conf/sip_profiles/internal.xml` and restart the switch.
- **`… API_KEY is not set` in the logs.** The key is not in the container's
  environment. Put it in `deploy/.env` and run `docker compose up -d`
  (`restart` is not enough).
- **Calls fail with `DESTINATION_OUT_OF_ORDER`, or the callee answers, hears
  silence and is dropped, when many calls are up.** The switch ran out of RTP
  ports (`No audio RTP ports available!` in its log). Look for the ERROR
  `switch out of RTP ports` in the application's log, the counter
  `aicc_switch_rtp_ports_exhausted_total`, and `aicc doctor`'s
  `switch_rtp_range`. On an AI outbound call the callee leg can take the last
  port and answer, then the bot leg fails; the CDR reads `ANSWERED`,
  `DESTINATION_OUT_OF_ORDER`, `billSec` 0. Widen `RTP_START`/`RTP_END` (and
  publish the same range), see [Ports and firewall](#ports-and-firewall).
- **A `401` or a failed handshake.** The provider rejected the key: it is wrong,
  or not enabled for the realtime model shown in the `voice provider selected`
  log line.

## More

- [chrome-policy.md](chrome-policy.md): install the browser phone and grant
  its permissions on a managed fleet, instead of the onboarding card.
- [carrier.md](carrier.md): replace the simulated public network with your own
  trunk.
- [production-checklist.md](production-checklist.md): passwords, demo data, TLS
  and firewalling before the stack faces anyone.
- [single-host-sbc.md](single-host-sbc.md): the stack and FreeSBC on one cloud
  host, with the switch on loopback.
