# One host with FreeSBC at the edge

This puts the whole stack and [FreeSBC](https://github.com/rasonyang/freesbc)
on one cloud host: one NIC with a private address, behind the provider's 1:1
NAT. It applies to a stack installed by [install.sh](one-line-installer.md).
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

Verified on 2026-11-26 as written here (FreeSBC's own WSS listener), with
v0.9.2 and FreeSBC v0.8.6 on Ubuntu 26.04.1 (x86_64, Docker Engine 29.7.2,
Compose v5.5.0) with a carrier: an inbound call answered by the bot, an AI
outbound call, a transfer to an agent on a browser phone (web-sip-phone 1.2.0)
and a page reload during a call.

Verified again on 2026-12-01 in the variant of step 4 (a TLS proxy on 443 in
front of FreeSBC's `ws` listener) and with other ports, with v0.9.3 on Ubuntu
26.10 (x86_64, Docker Engine 29.10.1, Compose v5.8.1), the public address on
the NIC (no NAT), a carrier on an IP-to-IP UDP trunk and web-sip-phone 1.2.0.
With FreeSBC v0.8.6: a browser phone's call to the bot, a page reload during a
call, an inbound call from the carrier answered by the bot, an agent's call
out through the carrier, an AI outbound call, and a transfer from the bot to
the agent. With FreeSBC v0.9.0: the phone's registration, an inbound call
answered by the bot and an agent's call out through the carrier.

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
  | sudo FREESBC_SWITCH=127.0.0.2:5060 FREESBC_PRIVATE_IP=127.0.0.3 FREESBC_PUBLIC_IP=203.0.113.7 sh
```

Put a certificate the browser trusts in `/etc/freesbc/` (owner `root:freesbc`,
mode 0640), then edit `/etc/freesbc/freesbc.yaml`:

```yaml
public:
  ip: 203.0.113.7          # on the NAT
  bind: 10.77.0.2          # the NIC's own address
private:
  ip: 127.0.0.3
rtp: 10000-19999
tls:
  cert: /etc/freesbc/cert.pem
  key: /etc/freesbc/key.pem
edge:
  switch: ["127.0.0.2:5060"]
  switch_carrier_port: 5080
  listen:
    udp: 5060
    wss: 7443
  carriers:
    trunk: 198.51.100.10:5060
```

```sh
sudo freesbc check --deploy --local-addresses -c /etc/freesbc/freesbc.yaml
sudo systemctl enable --now freesbc
```

`check --deploy` names the kernel settings to raise. Leave FreeSBC's `admin`
section out, or give it a port other than 8080, which the application holds.

## 3. Send the trunk through FreeSBC

Follow [carrier.md](carrier.md): its procedure is the same here, with these
values. The gateway's next hop is FreeSBC's private socket, and its proxy is the
carrier entry, byte for byte as `edge.carriers` has it, port included. In `.env`
(the overlay itself, `compose.carrier.yml`, is added to `COMPOSE_FILE` as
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
application. This needs FreeSBC v0.9.0 or later. From that version a `ws`
connection from a proxy on the same host is counted by the client address the
proxy reports (`X-Forwarded-For`); before it, every phone behind the proxy
shared one source address, and a few failed registrations from one phone
locked all of them out until FreeSBC was restarted.

In `/etc/freesbc/freesbc.yaml`, replace `wss: 7443` with a `ws` port (the
application holds 8080, so use another, for example 7080). The `tls` section
is then not needed for the phones:

```yaml
edge:
  listen:
    udp: 5060
    ws: 7080
```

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

Move FreeSBC to a host of its own: `private.ip` and `edge.switch` become LAN
addresses, the gateway's next hop follows, and the installer's `--external-ip`
goes back to this host's LAN address.
