# One host with FreeSBC at the edge

This puts the whole stack and [FreeSBC](https://github.com/rasonyang/freesbc)
on one cloud host: one NIC with a private address, behind the provider's 1:1
NAT. It applies to a stack installed by [install.sh](one-line-installer.md) and
needs FreeSBC v0.9.9 or later, on a host where FreeSBC is not installed yet;
where it already runs, change it as `freesbc skill` describes instead.
Paths are relative to the install directory (`/opt/aicc`).

The switch binds a loopback address, so nothing outside the host can reach it,
and every phone, browser and carrier comes in through FreeSBC:

```
carrier / SIP phones / browser phones
        |  public address (on the NAT)
        v
this host, NIC address 10.77.0.2
  FreeSBC     udp/5060 (SIP), tcp/7443 (WSS), udp/10000-19999 (RTP)
  TLS proxy   tcp/443 -> 127.0.0.1:8080 (the web interface)

  loopback only:
  FreeSBC private side   127.0.0.3:5060
  switch                 127.0.0.2:5060 (phones), 5080 (carriers), RTP 20000-25999
  application            bot SIP 6060, bot RTP 26000-29999, web 8080
```

Verified on 2026-12-27 as written here, with v0.9.11 and FreeSBC v0.9.9 on
Ubuntu 24.04.5 (x86_64, Docker Engine 29.1.3, Compose 2.40.3), on two virtual
machines: this host, and one that did the 1:1 NAT and held the phones. The
carrier and the voice provider were simulated. With FreeSBC's own WSS listener:
every row of [the checks table](#checking-it), with a SIP phone and a browser
phone (web-sip-phone 1.2.1), and a reboot of the host. In the variant of step 4:
the browser phone's registration and its call to the bot.

[The move to a second host](#when-one-host-is-no-longer-enough) was verified on
2026-12-28 with v0.9.10 installed while v0.9.11 was the latest release, and
otherwise the same versions, on three virtual machines: this host, a new
FreeSBC host with one address, and one that did the 1:1 NAT and held the
phones, with the carrier and the voice provider simulated.

With a real carrier on real cloud hosts, the layout was verified on 2026-11-26
(v0.9.2, FreeSBC v0.8.6) and, in the variant of step 4 with other ports and no
NAT, on 2026-12-01 (v0.9.3, FreeSBC v0.8.6 and v0.9.0). Both runs used a
hand-written `freesbc.yaml` with the settings this guide now makes with
commands. Between them: an inbound call answered by the bot, an AI outbound
call, an agent's call out, a transfer from the bot to an agent on a browser
phone and a page reload during a call.

The addresses below are examples: `203.0.113.7` is the public address,
`10.77.0.2` the NIC's, `198.51.100.10:5060` the carrier and `cc.example.com`
the name agents open.

## What to open

Inbound, in the provider's security group and in the host firewall if one is
active:

| Port | For |
|---|---|
| 443/tcp | The web interface, through the TLS proxy |
| 5060/udp | FreeSBC, SIP for carriers and SIP phones |
| 7443/tcp | FreeSBC, WSS for browser phones |
| 10000-19999/udp | FreeSBC, media |

None of the stack's own ports (5060, 5066, 5080, 7443 on 127.0.0.2, 8080,
20000-29999) is opened. FreeSBC's ports are free to choose; its media range
must not overlap 20000-29999.

The table is one choice. FreeSBC's SIP port and its media range can be
anything that suits the provider's rules, and the SIP port can lie inside the
media range, so one small UDP range can carry both; where it does, the pair
holding the SIP port is not used for media. Each call through FreeSBC takes one
RTP/RTCP pair from the range, and a browser-phone call bridged to the carrier
takes two. The checks table below, with `203.0.113.7:5060`, follows the SIP
port chosen.

The installer's port check compares addresses: FreeSBC listening on its own
address (for example `127.0.0.3:5060`) does not stop a reinstall of the stack
on `127.0.0.2`.

## 1. Move the switch to loopback

Install as usual, then rerun the installer with the address:

```sh
curl -fsSL https://github.com/rasonyang/ai-native-callcenter/releases/latest/download/install.sh | sudo sh -s -- --external-ip 127.0.0.2
```

It rewrites `FS_EXTERNAL_IP` and `FS_LOCAL_IP` in `.env` and recreates the
switch and the application, so the web interface and the API drop for a
moment. The closing message then names the host's own address for the web
interface, and says that a browser phone needs `SIP_WSS_URL` (step 4) until
it is set.

## 2. Install FreeSBC beside it

```sh
curl -fsSL https://github.com/rasonyang/freesbc/releases/latest/download/install.sh \
  | sudo FREESBC_SWITCH=127.0.0.2:5060 FREESBC_PRIVATE_IP=127.0.0.3 FREESBC_PUBLIC_IP=203.0.113.7 \
    FREESBC_PUBLIC_BIND=10.77.0.2 FREESBC_RTP=10000-19999 sh
```

It writes `/etc/freesbc/freesbc.yaml`: `FREESBC_PUBLIC_IP` is the address on
the NAT, `FREESBC_PUBLIC_BIND` the NIC's own. `FREESBC_UDP_PORT` sets a SIP
port other than 5060. Change the file only with the commands below, never by
hand.

Put a certificate the browser trusts in `/etc/freesbc/` as `cert.pem` and
`key.pem` (owner `root:freesbc`, a group the installer created, mode 0640),
then add the WSS listener, the switch's carrier port and the carrier:

```sh
sudo /usr/local/bin/freesbc config set edge.listen.wss=7443 \
  tls.cert=/etc/freesbc/cert.pem tls.key=/etc/freesbc/key.pem -c /etc/freesbc/freesbc.yaml
sudo /usr/local/bin/freesbc switch update --carrier-port 5080 -c /etc/freesbc/freesbc.yaml
sudo /usr/local/bin/freesbc carrier add trunk --host 198.51.100.10:5060 -c /etc/freesbc/freesbc.yaml
```

The first one warns that `edge.listen` and `tls` take effect at a restart.
Nothing runs yet, so the first start reads them. Then check the file and the
certificate, as the user the service runs as:

```sh
sudo -u freesbc /usr/local/bin/freesbc check --deploy --local-addresses -c /etc/freesbc/freesbc.yaml
```

`check --deploy` names the kernel settings to raise. Start FreeSBC only when it
passes:

```sh
sudo systemctl enable --now freesbc
```

The file has no `admin` section; if you add one, give it a port other than
8080, which the application holds.

## 3. Send the trunk through FreeSBC

Follow [carrier.md](carrier.md): its procedure is the same here, with these
values. The gateway's next hop is FreeSBC's private socket, and its proxy is the
carrier entry, byte for byte the `--host` value of step 2, port included. In
`.env` (the overlay itself, `compose.carrier.yml`, is added to `COMPOSE_FILE` as
carrier.md step 3 says):

```ini
PSTN_GATEWAY_HOST=127.0.0.3
PSTN_GATEWAY_PORT=5060
PSTN_GATEWAY_PROXY=198.51.100.10:5060
AICC_OUTBOUND_ENDPOINT=sofia/gateway/pstn_gateway/%s
AICC_OUTBOUND_SIP_HEADERS=X-FSBC-Out=1
```

`aicc doctor` then reports `outbound_gateway` as passing: the switch has the
gateway loaded and its status is UP. The example gateway sets no ping, so that
says nothing about FreeSBC or the carrier; the first proof of the trunk is a
call, inbound and outbound.

## 4. The web interface and the browser phone

Put a TLS proxy on 443 in front of `127.0.0.1:8080`
([production checklist](production-checklist.md)), then in `.env`:

```ini
SWITCH_DOMAIN=cc.example.com
SIP_WSS_URL=wss://cc.example.com:7443/
AICC_SECURE_COOKIES=true
HTTP_BIND=127.0.0.1
```

and `docker compose up -d`. `HTTP_BIND` keeps the application's plain-HTTP
port on loopback, where the proxy reaches it, instead of on every address of
a host that is on the public network. Agents open `https://cc.example.com` and add that
name to the browser phone's Allow Sites.

A browser phone has one way in here, through FreeSBC, by its `wss` listener or
by the proxied `ws` listener below. A proxy to the
switch's own `wss-binding` carries the signalling but not the call: the switch
advertises 127.0.0.2 for media, which no browser can reach.

### Variant: only 443 is open

Where the firewall admits only 443/tcp, the browser phone can reach FreeSBC
through the TLS proxy that already serves the web interface, split by path:
`/sip` goes to FreeSBC's plain `ws` listener and everything else to the
application. FreeSBC counts a `ws` connection from a proxy on the same host by
the client address the proxy reports (`X-Forwarded-For`), so failed
registrations from one phone do not lock out the others behind the proxy.

Replace the `wss` listener with a `ws` port (the application holds 8080, so use
another, for example 7080). The certificate settings go with it, because only
the proxy terminates TLS now:

```sh
sudo /usr/local/bin/freesbc config set edge.listen.ws=7080 -c /etc/freesbc/freesbc.yaml
sudo /usr/local/bin/freesbc config unset edge.listen.wss tls -c /etc/freesbc/freesbc.yaml
sudo systemctl restart freesbc
```

FreeSBC reads its listeners and `tls` only when it starts, so step 2's running
process needs the restart, and **the restart ends every call**.

FreeSBC binds `ws` on `public.bind` (here 10.77.0.2), not on loopback, so the
proxy forwards to that address. Do not open 7080 in the firewall or the
provider's security group: only the proxy on this host should reach it. The
7443/tcp row in "What to open" is then not needed either. A Caddy site that
serves both (`reverse_proxy` sets `X-Forwarded-For` itself and replaces a
value the client sent):

```
cc.example.com {
	handle /sip {
		reverse_proxy 10.77.0.2:7080
	}
	handle {
		reverse_proxy 127.0.0.1:8080 {
			flush_interval -1    # the event stream must not be buffered
		}
	}
}
```

In `.env` the URL names the path, and the application, FreeSBC and the browser
phone all accept it:

```ini
SIP_WSS_URL=wss://cc.example.com/sip
```

Caddy's `X-Forwarded-For` reaches the application too. It records the
browser's address in sign-ins and audit rows only from a peer named in
`AICC_TRUSTED_PROXIES` ([production checklist](production-checklist.md)).

(The installer's closing message hints `wss://<name>:<port>/`; a URL with a
path is accepted as well.) To check the proxy, ask for the upgrade by hand; a
`101 Switching Protocols` means it reached FreeSBC:

```sh
curl --http1.1 -i https://cc.example.com/sip \
  -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  -H 'Sec-WebSocket-Protocol: sip'
```

Over HTTP/2 the same request is answered 400; that is not a fault, which is
why the command forces HTTP/1.1.

FreeSBC's side of this, and what it does not cover, is in its document
[Behind a reverse proxy on the same host](https://github.com/rasonyang/freesbc/blob/main/docs/edge.md#behind-a-reverse-proxy-on-the-same-host).
In short: the proxy must set `X-Forwarded-For` to the client's address and
must never pass on a value the client sent; a proxy on another host is not
covered, because all its clients still share one source for every per-source
limit; and any process on the host can name a client address on the `ws`
port, which is why the port stays closed to the outside.

## Checking it

| Test | Expect |
|---|---|
| `aicc doctor --host-addrs 127.0.0.0/8` | Every check passes |
| A SIP phone registers at `203.0.113.7:5060`, domain `cc.example.com` | 401 with that domain as realm, then 200 |
| OPTIONS from an address that never registered | No answer |
| An agent dials `95001` from the keypad | The bot answers; FreeSBC logs `webrtc media established` |
| The carrier delivers a call to a number of yours | The bot answers; FreeSBC logs `proxying INVITE upstream` with `carrier=trunk` |
| `POST /calls` with `kind: AI_OUTBOUND` | FreeSBC logs `proxying INVITE to carrier`; the callee's phone rings |

`journalctl -u freesbc -f` shows each of these as it happens.

## When one host is no longer enough

Move FreeSBC to a host of its own. In the examples the new host has the NIC
address `10.77.0.3` and the public address `203.0.113.8`, and `sip.example.com`
is a new name that resolves to that public address. The web interface, its name
and `SWITCH_DOMAIN` stay as they are. In this order:

1. **Install FreeSBC on the new host** as in
   [step 2](#2-install-freesbc-beside-it), with a certificate for
   `sip.example.com` and these addresses in the installer's command:

   ```sh
   curl -fsSL https://github.com/rasonyang/freesbc/releases/latest/download/install.sh \
     | sudo FREESBC_SWITCH=10.77.0.2:5060 FREESBC_PRIVATE_IP=10.77.0.3 FREESBC_PUBLIC_IP=203.0.113.8 \
       FREESBC_PUBLIC_BIND=10.77.0.3 FREESBC_RTP=10000-19999 sh
   ```

   A host with one NIC and one address works: the private and the public bind
   address are then the same, as here. FreeSBC knows the switch only by its
   source address there, which is weaker than two addresses
   ([Single-IP host behind a 1:1 NAT](https://github.com/rasonyang/freesbc/blob/main/docs/edge.md#single-ip-host-behind-a-11-nat)).
   For the new host, open FreeSBC's three rows of
   [What to open](#what-to-open).

2. **Close this host before the switch leaves loopback.** In its rules in the
   provider's security group, remove 5060/udp, FreeSBC's media range and, if it
   was opened, 7443/tcp; only 443/tcp stays open. Left in place, they lead
   straight to the switch once the installer has given it `10.77.0.2`. If a
   host firewall is active here, or a security group filters between the two
   hosts, remove them there too and admit, from the new FreeSBC's private
   address only (`10.77.0.3`), 5060/udp and 5080/udp (the switch's SIP) and
   20000-25999/udp (its media).

3. **Stop the FreeSBC on this host**, which **ends every call**. While it holds
   port 5060, the switch's phone profile does not start on that address:

   ```sh
   sudo systemctl disable --now freesbc
   ```

4. **Point `.env` at the new host**:

   ```ini
   PSTN_GATEWAY_HOST=10.77.0.3
   PSTN_GATEWAY_PORT=5060
   SIP_WSS_URL=wss://sip.example.com:7443/
   ```

   With one address on the new host, `PSTN_GATEWAY_PORT` follows
   `FREESBC_UDP_PORT`; with two it is always 5060. The
   [`/sip` variant](#variant-only-443-is-open) does not carry over, because the
   proxy and FreeSBC are no longer on the same host: remove its route from the
   proxy.

5. **Rerun the stack installer** with this host's LAN address. Use the script
   of the installed release, as here: the latest one refuses to run over an
   older release unless it upgrades it.

   ```sh
   curl -fsSL "https://github.com/rasonyang/ai-native-callcenter/releases/download/$(cat /opt/aicc/VERSION)/install.sh" | sudo sh -s -- --external-ip 10.77.0.2
   ```

   It applies the new `.env` too. Its closing message names that address for
   the browser phone's Allow Sites; the entry stays `cc.example.com`.

6. **Move the phones and the carrier.** SIP phones register at
   `203.0.113.8:5060`, with the same domain. A browser phone keeps the old URL,
   also after a page reload, until the agent presses **Re-provision** in the
   web interface's phone bar or signs out and in again. The carrier sends its
   calls to `203.0.113.8` and accepts yours from it.

[The checks](#checking-it) then apply with the new public address, and with
`--host-addrs 10.77.0.2` for `aicc doctor`.
