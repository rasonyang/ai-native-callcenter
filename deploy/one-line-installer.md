# One-line installer

On Linux:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh
```

On macOS (Colima or Docker Desktop), drop the `sudo`:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh
```

## What it does

The installer checks the host first, asks for the voice provider and its key,
generates every password into `.env`, starts the published images and checks
the running stack with `aicc doctor`. It then prints the address and the admin
password.

## Choosing the voice provider

The provider is chosen on the first install (`--provider P` or the prompt). A
later run keeps what `.env` names unless `--provider` names another provider,
which switches the install. Its key is the vendor's own environment variable,
not an `AICC_*` setting:

| Provider | Key |
|---|---|
| `openai` | `OPENAI_API_KEY` |
| `grok` | `XAI_API_KEY` |
| `qwen` | `ALIYUN_API_KEY` |
| `gateway` | `REALTIME_API_KEY` and `AICC_PROVIDER_ENDPOINT=ws://…` |
| `doubao` | `DOUBAO_API_KEY` |
| `gemini` | `GEMINI_API_KEY` |

Export the key and pass `--provider` when there is no terminal to prompt at; on
Linux keep the exported key through sudo with `sudo --preserve-env=<KEY_NAME>`;
gateway exports two variables, so both go in the list. It works with both sudo
and sudo-rs, the default sudo on Ubuntu 26.04, which ignores `sudo -E`:

```sh
# Linux
export ALIYUN_API_KEY='<your-key>'
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo --preserve-env=ALIYUN_API_KEY sh -s -- --provider qwen

# Linux, gateway: the key and the Realtime URL
export REALTIME_API_KEY='<your-key>'
export AICC_PROVIDER_ENDPOINT='wss://gateway.example.net/v1/realtime'
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo --preserve-env=REALTIME_API_KEY,AICC_PROVIDER_ENDPOINT sh -s -- --provider gateway

# macOS
export ALIYUN_API_KEY='<your-key>'
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sh -s -- --provider qwen
```

`--provider none` installs with the AI leg off and no key. On a rerun,
`--provider P` switches the install to P: it rewrites `AICC_PROVIDER` in `.env`
and, when P's key variable is exported, replaces the key in `.env` with the
exported one, which is also how a wrong key is fixed. Without `--provider` a
rerun never replaces a non-empty key: it keeps the provider `.env` names and
that provider's key. `--provider none` sets `AICC_BOT_ENABLED=false`, and
naming a provider after it removes that line again. The other provider's key
line stays in `.env`, where the application ignores it.

A switch also sets aside the settings that belong to the provider it leaves.
`AICC_PROVIDER_ENDPOINT`, `AICC_PROVIDER_MODEL`, `AICC_PROVIDER_TRANSCRIBE_MODEL`
and the quota overrides (`AICC_PROVIDER_SESSION_LIMIT`, `_SESSION_PERIOD`,
`_TOKEN_LIMIT`, `_TOKEN_PERIOD`, `_SESSION_RPM`, `_TOKEN_RPM`) are commented out
where they are, behind one line naming the provider they were set for, and the
run prints their names. Their values stay in the file, commented, and nothing
prints them. `AICC_PROVIDER_DIAL_TIMEOUT` and `AICC_PROVIDER_BREAKER_COUNT` apply
to whichever provider runs, so they stay. Switching to `gateway` takes its URL
only from the exported `AICC_PROVIDER_ENDPOINT` or the prompt — never from a
line another provider was using — and without one the run stops before writing
anything. A rerun that names the provider `.env` already names touches none of
these lines, and `--provider none` leaves them for when the bot comes back: a
provider other than the one they were set for comments them out then, and if
nothing in `.env` names that provider any more they stay where they are and the
run warns with their names.

Editing `.env` by hand still works: the file is `/opt/aicc/.env` on Linux and
`~/.aicc/.env` on macOS, and the next run reads it, as `docker compose up -d`
there does. On Linux both need root — the install directory and its `.env`
belong to root — so edit with `sudo`, run compose as `sudo docker compose`, and
rerun the installer with `sudo --preserve-env=<KEY_NAME>` when a key is
exported.

Every run ends with `aicc doctor`, whose `provider_session` check opens a real
session with the provider. A run opens one on a first install, an upgrade, an
address change, and whenever the provider, its key, its endpoint or its model
changed since the last run that passed it; a run that changes nothing prints
`SKIP provider_session --skip-provider` instead. `provider_key` and
`provider_session` say whether the key reached the application.

## What you get

The stack comes up seeded with a team, two queues, seven published bilingual
flows (six behind an English, a Chinese and a US number, the main line being
800-555-0199, and one for outbound campaigns only), eighteen simulated customer telephones and a week of history,
so the wallboard is not empty and a softphone can ring the bot straight away.
Install the [web-sip-phone](https://chromewebstore.google.com/detail/dkhaojcfjdcdpldokeokajkmambkbacp)
extension, sign in as an agent and dial 95001 (English) or 95002 (Chinese).

## Sign in

A default install seeds the demo dataset (`AICC_SEED=demo`), so it has an
account to sign in with. Open `http://<ip>:8080` and sign in as `admin`; the
password is generated with the other secrets on the first install and kept in
the install directory's `.env` as `AICC_SEED_PASSWORD` (`/opt/aicc/.env` on
Linux, `~/.aicc/.env` on macOS). The run that completes the first install
prints it (one that fails before that, on the image pull for example, leaves it
to the next run); a rerun only names that key. The demo agents (`amy`, `ben`,
`wei`), `supervisor` and the seeded SIP extensions and customer numbers share
that password.

```sh
sudo grep AICC_SEED_PASSWORD /opt/aicc/.env    # Linux, root-owned mode 0600
grep AICC_SEED_PASSWORD ~/.aicc/.env           # macOS
```

The seed never overwrites an account that exists, so a password changed in the
app stays changed; `.env` keeps the value the seed first used.

An install made with `--no-demo` seeds no accounts. Create the first
administrator inside the application container, from a bash or zsh terminal. The
command waits at `Admin password:`; type at least 8 characters, which are not
shown, and press Enter. The password reaches `aicc` on standard input, so it is
in neither the command line nor the output.

Linux, where the install directory and `.env` belong to root:

```sh
cd /opt/aicc && printf 'Admin password: ' && IFS= read -rs PW && echo && printf '%s' "$PW" | sudo docker compose exec -T aicc aicc useradd -username admin -password-stdin -role ADMIN; unset PW
```

macOS:

```sh
cd ~/.aicc && printf 'Admin password: ' && IFS= read -rs PW && echo && printf '%s' "$PW" | docker compose exec -T aicc aicc useradd -username admin -password-stdin -role ADMIN; unset PW
```

## Supported platforms

| OS | Arch | Runtime | Versions | What was verified |
|---|---|---|---|---|
| Ubuntu 24.04.5 LTS | x86_64 | Docker Engine | Engine 29.8.0, Compose v5.5.1 | The installer end to end (install, rerun, `--external-ip`, `--upgrade`, `--uninstall` / `--purge`, preflight failures); `aicc doctor` all PASS; a WebRTC agent on another LAN machine (Chrome 154 on macOS, web-sip-phone 1.0.7) registered over `ws://` with two-way audio to the bot on 95001 |
| Ubuntu 26.10 | x86_64 | Docker Engine, installed by `--install-docker` | Engine 29.10.1, Compose v5.8.1 | Verified 2026-12-01 with v0.9.3 and `--provider none`: `--check`, and the preflight failures for a missing Docker and an active ufw; an install of v0.9.2, `--upgrade` to v0.9.3, an unchanged rerun, `--external-ip 127.0.0.2` and back, `--uninstall` and `--uninstall --purge`; a fresh install from `releases/latest` with its checksums verified; `aicc doctor` exit 0 each time. With a provider key through sudo-rs 0.2.14: the documented `sudo --preserve-env=<KEY_NAME>` command on a fresh host for qwen, grok and openai (`provider_session` PASS each time), the error that names that command when the key is not kept or `sudo -E` is used, and for `gateway` the two-name list reaching `.env`. No phone registered and no call placed in these runs |
| macOS 26.6.2 | arm64 | Colima (vz, port forwarder `grpc`) | Colima 0.10.3, Docker 28.4.0, Compose 5.1.4 | The macOS overlay stack; `aicc doctor` all PASS; a WebRTC agent on the same host with two-way audio (switch configuration from this release); installer preflight (`--check`) only (the macOS 12.7.6 row is a full installer run) |
| macOS 12.7.6 | x86_64 | Colima (QEMU, port forwarder `grpc`) | Colima 0.10.1, Docker 29.2.1, Compose 2.40.0 | Verified 2026-10-04: the installer end to end (install with `--provider qwen` and `ALIYUN_API_KEY` in the environment, rerun, provider changed in `.env` to another one and back; `aicc doctor` all PASS, including `provider_session`); admin login over the API; SIP over the UDP port forwarder (an OPTIONS on 5060 was answered). WebRTC audio not tested |

- Colima: 0.10.1 is the oldest version verified, and it must run the `grpc`
  port forwarder (`colima start --port-forwarder grpc`); the default `ssh`
  forwarder does not forward UDP.
- Both images are published for `linux/amd64` and `linux/arm64`. The
  installer's preflight refuses a host whose architecture an image lacks; it
  never runs an image under emulation.

Options, upgrades, removal and the manual compose install are in
[deploy/README.md](README.md).
