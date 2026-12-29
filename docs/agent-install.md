# Install AICC — instructions for a coding agent

This document tells a coding agent (Claude Code, Pi, OpenCode) how to
install the AI Native Call Center on the person's machine with its one-line
installer, verify the result and hand over a working deployment. Work it top
to bottom. Every choice the installer needs is a question for the person —
asked once, with its default — never a guess and never a value invented to
keep moving. When something outside the install has to change (a port, the
firewall, Docker), that is the person's decision to make, not yours: see
[When to stop and ask](#when-to-stop-and-ask).

## What the installer does

`deploy/install.sh`, fetched from a release. It checks the host first and a
failed check stops it before anything is written or started, prints
`FAIL <tag>` with a `fix:` line for each; then it downloads the release's
deploy bundle and verifies its checksum, writes `.env` with generated
secrets, starts the published container images (PostgreSQL, FreeSWITCH, the
application) and finishes by running `aicc doctor` inside the stack. POSIX
sh, run through `curl | sh`.

- **Linux:** installs into `/opt/aicc`, as root. Every command goes through
  `sudo`, and `.env` is root-owned mode 0600.
- **macOS:** installs into `~/.aicc`, as the person — it refuses to run as
  root. Needs Docker Desktop or Colima (with the `grpc` port forwarder).

The script to run is `releases/latest/download/install.sh` for the latest
full release, or `releases/download/<tag>/install.sh` for a specific one:

```text
https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh
```

## 1. Preflight — `--check`, changes nothing

Run the checks before asking anything; their results shape the questions.

```sh
# Linux
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh -s -- --check

# macOS
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh -s -- --check
```

`Preflight passed. Nothing was changed.` means the host is ready. When
`--install-docker` installed Docker Engine during the check, the line says so
instead: `Preflight passed. Docker Engine was installed
(/opt/aicc/get-docker.sh); nothing else was changed.` A `FAIL`
line names a stable tag and its `fix:` — most are answered by
[Failures](#failures). The preflight's address check also prints the LAN
address it inferred (`PASS address 192.168.x.y (inferred 192.168.x.y)`); you
need that line for the address question below.

**Docker Hub.** The images are published on Docker Hub. Check whether this
host reaches it, without asking:

```sh
curl -sS -m 10 -o /dev/null -w '%{http_code}\n' https://registry-1.docker.io/v2/
```

`401` means it answers; a timeout or a reset means it does not. When it does
not, the images come through the DaoCloud mirror, `https://docker.m.daocloud.io`:
the published images, unchanged
([A host that cannot reach Docker Hub](../deploy/README.md#a-host-that-cannot-reach-docker-hub)).
You propose it in question 6 below, and the person only confirms.

## 2. Ask the person — each question once, with its default

Ask these together, not one per message, and wait for the answers. If your
tool cannot put a question to the person (a question prompt that is
cancelled, a non-interactive run that tells you to assume), ask in your reply
and stop there: never answer a question for the person, and never choose the
provider, the address or the demo data yourself.

1. **Voice provider** — `--provider openai|grok|qwen|gateway|doubao|gemini|none`.
   No default; the first install chooses, and a rerun keeps what `.env` names
   unless `--provider` names another one, which switches the install.
   `qwen` or `doubao` inside mainland China, `openai`, `grok` or `gemini`
   elsewhere, `gateway` for the person's own Realtime gateway (which also
   needs `AICC_PROVIDER_ENDPOINT=ws://…` or `wss://…` exported the same way
   the key is), `none` for no bot — the human path works, no key is needed and calls
   to the bot numbers go to their queues.
2. **The external address** — `--external-ip`. Default: the address the
   preflight inferred. It must be one of *this host's own* addresses: its LAN
   address, or a loopback an edge SBC on this host forwards to (e.g.
   `127.0.0.2`). A NAT's address or another machine's is refused
   (`PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST`). **Before asking, run the check in
   [Host on the public network](#host-on-the-public-network)**: on an exposed
   host this question is replaced by that section's. Otherwise ask the person
   to confirm the inferred address; when the host has several, or a VPN/TUN
   proxy is in play, ask which one phones on the LAN reach.
3. **Demo data** — default yes: the demo seed installs a team, two queues,
   published bilingual flows, a week of history and the `admin` account.
   `--no-demo` seeds nothing — the right answer for production, and it means
   that in step 5 the person creates the first administrator with `aicc useradd`
   (or you issue the first API key with `aicc apikey create` for a headless
   deployment).
4. **Docker (Linux only)** — if `command -v docker` failed in the preflight:
   may the agent install Docker Engine? `--install-docker` downloads
   get.docker.com and runs it as root; the downloaded script stays at
   `/opt/aicc/get-docker.sh` for the person to read first. If not, the person
   installs Docker themselves and you start over at `--check`.
   On macOS a missing or unsuitable runtime is the person's to install
   (Docker Desktop, or `brew install colima docker docker-compose` and
   `colima start --port-forwarder grpc --cpu 4 --memory 4`).
5. **sudo (Linux only)** — can the person sudo on this host, and will they be
   present to type a password if `sudo` asks? The whole install runs as
   `sudo sh`; if `sudo -n true` fails and the person cannot type a password
   where you run commands, they must run the install line themselves — your
   job narrows to handing them the exact line and reading the result.
6. **The registry mirror** — only when Docker Hub did not answer in the
   preflight. Do not ask the person to find a mirror; propose this one and
   ask them to confirm: "Docker Hub does not answer from this host. I will
   pull the published images through the DaoCloud mirror
   (`https://docker.m.daocloud.io`), set in `/etc/docker/daemon.json`; Docker
   restarts once. OK?" Default yes. If Docker already runs containers that
   are not this install's (`docker ps`), name them: they restart with it. A
   no leaves the registry to the person ([Failures](#failures)).

## 3. The provider key — never through the conversation

The key must reach the installer without ever appearing in a message, on a
command line (it would land in the transcript and in `ps`), in a file you
write or read, or in a log. There are two sanctioned channels; choose per
tool and say which you are using.

1. **The person puts it in the provider's variable first** (preferred).
   The variable is the vendor's own, never an `AICC_*` setting:

   | Provider | Variable |
   |---|---|
   | `openai` | `OPENAI_API_KEY` |
   | `grok` | `XAI_API_KEY` |
   | `qwen` | `ALIYUN_API_KEY` |
   | `doubao` | `DOUBAO_API_KEY` |
   | `gemini` | `GEMINI_API_KEY` |
   | `gateway` | `REALTIME_API_KEY` |

   Your commands inherit only what the tool itself was started with, so the
   reliable way is for the person to export the variable in their own
   terminal and start the tool from that shell. A command run from inside the
   session (the `!` prefix) does not carry an export into your next command:
   each command is a fresh shell. Check that the variable reached you without
   ever printing the value: `[ -n "$ALIYUN_API_KEY" ] && echo set`. If it did
   not, ask them to write the export line into a file you may source but
   never open or print — they create it
   (`umask 077; printf 'export ALIYUN_API_KEY=%s\n' '<key>' > /tmp/aicc-key.env`),
   you source it inside the same command as the install and delete it when
   the run ends.

   Per tool:

   - **Claude Code, Pi:** your shell commands run as children of the tool and
     inherit the environment it was started with. Start the tool after the
     export.
   - **OpenCode:** by default its sessions run their tools in a shared
     background service for the user (`opencode service`), not in the
     terminal that launched the client. A service that was already running
     when the person exported the variable keeps its old environment and
     your commands will not see the key. Have the person run
     `opencode --standalone` from the shell that holds the variable (a
     private server that inherits it), or `opencode service stop` and start
     OpenCode again from that shell. Do not store the key with `opencode
     service set`: it would be written to the service's configuration file.
2. **The installer's hidden prompt.** When the person can be at the terminal
   for the run — the tool hands over mid-command, or the person pastes the
   install line into their own shell — omit `--yes` and pass every other
   answer as a flag. The only prompt left is the provider's variable, such as
   `ALIYUN_API_KEY (input hidden)`, which reads `/dev/tty` and echoes nothing. An install with
   `--install-docker` also asks them to confirm running get.docker.com.

   If neither channel works for your tool, hand the person the full install
   line to run in their own terminal; you still own preflight, the questions
   and verification.

On Linux the key survives `sudo` only when it is exported *and* named:
`sudo --preserve-env=ALIYUN_API_KEY sh`. Plain `sudo sh` drops it, and
`sudo -E` is not reliable (sudo-rs ignores it); either way the installer
stops with `no key for <provider>` and prints the `--preserve-env` form to
use. `gateway` needs both names: `--preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT`.

Never: ask the person to paste the key into the conversation; pass it as an
argument; write it into a file of your own; echo, grep or log it, or print
anything derived from it (its length, its first characters). The installer
writes it into `.env` itself, mode 0600; the one way you replace one is
`--provider` with the new key exported, as
[Upgrade and remove](#7-upgrade-and-remove) says.

## 4. Install — non-interactively

With the answers as flags, `--yes` accepts confirmations and fails on a
missing value rather than prompting:

```sh
# Linux — --preserve-env keeps the exported provider key
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo --preserve-env=ALIYUN_API_KEY sh -s -- --provider qwen --external-ip 192.168.1.20 --yes

# macOS
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh -s -- --provider openai --yes
```

`--provider none` needs no key. Add `--no-demo` when the person declined the demo data, and `--install-docker`
only after they agreed to it. The run ends with `aicc doctor` inside the
stack, then `The call center is running.` and `Installed <tag> in <dir>` —
the run that completes the first install also prints the admin password once
(a run that fails before that, on the image pull for example, leaves it to the
next run).

With the mirror confirmed (question 6), set it after Docker is installed and
before the run that pulls the images. When Docker is missing, install it
first: the preflight installs it when given `--install-docker`
(`… | sudo sh -s -- --check --install-docker --yes`). Then:

```sh
sudo mkdir -p /etc/docker
sudo test -e /etc/docker/daemon.json || echo '{"registry-mirrors": ["https://docker.m.daocloud.io"]}' | sudo tee /etc/docker/daemon.json
sudo systemctl restart docker
sudo docker info --format '{{.RegistryConfig.Mirrors}}'   # [https://docker.m.daocloud.io/]
```

If `/etc/docker/daemon.json` already exists, add the `registry-mirrors` key
and keep every other key; if it already names a mirror, leave it. The
preflight still reads each image's manifest from Docker Hub itself, so it
waits about a minute and a half and prints one warning per image; on this
host those warnings are expected.

## 5. Verify

The installer already ran `aicc doctor --wait 5m`. There is no `aicc` on the
host and the installer adds no wrapper: the binary lives in the `aicc`
container, so every subcommand runs from the install directory (`/opt/aicc`
on Linux, `~/.aicc` on macOS) through compose. To re-check later (on macOS,
`cd ~/.aicc` and no `sudo`):

```sh
cd /opt/aicc && sudo docker compose exec aicc aicc doctor --host-addrs <ip>
```

The same form runs `aicc useradd`, `aicc apikey create`, `aicc passwd`,
`aicc skill` and `aicc version`. `aicc flowsim` and `aicc flowadd` read their files by path
*inside the container*, which cannot see the host's files, so copy them in
first (the container's `/tmp` is writable by `docker compose cp`; the files
must be world-readable):

```sh
cd /opt/aicc && sudo docker compose cp ./flow.json aicc:/tmp/flow.json     # macOS: no sudo
sudo docker compose cp ./scenarios.json aicc:/tmp/scenarios.json
sudo docker compose exec aicc aicc flowsim -flow /tmp/flow.json -scenario /tmp/scenarios.json
sudo docker compose exec aicc aicc flowadd -file /tmp/flow.json -did <number>
```

`flowsim` needs no database or switch; `flowadd` does, and applies the same
publish rules as the API. Give `docker compose exec` the `-T` flag whenever
its output is redirected or captured.

No `FAIL` line and exit 0 is a pass. Then register the skill (next section)
and hand over: the web interface is `http://<address>:8080` (installed
behind an edge SBC with `--external-ip 127.0.0.2`, it is the TLS proxy that
[deploy/single-host-sbc.md](../deploy/single-host-sbc.md) puts in front of
`127.0.0.1:8080`, at `https://<SWITCH_DOMAIN>` (`sudo grep '^SWITCH_DOMAIN='
/opt/aicc/.env`), not at the address the installer's closing `Web:` line
shows; until that proxy exists, the person reaches it through an SSH
tunnel, `ssh -L 8080:127.0.0.1:8080 <host>`, then `http://localhost:8080`); sign in as
`admin` with `AICC_SEED_PASSWORD` (the run that completed the first install
printed it; afterwards `sudo grep AICC_SEED_PASSWORD /opt/aicc/.env` on Linux, `grep
AICC_SEED_PASSWORD ~/.aicc/.env` on macOS; point the person there and never
repeat the password in your reply); the browser phone is the
[web-sip-phone](https://chromewebstore.google.com/detail/dkhaojcfjdcdpldokeokajkmambkbacp)
extension with the host's address in its Allow Sites; dial `95001` (English)
or `95002` (Chinese) for the bot. A `--no-demo` install has no accounts — hand
the person the command that creates the first administrator, to run in a bash or
zsh terminal of their own. Never ask for the password, choose it or type it, and
do not run the command yourself. It waits at `Admin password:`; the person types
at least 8 characters, which are not shown, and presses Enter. The password
reaches `aicc` on standard input, so it is in no command line, output or
transcript.

Linux:

```sh
cd /opt/aicc && printf 'Admin password: ' && IFS= read -rs PW && echo && printf '%s' "$PW" | sudo docker compose exec -T aicc aicc useradd -username admin -password-stdin -role ADMIN; unset PW
```

macOS:

```sh
cd ~/.aicc && printf 'Admin password: ' && IFS= read -rs PW && echo && printf '%s' "$PW" | docker compose exec -T aicc aicc useradd -username admin -password-stdin -role ADMIN; unset PW
```

For a headless (API-only) deployment, no account is needed: issue the first API
key with `aicc apikey create` (`-scopes` is required, with no default). Because
`-out` writes inside the container, pipe `-json` on the host with `-T` into
`python3` so the secret goes straight to a new mode-0600 file owned by the
person and never appears in stdout or your transcript:

```sh
(cd /opt/aicc && sudo docker compose exec -T aicc aicc apikey create -name bootstrap -scopes keys:manage,config:read,config:write -json) | python3 -c 'import json,os,sys; s=json.load(sys.stdin)["secret"]; fd=os.open(sys.argv[1],os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600); os.write(fd,s.encode()); os.close(fd)' "$HOME/.aicc-bootstrap.key"   # macOS: cd ~/.aicc, no sudo
```

Load the secret from that file inside the command that uses it (never print it);
a bootstrap key with `keys:manage` can issue narrower integration keys through
`POST /api/v1/api-keys` and be revoked through
`POST /api/v1/api-keys/{keyId}/revoke`.

## 6. Register the skill

`aicc skill` prints the SKILL.md embedded in the installed binary, so the
skill always matches the release. Write it where the agent's tool reads
skills — a directory named `aicc` under the tool's user-level skills
directory. The skill is written for the person's account, so use the
person's `$HOME`, not root's under `sudo`:

| Tool | User-level skills directory | Also scans |
|---|---|---|
| Claude Code | `~/.claude/skills/` | |
| Pi | `~/.pi/agent/skills/` | `~/.agents/skills/` |
| OpenCode | `~/.config/opencode/skills/` | `~/.claude/skills/`, `~/.agents/skills/` |

So `~/.agents/skills/aicc/SKILL.md` serves Pi and OpenCode at once, and
`~/.claude/skills/aicc/SKILL.md` serves Claude Code and OpenCode; use the
tool's own directory when only one tool is in play. Each tool's project-level
directories (`.claude/skills/`, `.pi/skills/`, `.opencode/skills/`, and
`.agents/skills/` for Pi and OpenCode) register the skill for one checkout
instead of every project.

```sh
D=~/.claude/skills        # or ~/.pi/agent/skills, ~/.config/opencode/skills, ~/.agents/skills
mkdir -p "$D/aicc"
(cd /opt/aicc && sudo docker compose exec -T aicc aicc skill) > "$D/aicc/SKILL.md"
# macOS: (cd ~/.aicc && docker compose exec -T aicc aicc skill), no sudo
```

The redirect runs in the person's shell, so the file belongs to them, not to
root. `-T` matters: over a PTY the output gains carriage returns, and the
file must be the embedded one byte for byte. On a source checkout the binary
is `bin/aicc skill` directly. A new session picks the skill up (Pi: `/reload`
in a running one); verify the tool lists `aicc` (Pi: `/skill:aicc`; Claude
Code and OpenCode list it among their skills).

## Host on the public network

AICC is installed on a LAN. The switch stays on the LAN and reaches the public
network only through an edge SBC; the installer refuses an `--external-ip` the
host does not own, and this guide keeps that rule. A host that is itself
exposed is therefore guided, never handled: **check before asking for the
address**, and on a hit stop and explain.

**Detect.** The host is exposed when either holds:

- **A public address on an interface.** List the host's addresses (Linux:
  `ip -o addr show scope global`; macOS: `ifconfig | awk '$1=="inet"||$1=="inet6"{print $2}'`)
  and look at each. Private or non-routable, and so not a hit: IPv4 RFC 1918
  (`10/8`, `172.16/12`, `192.168/16`), `100.64/10` (carrier-grade NAT, also
  where VPN overlays live), loopback `127/8`, link-local `169.254/16`;
  IPv6 unique-local `fc00::/7`, link-local `fe80::/10`, `::1`. Any other
  address on an interface that is up is public, with one exception: a
  container or VM bridge (`docker0`, `br-*`, `virbr*`, `utun*`) is not the
  host's own network, so ignore it.
- **A private address behind a cloud provider's 1:1 NAT.** The host cannot see
  this: its NIC shows only the private address. Ask the person: "will
  carriers, phones or browsers outside this network reach this host from the
  internet, through a public IP the provider maps to it?" (A cloud VM's
  console shows a "public IP" or "elastic IP".) Ask; do not guess from the
  provider's name or from the address range, and ask even when the cloud's
  metadata service or an SBC already on the host shows a public address:
  whether the outside reaches the host depends on its security group and on
  the person's plan, which only the person knows.

**Guide, do not install.** On a hit, say that AICC itself is not put on the
public network and that an edge SBC has to sit in front of it, and give the
person the guide's link, written out in your message:
<https://github.com/rasonyang/ai-native-callcenter/blob/main/deploy/single-host-sbc.md>
(FreeSBC on the same host, the switch on a loopback address). Then ask which
way to go:

1. **LAN only for now.** Install with the host's LAN address, as on any other
   host. This is available only if the host has a private address of its own.
   A cloud VM whose NIC carries only a public address has none, and then this
   choice does not exist: say so and offer the second.
2. **With an edge SBC.** Install with the loopback address the SBC forwards
   to, `--external-ip 127.0.0.2`, and leave the SBC itself to the person or
   to the SBC's own setup instructions.

**Never on your own:** install or configure an SBC, open a firewall port, or
bind the switch to a public address. Nothing outside the install changes
without the person's decision.

## 7. Upgrade and remove

- **Upgrade:** the newer release's script with `--upgrade` backs up the
  database to `<dir>/backups/` then moves the install to `--version <tag>`
  (default: the script's own release). Downgrades are refused. Rerunning the
  same release repairs and restarts; it never regenerates a secret and never
  replaces a non-empty key. An upgrade asks nothing the install already
  settled: `.env` keeps the provider, the address and the demo choice, and
  Docker's registry mirror stays as it is. Run the preflight with the same
  flags (`--check --upgrade`). The upgrade ends the calls that are up, and
  "upgrade it" is no yes to that. Ask the person once before it: how many calls
  are up, and what the upgrade notes of every release in between change here
  ([the skill's section on upgrading](https://github.com/rasonyang/ai-native-callcenter/blob/main/skills/aicc/SKILL.md#upgrade)
  has the commands). Then run it with `--yes`; stop and ask only about a check
  that fails. Hand over as [Verify](#5-verify) says: behind an edge SBC the web
  interface is `https://<SWITCH_DOMAIN>`.
- **Changing provider or key:** rerun the installer with `--provider <name>` —
  the same name to fix that provider's key, another one to switch. On a rerun
  `--provider` rewrites `AICC_PROVIDER` in `.env`; with `<name>`'s key exported
  it replaces that provider's key line too, and naming a provider after it
  removes the `AICC_BOT_ENABLED=false` line. The other provider's key line
  stays where it is. A switch also comments out, behind one line naming the
  provider they were set for, the settings that would otherwise follow it:
  `AICC_PROVIDER_ENDPOINT`, `AICC_PROVIDER_MODEL`, `AICC_PROVIDER_TRANSCRIBE_MODEL`
  and the quota overrides (`AICC_PROVIDER_SESSION_LIMIT`, `_SESSION_PERIOD`,
  `_TOKEN_LIMIT`, `_TOKEN_PERIOD`, `_SESSION_RPM`, `_TOKEN_RPM`); the run prints
  their names, never their values, and `AICC_PROVIDER_DIAL_TIMEOUT` and
  `AICC_PROVIDER_BREAKER_COUNT` stay. A switch to `gateway` needs its URL
  exported (`AICC_PROVIDER_ENDPOINT`) or typed: it never reuses the endpoint
  line another provider had. `--provider none` turns the bot off and leaves
  these settings for when it comes back, commented out only if the provider
  that comes back is another one. Without `--provider` a rerun keeps the
  provider `.env` names and never replaces a non-empty key. The person may still
  edit the file themselves (`sudoedit /opt/aicc/.env`, or `~/.aicc/.env` on
  macOS); `docker compose up -d` in `<dir>` re-reads it. The run's `aicc doctor`
  opens a real provider session whenever the provider, its key, its endpoint or
  its model changed since the last run that passed one, so the run itself proves
  the key.
- **Replacing a wrong key:** export the new key where your commands run, then
  rerun the installer with `--provider` naming the provider already in `.env`:
  an explicit `--provider` replaces the key in `.env` with the exported one and
  the run's `provider_session` check opens a session with it, so a wrong value
  fails the run and names the variable. The key is never an argument, never a
  file of yours and never part of the conversation:

  ```sh
  curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo --preserve-env=GEMINI_API_KEY sh -s -- --provider gemini --yes
  ```

  (macOS: no `sudo`.) If the person cannot export it where your commands run,
  they run that line in their own terminal, or edit the line themselves with
  `sudoedit /opt/aicc/.env` and `docker compose up -d`.
- **Uninstall:** `--uninstall` stops and removes the containers and keeps
  the data volumes, `.env` and backups; `--uninstall --purge` also deletes
  them and the install directory. `--yes` answers the purge's confirmation —
  never pass it unless the person explicitly asked for the data to go. The
  purge leaves the container images and the skill you registered; remove
  those too only when the person asked for everything to go, and an image
  only when no other container uses it. The stack's images are the three
  its compose files name — `rasonyang/ai-native-callcenter`,
  `rasonyang/freeswitch-aicc` and `postgres` — at the tags
  `sudo docker compose config --images` prints in the install directory
  before the purge. An image's creation date is when it was built, not when
  this host pulled it.

## Failures

Each `FAIL` line already prints its fix; this table is the context around
running it. One attempted fix per failure — a failure that survives its
documented fix is reported, not retried.

| Symptom | Tag | What to do |
|---|---|---|
| `docker is not installed` | `PREFLIGHT_DOCKER_MISSING` | Linux: ask, then `--install-docker`, or the person installs Docker Engine. macOS: the person installs Docker Desktop or Colima. |
| `could not download https://get.docker.com`, `get-docker.sh failed` | (installer error, with `--install-docker`) | Docker's own servers did not answer. **Stop and ask**, with what failed and the choices: run `--install-docker` once more, or install Docker Engine another way, such as the distribution's packages (`docker.io` and `docker-compose-v2` on Ubuntu, when they are at least Engine 24.0.0 and Compose 2.24.4). The person picks; never fetch get-docker.sh yourself, switch to another package source or retry in a loop on your own. |
| `the docker daemon is not reachable` | `PREFLIGHT_DOCKER_DAEMON_DOWN` | `sudo systemctl start docker` (Linux); open Docker Desktop; `colima start --port-forwarder grpc --cpu 4 --memory 4`. |
| `docker is the snap package` / rootless / too old, compose missing or too old | `PREFLIGHT_DOCKER_SNAP`, `PREFLIGHT_DOCKER_ROOTLESS`, `PREFLIGHT_DOCKER_TOO_OLD`, `PREFLIGHT_COMPOSE_MISSING`, `PREFLIGHT_COMPOSE_TOO_OLD` | The `fix:` line is the fix; every one changes what runs on the person's host — ask before running it. |
| ports are in use | `PREFLIGHT_PORT_IN_USE` | The fix line names the ports; `sudo ss -Hltnup` (Linux) / `lsof -nP -i<spec>` (macOS) names the holder. **Stop:** ask the person before anything that is not this stack is stopped or moved. |
| an address the host does not own | `PREFLIGHT_EXTERNAL_IP_NOT_ON_HOST` | The address must be one of this host's own — ask the person which of its addresses phones reach. The usual cause is a cloud host's public or NAT'd address, which is not on any interface: that is the [public-network case](#host-on-the-public-network). **Stop** and take that section; never work around the check. A moved host also shows `FAIL external_ip` in `aicc doctor`: rerun with `--external-ip <new-ip>`. |
| the registry cannot be reached, or a tag it does not have | `PREFLIGHT_IMAGE_UNAVAILABLE`, `docker compose pull failed` | `no such manifest` is a wrong tag — check `--version`. Any other failure defers to after the pull; a pull that then fails means the host cannot reach the registry. Without the DaoCloud mirror yet, that is [question 6](#2-ask-the-person--each-question-once-with-its-default): propose it, and on the person's yes set it as [Install](#4-install--non-interactively) says and rerun. With it, report the failure; the network (proxy, firewall) is the person's to change. Never fetch the images from another registry or mirror, or retag them, on your own. |
| `no key for <provider>` | (installer error) | The variable was not in the installer's environment: export missing, or `sudo` without `--preserve-env=<NAME>`. Back to [the key channel](#3-the-provider-key--never-through-the-conversation). |
| `aicc doctor` FAIL `provider_key` / `provider_session` | (doctor) | The key in `.env` is wrong, expired or out of quota. A rerun of the installer without `--provider` keeps it; the fix is *Replacing a wrong key* in [Upgrade and remove](#7-upgrade-and-remove). Never ask for the key in chat. |
| an active firewall refuses the stack's ports | `PREFLIGHT_FIREWALL` | The fix line is the rules the stack needs. **Stop:** opening ports changes the person's firewall — present the rule set and let them run or approve it. |
| too few CPUs / memory, Colima forwarder or `--network-address` | `PREFLIGHT_RESOURCES`, `PREFLIGHT_COLIMA_PORT_FORWARDER`, `PREFLIGHT_COLIMA_NETWORK_ADDRESS` | The person's runtime settings to change; the fix line prints the restart command. |
| another `aicc` compose project or a leftover volume | `PREFLIGHT_STACK_COLLISION` | Another install lives here. **Stop:** never `down` or remove a stack or volume that is not this install's; report what holds the name. |

## When AICC itself is at fault

When a failure survives its documented fix, or the installer or the stack
contradicts this guide, offer the person a report to the project. A wrong key,
a busy port or a missing setting is not a defect. Follow
[the skill's section on reporting](https://github.com/rasonyang/ai-native-callcenter/blob/main/skills/aicc/SKILL.md#when-aicc-itself-is-at-fault):
it says what the draft holds, how to submit it, and where a security problem
goes instead. Two rules hold before you have read it:

- **No secret and no personal data in the draft**, and no address or domain of
  the host: `aicc doctor` output and logs carry them.
- **Nothing is submitted before the person has seen the whole text and agreed
  to it.**

## When to stop and ask

- **A host on the public network: stop and ask which way to go** ([the
  section above](#host-on-the-public-network)); never install an SBC, open a
  port or use a public address on your own.
- **Never change the person's network, firewall or another service's ports
  on your own.** A `fix:` line that touches them is a proposal to read back,
  not a command to run.
- **Never stop, kill or uninstall something that is not this install** — a
  process holding a port, another compose project, a volume left by an old
  one.
- **Never let the provider key through the conversation**, a command line, a
  file you write or a log — [the two channels](#3-the-provider-key--never-through-the-conversation)
  exist precisely so it never does. Never print `.env` whole, not even with
  values masked by a pattern (read each setting by its name), and never open
  a file that may hold a secret beyond what this guide does with it: a copy
  or backup of `.env`, another install's files, the key file you source.
  Other commands print the same values. Do not run them, not even into a
  filter: `docker compose config` without `--images` or `--services` (read all
  files `COMPOSE_FILE` in `.env` names instead, the last one wins; the
  installer's have only defaults), `docker inspect` without a `--format` that
  names the one field you need (never `.Config` or `.Config.Env` whole), or
  anything that prints a whole environment, on the host or in a container:
  `env`, `printenv`, `/etc/environment`, `/proc/<pid>/environ`. Masking by name
  does not make their output safe either: `AICC_DATABASE_URL` and every `*_DSN`
  hold a password their name does not show. For the state of the stack use
  `docker compose ps -a`, for one setting `grep '^AICC_PROVIDER=' .env`; to
  check before the install that the provider key is set,
  `[ -n "$ALIYUN_API_KEY" ] && echo set`
  ([section 3](#3-the-provider-key--never-through-the-conversation)).
- **Never fetch the stack's images from anywhere but the registry the
  release names** — no other mirror, proxy or retagged copy — except the
  DaoCloud mirror of question 6, once the person has confirmed it. Any other
  source is the person's choice.
- **Never `--purge` unprompted**, and add `--yes` to it only when the person
  explicitly asked for the data to go: it erases the database, the
  recordings and the install directory.
- **Do not loop a failure.** Run the documented fix once; if the same check
  fails again, report the FAIL line and what was tried — especially
  `provider_session`, whose retries spend real money on the provider.
- **Ask before Docker itself changes** (`--install-docker`, removing a snap,
  switching a rootless daemon back to rootful): it is the person's host, and
  other things may run on it.
