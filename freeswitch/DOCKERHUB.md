<!-- SPDX-License-Identifier: Apache-2.0 -->
<!--
  The Docker Hub overview for rasonyang/freeswitch-aicc.

  Publishing it is a separate step that needs a Hub credential; the script that
  does it is the owner's (/usr/local/src/freeswitch/docker/aicc/hub-overview.sh,
  outside this repository, reading ~/.docker/config.json) and nothing here
  automates it.
-->

# rasonyang/freeswitch-aicc

FreeSWITCH **v1.11.5**, built from source for [aicc](https://github.com/rasonyang/ai-native-callcenter), an AI-native call center. The module set, the configuration tree and the Lua scripts inside the image come from that repository; every external dependency — PostgreSQL, S3, the voice bot, the PSTN trunk — is injected at container start through environment variables.

Nothing site-specific is baked in. The image carries no database credential, no ACL subnet belonging to anyone's office, no LAN address and no trunk.

- Platforms: `linux/amd64` and `linux/arm64`
- FreeSWITCH: tag `v1.11.5` (sofia-sip and spandsp pinned to commits — see the image labels)
- Extra module: `mod_audio_stream` from [rasonyang/mod_audio_stream](https://github.com/rasonyang/mod_audio_stream) at a pinned commit, with `libwsc` linked statically and SpeexDSP linked explicitly
- Base image: `debian:bookworm-slim`

## Tags

Tags are aicc release tags, not FreeSWITCH versions: `rasonyang/freeswitch-aicc:v0.10.0` is the switch for `rasonyang/ai-native-callcenter:v0.10.0`, built from the same commit. Run the switch tag that matches the application's release — the two share the `luacc.*` views the Lua scripts read, and a mismatched pair breaks phone registration. Every tag is a multi-arch manifest (`linux/amd64` + `linux/arm64`), published by the aicc repository's release workflow together with the application image. Exact tags only; there is no `latest`. The FreeSWITCH version is in the `freeswitch.version` label.

| Tag | Description |
|---|---|
| `v0.10.0` | aicc v0.10.0, FreeSWITCH v1.11.5 |
| `v0.9.11` | aicc v0.9.11, FreeSWITCH v1.11.5 |
| `v0.9.10` | aicc v0.9.10, FreeSWITCH v1.11.5 |
| `v0.9.9` | aicc v0.9.9, FreeSWITCH v1.11.5 |
| `v0.9.8` | aicc v0.9.8, FreeSWITCH v1.11.5 |
| `v0.9.7` | aicc v0.9.7, FreeSWITCH v1.11.4 |
| `v0.9.6` | aicc v0.9.6, FreeSWITCH v1.11.4 |
| `v0.9.5` | aicc v0.9.5, FreeSWITCH v1.11.4 |
| `v0.9.4` | aicc v0.9.4, FreeSWITCH v1.11.4 |
| `v0.9.3` | aicc v0.9.3, FreeSWITCH v1.11.4 |
| `v0.9.2` | aicc v0.9.2, FreeSWITCH v1.11.4 |
| `v0.9.1` | aicc v0.9.1, FreeSWITCH v1.11.3 |
| `v0.9.0` | aicc v0.9.0, FreeSWITCH v1.11.3 |
| `v0.8.9` | aicc v0.8.9, FreeSWITCH v1.11.3 |
| `v0.8.8` | aicc v0.8.8, FreeSWITCH v1.11.3 |
| `v0.8.7` | aicc v0.8.7, FreeSWITCH v1.11.3 |
| `v0.8.6` | aicc v0.8.6, FreeSWITCH v1.11.3 |
| `v0.8.5` | aicc v0.8.5, FreeSWITCH v1.11.3 |
| `v0.8.3` | aicc v0.8.3, FreeSWITCH v1.11.3 |
| `v0.8.2` | aicc v0.8.2, FreeSWITCH v1.11.3 |
| `v0.8.1` | aicc v0.8.1, FreeSWITCH v1.11.3 |
| `v0.8.0` | aicc v0.8.0, FreeSWITCH v1.11.3 |
| `v0.7.1` | aicc v0.7.1, FreeSWITCH v1.11.3 |
| `v0.7.0` | aicc v0.7.0, FreeSWITCH v1.11.3 |
| `v0.6.0` | aicc v0.6.0, FreeSWITCH v1.11.3 |
| `v0.5.0` | aicc v0.5.0, FreeSWITCH v1.11.3 |
| `v0.4.0` | aicc v0.4.0, FreeSWITCH v1.11.3 |
| `v0.3.0` | aicc v0.3.0, FreeSWITCH v1.11.3 |
| `v0.2.0` | aicc v0.2.0, FreeSWITCH v1.11.3 |
| `v0.1.1` | aicc v0.1.1, FreeSWITCH v1.11.3 |
| `v0.1.0` | aicc v0.1.0, FreeSWITCH v1.11.3 |

## Quick start

```bash
docker run -d --name freeswitch --network host --restart unless-stopped \
  -e AICC_LUA_DSN="pgsql://hostaddr=10.0.0.5 dbname=aicc user=aicc_lua password='secret'" \
  -e AICC_CC_DSN="pgsql://hostaddr=10.0.0.5 dbname=aicc_fs user=aicc password='secret'" \
  -e AICC_BOT_HOST=10.0.0.6 \
  -e FS_ESL_PASSWORD="$(openssl rand -hex 16)" \
  -v fs-db:/usr/local/freeswitch/db -v fs-log:/usr/local/freeswitch/log \
  rasonyang/freeswitch-aicc:v0.10.0

docker exec freeswitch sh -c 'fs_cli -P 18021 -p "$FS_ESL_PASSWORD" -x status'
```

## Environment variables

Each variable is one of three things.

**Required.** The container refuses to start without these, and says why. The switch reads its directory — which SIP accounts exist, their passwords, the context they land in — and its queues from PostgreSQL through `aicc_xml.lua`. Without a DSN it answers nothing, and a switch in that state looks entirely healthy while telling every agent phone that its extension does not exist.

| Variable | Injected into | Description |
|---|---|---|
| `AICC_LUA_DSN` | vars.xml `aicc_lua_dsn` | Business database, read by the `aicc_*.lua` scripts: the directory on every lookup, the queues when `mod_callcenter` loads. Checked at startup. |
| `AICC_CC_DSN` | vars.xml `aicc_cc_dsn` | Call center database: `mod_callcenter`'s own tables. `aicc_xml.lua` renders it into `callcenter.conf` as `odbc-dsn`, so this is the DSN the module uses. Its tables are unqualified in `public`, which is why aicc gives it a database of its own. Checked at startup. |

DSN format: `pgsql://hostaddr=10.0.0.5 dbname=aicc user=aicc password='secret'`.

**TLS to PostgreSQL.** Without `sslmode` in the DSN, the switch uses TLS when the server offers it and clear text when it does not. To require it, add to every DSN:

- `sslmode=require`: encrypts, and does not check who answers.
- `sslmode=verify-full sslrootcert=/etc/aicc/db-ca.crt`: also checks that the server's certificate comes from that CA and carries the name or address in `host=`, which the DSN then needs: `hostaddr=` alone is refused. Mount the CA file where the user `freeswitch` can read it: `-v "$PWD/db-ca.crt:/etc/aicc/db-ca.crt:ro"`, with mode 644.

libpq's own files (`.pgpass`, `.postgresql/`) are looked for in `HOME`, which is `/usr/local/freeswitch`.

**Checked at startup.** The entrypoint logs in with every `pgsql://` DSN it is given: these two, `FS_CORE_DB_DSN`, `FS_CALLCENTER_DSN` and `FS_SOFIA_INTERNAL_DSN`. If one login fails, FreeSWITCH is not started and the container exits with an error that names every failing variable and no value. Give the container a restart policy, which then tries again until the databases are there. Until then the switch serves nothing, the `external` profile included. A value that is not a `pgsql://` DSN is not checked. A database lost while the switch runs does not stop it.

**Defaulted.** Unset gives a working self-contained switch, and the default is written into the configuration explicitly rather than left to whatever the file said.

**Optional.** Unset leaves the shipped configuration alone, because what it ships is already a working value.

### Network and identity (vars.xml)

| Variable | Injected into | Unset |
|---|---|---|
| `FS_LOCAL_IP` | `local_ip_v4` (SIP/RTP bind address) | FreeSWITCH's own detection: the container's primary interface. Any `local_ip_v4` setting in the tree is removed so the core value wins. |
| `FS_EXTERNAL_IP` | `external_rtp_ip`, `external_sip_ip` | `$${local_ip_v4}`. Vanilla resolves these over STUN, which behind NAT advertises the whole network's public address and sends the media of a purely internal call there. The internal profile advertises this address to every phone except one on loopback (`local-network-acl=aicc_sip_local`), so it must be an address the phones reach. |
| `FS_DOMAIN` | `domain` (the SIP realm phones register to) | `$${local_ip_v4}` |
| `FS_DEFAULT_PASSWORD` | `default_password` | Optional; the shipped value. aicc accounts come from PostgreSQL with their own passwords, so this affects only file-based directory entries, of which the tree has none. The compose stack's simulated customers are such entries (`$${default_password}`) and get `AICC_SEED_PASSWORD` here. |

### Event socket (event_socket.conf.xml)

| Variable | Injected into | Unset |
|---|---|---|
| `FS_ESL_LISTEN_IP` | `listen-ip` | `0.0.0.0` — the application is in another container. What keeps that safe is the ACL and the fact that the port is not published, not the bind address. **`--network host` removes both halves of that**: nothing is published because everything is, and the shipped `aicc_esl` list allows the RFC1918 ranges, so any machine on the LAN reaches the event socket and is answered with `auth/request`. Set `127.0.0.1` when the application shares the host, or narrow `FS_ESL_ACL` to the one address it connects from. |
| `FS_ESL_PORT` | `listen-port` | `18021` (not the stock 8021; the project documents 18021 everywhere) |
| `FS_ESL_PASSWORD` | `password` | `ClueCon`, the stock FreeSWITCH default, with a warning on every start. Set it. |
| `FS_ESL_ACL` | `apply-inbound-acl` | `aicc_esl` — loopback plus the RFC1918 ranges a compose network draws from, defined in the shipped `acl.conf.xml` |

### Voice bot

| Variable | Injected into | Unset |
|---|---|---|
| `AICC_BOT_HOST` | vars.xml `aicc_bot_host` | `$${local_ip_v4}`, i.e. this container — wrong for every real deployment, and it fails visibly on the first AI call rather than quietly. Set it to where the application runs. |
| `AICC_BOT_PORT` | vars.xml `aicc_bot_port` | `6060` |

### PSTN trunk

There is no trunk in the image, and these variables do not create one: they only feed the gateway file a deployment mounts into `conf/sip_profiles/external/`, alongside an outbound route in `conf/dialplan/aicc/`. Without that gateway, `sofia/gateway/pstn_gateway/%s` fails with `INVALID_GATEWAY`. `deploy/dev/freeswitch/` in the repository has both files as a worked example. `PSTN_GATEWAY_HOST` and `PSTN_GATEWAY_PORT` name the transport peer: where outbound datagrams are sent (the gateway's `outbound-proxy`). A trunk with one address sets nothing more. A public carrier behind FreeSBC v2 also sets `PSTN_GATEWAY_PROXY`.

| Variable | Injected into | Unset |
|---|---|---|
| `PSTN_GATEWAY_HOST` | vars.xml `pstn_gateway_host`, the transport peer (next hop) | `192.0.2.1` — TEST-NET-1, reserved by RFC 5737 and routable from nowhere. An outbound PSTN call then fails to reach a gateway, which is what should happen when no trunk was configured. |
| `PSTN_GATEWAY_PORT` | vars.xml `pstn_gateway_port`, the transport peer's port | `5080` |
| `PSTN_GATEWAY_PROXY` | vars.xml `pstn_gateway_proxy`, the `host:port` the Request-URI names (the gateway's `proxy`) | `PSTN_GATEWAY_HOST:PSTN_GATEWAY_PORT` as resolved above, so the two are one address. Behind FreeSBC v2 set the carrier's directory entry here, port included (`<carrier-host>:16060`), and point HOST/PORT at the SBC's private socket (`<sbc-private>:5060`). |
| `PSTN_GATEWAY_CALLER_ID` | vars.xml `pstn_gateway_caller_id` | empty, so the dialplan passes the call's own `effective_caller_id_number` through instead of stamping every outbound call with one number |

### Recordings and S3

| Variable | Injected into | Description |
|---|---|---|
| `AICC_RECORDINGS_DIR` | vars.xml `aicc_recordings_dir` | A directory or a URL. With `mod_http_cache` serving file formats, `http://filer:8888/buckets/aicc-recordings` makes the switch upload each finished recording itself, with no volume shared with the application. Unset: `/usr/local/freeswitch/recordings`, which is a declared volume. |
| `FS_S3_ACCESS_KEY_ID` | http_cache.conf.xml `aws-s3` profile | S3 signing is configured only when all three of these are set |
| `FS_S3_SECRET_ACCESS_KEY` | same | |
| `FS_S3_BASE_DOMAIN` | the profile's `base-domain` and `domains` | e.g. `s3.example.com` or `minio.internal:9000` |
| `FS_S3_BUCKET` | the profile's `domains` (optional) | When set the profile domain is `<bucket>.<base-domain>`, otherwise `<base-domain>` |
| `FS_S3_REGION` | the profile's `region` | `us-east-1` |

`mod_http_cache` matches a profile by exact URL hostname, so the host formed from `FS_S3_BUCKET` and `FS_S3_BASE_DOMAIN` must equal the host in `AICC_RECORDINGS_DIR`. `AICC_RECORDINGS_DIR=http://aicc-recordings.s3.example.com` goes with `FS_S3_BUCKET=aicc-recordings` and `FS_S3_BASE_DOMAIN=s3.example.com`.

### Databases the switch keeps for itself

All optional. Unset, `FS_CORE_DB_DSN` and `FS_SOFIA_INTERNAL_DSN` leave their tables in the SQLite database inside the container, which works and does not survive the container. `mod_callcenter` normally uses `AICC_CC_DSN`, whether `FS_CALLCENTER_DSN` is set or not.

| Variable | Injected into | Description |
|---|---|---|
| `FS_CORE_DB_DSN` | switch.conf.xml `core-db-dsn` | The core database. Checked at startup. |
| `FS_CALLCENTER_DSN` | callcenter.conf.xml `odbc-dsn` | `mod_callcenter`'s own tables in the static file, which counts only when `aicc_xml.lua` gets no answer from `AICC_LUA_DSN`; otherwise the module uses `AICC_CC_DSN`. Give both the same value. Checked at startup. |
| `FS_SOFIA_INTERNAL_DSN` | sip_profiles/internal.xml `odbc-dsn` | The `internal` SIP profile's own tables, including `sip_registrations`. Point it at `aicc_fs`, whose unqualified `public` tables match mod_callcenter's. Checked at startup. The `external` profile is left alone: it carries gateways, not phone registrations. |

### Call center identity

Optional. The table is in `vars.xml` as `aicc_cc_instance_id`, and `aicc_xml.lua` renders it into `callcenter.conf` beside `odbc-dsn`; the entrypoint also writes the same parameter into the static `callcenter.conf.xml` fallback.

| Variable | Injected into | Description |
|---|---|---|
| `FS_CALLCENTER_INSTANCE_ID` | vars.xml `aicc_cc_instance_id`, rendered as `cc-instance-id` in `callcenter.conf` | The name `mod_callcenter` writes on callers waiting at this switch. With several switches sharing one `aicc_fs` database, give each switch its own value; giving every switch the same value means a switch starting abandons callers waiting on the others and its dispatcher picks up their members. Unset, the parameter is not rendered and the module uses `single_box`. Must match `[a-z0-9_-]{1,64}`; any other value stops the entrypoint with an error naming the variable. Do not change it while callers are waiting: rows written under the old name are no longer served or cleaned by this switch. On a shared call-centre database, starting a switch or reloading its mod_callcenter resets every agent's `state`, tiers and tracked-call count, not only this switch's; the instance id scopes waiting callers only. |

Several switches on one database, each with its own aicc, need `FS_SOFIA_INTERNAL_DSN` and `FS_CALLCENTER_INSTANCE_ID` on every switch and one `FS_DOMAIN` for all of them. The [deployment guide](https://github.com/rasonyang/ai-native-callcenter/blob/main/deploy/README.md#several-hosts-on-one-database) has the whole setup.

After such a reset each aicc instance puts the agents in a queue call on its own switch back to `In a queue call` shortly afterwards (#980). Agents stay `In a queue call` if their switch died during a queue call and is gone. Release each one by hand, on any switch of that database: `callcenter_config agent set state <agent> Waiting`, then `callcenter_config tier set state <queue> <agent> Ready` for each of their queues.

### RTP

| Variable | Injected into | Description |
|---|---|---|
| `FS_RTP_START_PORT` / `FS_RTP_END_PORT` | switch.conf.xml | Optional. The image ships 20000-25999, which carries 3,000 legs. Each leg holds one RTP/RTCP pair (even port RTP, odd port RTCP), and a call holds two legs (the caller plus the agent or the bot gateway; a supervisor's eavesdrop adds one). Publish exactly the range you set, or media from outside the host arrives at a port nothing is listening on. An odd end is rounded down with one warning at the first call, and an end below the start is not refused (the switch allocates anywhere in 0-65535). When the range is full the switch logs `No audio RTP ports available!`: a leg it places fails with `DESTINATION_OUT_OF_ORDER` before any INVITE is sent, and an INVITE it receives is answered `488` (`INCOMPATIBLE_DESTINATION`). |

### Live transcription

| Variable | Description |
|---|---|
| `AICC_TRANSCRIPTION_ENABLED` | `true` refuses to start if `mod_audio_stream` is not in the image. This image builds the module, so the check looks redundant — it is kept because the guarantee that matters is not "the image has the module" but "a stack told to transcribe cannot start without it". Without it the switch cannot tap an agent's leg and nothing reports a fault: the application is healthy, calls connect, and the transcript panel says "Connecting..." for ever. |

At startup the entrypoint prints one `[entrypoint] injected: ...` line naming the variables it used. Values are never printed.

## Ports

| Port | Purpose |
|---|---|
| 5060/udp,tcp | SIP internal |
| 5080/udp,tcp | SIP external |
| 5066/tcp | SIP over WebSocket |
| 7443/tcp | SIP over WSS |
| 18021/tcp | ESL |
| 20000-25999/udp | RTP (3,000 legs) |

`--network host` is the simplest arrangement for SIP and RTP. On a bridge network, set `FS_EXTERNAL_IP`, narrow `FS_RTP_START_PORT`/`FS_RTP_END_PORT` (the default 20000-25999 is 6,000 ports, and each published port costs a proxy process), and publish exactly that range. For example, 20000-20099 carries 50 legs, about 25 calls.

## Volumes

| Path | Contents |
|---|---|
| `/usr/local/freeswitch/db` | SQLite (core, sofia registrations, callcenter, voicemail) |
| `/usr/local/freeswitch/log` | Logs and CDRs |
| `/usr/local/freeswitch/recordings` | Local recordings |
| `/usr/local/freeswitch/storage` | Voicemail. Mount a named volume here: an image VOLUME nobody mounts becomes an anonymous volume that `docker rm` leaves behind |
| `/usr/local/freeswitch/certs` | Optional. Mount `wss.pem` and `dtls-srtp.pem`; self-signed certificates are generated when they are missing. |

## Modules (27)

mod_console, mod_logfile, mod_cdr_csv, mod_event_socket, mod_sofia, mod_loopback, mod_commands, mod_dptools, mod_expr, mod_fifo, mod_hash, mod_voicemail, mod_valet_parking, mod_dialplan_xml, mod_g723_1, mod_g729, mod_opus, mod_sndfile, mod_native_file, mod_local_stream, mod_tone_stream, mod_lua, mod_http_cache, mod_say_en, mod_callcenter, mod_pgsql, mod_audio_stream.

The build fails if the shipped configuration loads a module the image does not contain.

## Image contents

- `/usr/local/freeswitch/conf` — the aicc configuration tree, from the repository's `freeswitch/conf/`
- `/usr/local/freeswitch/scripts` — `aicc_inbound.lua`, `aicc_did_route.lua`, `aicc_outbound.lua`, `aicc_queue.lua`, `aicc_spool.lua`, `aicc_track.lua`, `aicc_xml.lua` (the `mod_lua` XML handler that serves the directory and the queues from PostgreSQL)
- `/usr/local/freeswitch/sounds` — 8 kHz only: `freeswitch-sounds-en-us-callie-8000-1.0.53` and `freeswitch-sounds-music-8000-1.0.52`, downloaded from files.freeswitch.org during the build and verified by sha256. The wideband sets are another ~450MB and nothing here plays a prompt above narrowband. `SOUNDS=none` leaves these two packs out.
- `/usr/local/freeswitch/sounds/aicc` — the product's own prompts (`zh/` and `en/bot-unavailable.wav`, 8 kHz mono), in every build including `SOUNDS=none`. `aicc_inbound.lua` plays one to a caller whose bot cannot take the call when the number has no fallback queue.

FreeSWITCH runs in the foreground as the `freeswitch` user (`-nonat -nf`); `HEALTHCHECK` is `fs_cli -x status`.

## Build

```bash
VERSION=v0.1.0 freeswitch/build.sh                                  # both platforms, --push
VERSION=dev LOAD=1 PLATFORM=linux/arm64 freeswitch/build.sh          # one platform, into the local daemon
VERSION=v0.1.0 MAKE_JOBS=3 freeswitch/build.sh                      # emulated builds want 2-3
VERSION=v0.1.0 SOUNDS=none freeswitch/build.sh                      # no stock sound packs (queue hold music stops working; the aicc prompts stay)
```

These are manual builds; a release is built and pushed by `.github/workflows/release.yml`. `VERSION` is required and is the image tag: the application's release tag for the same commit. `FS_REF` (default `v1.11.5`) selects the FreeSWITCH source and is never a tag. The build context is the repository's `freeswitch/` directory as it stands in the working tree. Nothing is read from the machine running the build: the FreeSWITCH and `mod_audio_stream` sources are cloned at pinned refs and the sound files are downloaded at pinned versions and checksummed. A push from a dirty working tree is refused, because `org.opencontainers.image.revision` would then name a commit nobody can check out.

On Apple Silicon, run Colima with `--vz-rosetta` so the amd64 half compiles under Rosetta; QEMU user-mode emulation segfaults gcc at random.
