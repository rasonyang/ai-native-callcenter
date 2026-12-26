<!-- SPDX-License-Identifier: Apache-2.0 -->

# The simulated public network

Two directories, both mounted read-only onto the switch by
`deploy/docker-compose.yml`:

* `directory/customers.xml` holds eighteen customer telephones any SIP softphone
  can register as, password `AICC_SEED_PASSWORD` (default `aicc@123`, passed
  to the switch as `FS_DEFAULT_PASSWORD`), each carrying its own number as caller
  id and arriving in the `public` context the way a carrier's call does.
* `dialplan/10_simulated_pstn.xml` routes both ways: what a customer dials goes to the inbound
  doorway; what the platform dials to a customer number rings that registered
  telephone, and fails as `USER_NOT_REGISTERED` when nobody holds it.

Together they let the whole product be exercised on one machine with no
carrier. A real deployment replaces these files with its trunk in the same two
directories, and mounts its gateway into `conf/sip_profiles/external/` as a
third. On a stack installed by `install.sh`, `compose.carrier.yml` replaces
the dialplan and mounts the gateway from the files in `carrier/`
([carrier.md](../carrier.md)); the examples are in `examples/` of this directory
there, and in `deploy/dev/freeswitch/` in a checkout. The image ships no gateway, and the `PSTN_GATEWAY_*` variables only feed
the gateway file a deployment mounts: setting them alone gives the switch no
way out. A LAN-only deployment needs no SBC: it keeps these files, or mounts a
gateway and an outbound route and names one IP trunk address with
`PSTN_GATEWAY_HOST`/`PSTN_GATEWAY_PORT`. A public carrier
is expected to sit behind FreeSBC v2 and adds `PSTN_GATEWAY_PROXY`, the
carrier's directory entry, while HOST/PORT become the SBC's private socket.
`deploy/dev/freeswitch/` is a worked example and
[`freeswitch/README.md`](../../freeswitch/README.md) §3 explains the seam.
