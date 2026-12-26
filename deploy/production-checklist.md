# Production checklist

Work through this before the stack described in [the deployment guide](README.md)
faces anyone.

- [ ] Change every password: PostgreSQL, `aicc_lua`, ESL, and every seeded
      account. The defaults are published in the deployment guide. The
      one-line installer generates `POSTGRES_PASSWORD`, `ESL_PASSWORD`,
      `LUA_PASSWORD` and `AICC_SEED_PASSWORD` into `.env`; a manual install
      keeps the published defaults until you change them.
- [ ] Set `AICC_SEED=` (empty) in `.env` so no demo data lands on a host others
      can reach. The one-line installer seeds the demo by default; install
      with `--no-demo` for production. If the database already has it, run
      once with `AICC_SEED=fresh` to remove exactly what the seed created.
- [ ] Put TLS in front; this stack does not provide it. Proxy all of `/` (API,
      event stream and interface share one origin) and set
      `AICC_SECURE_COOKIES=true`, or the session cookie also goes over plain HTTP.
      Turn response buffering **off** and set a read timeout longer than a quiet
      stream: with buffering, Server-Sent Events arrive in batches; with a short
      timeout, browsers reconnect endlessly.
- [ ] Set `AICC_TRUSTED_PROXIES` to the address the proxy reaches the
      application from, and have the proxy send `X-Forwarded-For`. Without it,
      every sign-in and audit row records the proxy's address instead of the
      browser's. The address to name is the one those rows hold today: sign
      in once through the proxy and read it in the audit log. Name the
      proxies only, never a range that also holds clients: a client inside a
      trusted range is read as a proxy, and the address it writes into its
      own header is recorded. Then make the application's port reachable from
      the proxy alone. In the compose stack the address those rows hold is
      usually the Docker bridge gateway, which is also where every other
      connection Docker's port forwarding carries comes from (a client of the
      host's IPv6 address on the published port, every client under Docker
      Desktop on macOS): trusting it trusts all of them, and a client that
      skips the proxy writes its own `X-Forwarded-For`. `HTTP_BIND=127.0.0.1`,
      as in [the single-host guide](single-host-sbc.md), leaves only processes
      on the host itself behind that address. A firewall rule works too, but
      in Docker's `DOCKER-USER` chain: ufw and `INPUT` rules do not apply to
      published ports.
- [ ] Set `SIP_WSS_URL` to a `wss://` endpoint once the interface is on TLS. An
      `https://` page cannot open a plain `ws://` socket, so the agent's phone
      would never register. The default is `ws://`.
- [ ] Keep `AICC_METRICS_ADDR` reachable only inside the stack. It has no
      authentication; the compose file publishes no port for it.
- [ ] Firewall SIP and the RTP range so only the phones that need them can
      reach them. The AI leg's SIP and RTP need no rule: on Linux they are on the
      host's interfaces and answer only the addresses in
      `AICC_BOT_ALLOWED_PEERS`, and on macOS they are not published.
- [ ] Name every API key after the integration that holds it and give it only
      the scopes it needs, so a leaked key can be revoked on its own.
- [ ] Keep provider keys in the environment, never in the database or a flow.
- [ ] Raise the provider's concurrency quota to match your traffic. It is an
      external limit that local capacity cannot replace.
