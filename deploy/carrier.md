# Connecting your own carrier

This applies to a stack installed by [install.sh](one-line-installer.md), and to
the compose stack in [the deployment guide](README.md). Paths are relative to
the install directory (`/opt/aicc` on Linux, `~/.aicc` on macOS); in a checkout
they are relative to `deploy/`. Everything below is in that directory: nothing
is fetched from the repository. Run the commands from that directory; on Linux
it and its `.env` belong to root, so run them with `sudo`.

The stack starts with a simulated public network: eighteen customer telephones
any softphone can register as, and a dialplan that rings them when the
platform dials their number (`freeswitch/dialplan/`, `freeswitch/directory/`).
Connecting a carrier replaces that dialplan with a trunk route and gives the
switch a gateway to the carrier.

## The procedure

Two files from `freeswitch/examples/` (refreshed by every upgrade) are your
starting point, and one overlay, `compose.carrier.yml`, wires them in. Your
copies live in `carrier/`, which the installer never writes, so an upgrade
leaves them alone.

1. Copy the examples:

   ```sh
   mkdir -p carrier/dialplan
   cp freeswitch/examples/pstn_gateway.xml carrier/pstn_gateway.xml
   cp freeswitch/examples/00_pstn_gateway.xml carrier/dialplan/00_pstn_gateway.xml
   ```

   The gateway file is usable as it is: it reads the next hop from the
   settings of step 2, registers nowhere and sets no ping. Edit it when your
   carrier needs a registration, credentials or a `destination-prefix` (below).
   Read the comment at the top of each file first.

2. Set the trunk in `.env`:

   ```ini
   PSTN_GATEWAY_HOST=<next hop>
   PSTN_GATEWAY_PORT=5060
   PSTN_GATEWAY_PROXY=<carrier-host>:<port>
   PSTN_GATEWAY_CALLER_ID=<a number you own>
   AICC_OUTBOUND_ENDPOINT=sofia/gateway/pstn_gateway/%s
   ```

   - `PSTN_GATEWAY_HOST` and `PSTN_GATEWAY_PORT` (required) are where the
     switch sends its datagrams: the carrier's address for a trunk with one
     address, or the SBC's private socket when an SBC such as FreeSBC sits at
     the edge.
   - `PSTN_GATEWAY_PROXY` is what the Request-URI names. Leave it out for a
     single-address trunk (it then follows `HOST:PORT`). Behind an SBC it is the
     carrier's entry in the SBC's configuration, byte for byte, port included
     ([single-host-sbc.md](single-host-sbc.md) step 3).
   - `PSTN_GATEWAY_CALLER_ID` is optional: the number put on a call that carries
     none of its own. Left out, each call's own caller id passes through.
   - `AICC_OUTBOUND_ENDPOINT` is explained [below](#telling-the-application-to-dial-through-it).

3. Add the overlay to `COMPOSE_FILE` in `.env`: append `:compose.carrier.yml` to
   the line the installer wrote, for example on Linux

   ```ini
   COMPOSE_FILE=docker-compose.yml:compose.release.yml:compose.linux.yml:compose.carrier.yml
   ```

   With the overlay enabled and `PSTN_GATEWAY_HOST` or `PSTN_GATEWAY_PORT` unset,
   `docker compose` stops and says which one. With a file of step 1 missing it
   stops naming the path; it never creates an empty one. A start that stops
   this way can leave the application's container removed: put the file back
   and run `docker compose up -d` again.

4. Start it. The switch is recreated, the application too if `AICC_OUTBOUND_ENDPOINT` changed:

   ```sh
   docker compose up -d
   ```

5. Check it. The switch takes some tens of seconds to come back, and a doctor
   run before that fails `switch_link`; `--wait <duration>` keeps asking for up
   to that long (`0` asks once):

   ```sh
   docker compose exec aicc aicc doctor --wait 5m --host-addrs <ip>
   ```

   `<ip>` is the address the switch is on: the host's own address, or
   `FS_EXTERNAL_IP` of `.env` where that was set (`127.0.0.0/8` in the
   [single-host layout](single-host-sbc.md)). From a script, with no terminal,
   it is `docker compose exec -T`.

   `outbound_gateway` passing means the switch has the gateway loaded and its
   status is not down. The example gateway sets no ping, so that status is UP
   without anything having been sent to the carrier: the first proof of the
   trunk is a call. Place one inbound call from the carrier and one outbound
   call before you rely on it.

To change a value later, edit `.env` or the files in `carrier/` and run
`docker compose up -d` (a changed `.env` value recreates the switch); after
editing a file in place run `docker compose up -d --force-recreate freeswitch`,
because a mounted file that was replaced rather than rewritten is not seen by
the running container.

### What to know before you switch

- **The trunk rule takes over the simulated customers.** The overlay mounts
  `carrier/dialplan/` as the `aicc` context in place of
  `freeswitch/dialplan/`, so `10_simulated_pstn.xml` is no longer loaded. The
  example's rule matches every 7 to 16 digit destination, optionally with a
  `+`, and sends it to the carrier: the demo's customer telephones are not
  rung by number any more, and a mistyped number goes to the trunk. If you
  want your own narrower rule, edit `carrier/dialplan/00_pstn_gateway.xml`.
- **A demo-seeded stack already has the example numbers** (95001 and the
  others, and the `800555019x` toll-free ones). To use one of them for a
  number your carrier gives you, edit the
  existing number (the Numbers page, or `PUT /dids/{didId}`): creating it again
  answers 409.
- **The number an agent's call shows.** Click-to-dial presents the
  deployment's default outbound number (the DID with `isDefaultOutbound`; on a
  demo-seeded stack `8005550199`), and a campaign its own DID. A carrier
  usually accepts only numbers it agreed to carry, so choose which number is
  the default (the Numbers page, or `PUT /dids/{didId}`); connecting the trunk
  does not change it.
- **A rerun or an upgrade of the installer** (plain, `--external-ip`,
  `--upgrade`) keeps `compose.carrier.yml` and any other entry of `COMPOSE_FILE`
  it does not write itself, keeps every `PSTN_GATEWAY_*` and
  `AICC_OUTBOUND_ENDPOINT` line of `.env`, and does not touch `carrier/`. An
  upgrade replaces `compose.carrier.yml` and `freeswitch/examples/` with the new
  release's, so changes belong in `carrier/` and `.env`, not in those. A new
  release's examples are not applied to your copies: diff them
  (`diff freeswitch/examples/pstn_gateway.xml carrier/pstn_gateway.xml`) when
  the release notes name a change.
- **Without the overlay** nothing changes: the switch has no trunk and the
  simulated network stays.

## Telling the application to dial through it

A gateway the switch holds is not yet a gateway the application can place an AI
outbound call through: `AICC_OUTBOUND_ENDPOINT` is the dial string it renders
each number into, and it is the line of `.env` that step 2 sets:

```ini
AICC_OUTBOUND_ENDPOINT=sofia/gateway/pstn_gateway/%s
```

- `pstn_gateway` is the `<gateway name="…">` in the file you mounted — not the
  filename, not the carrier's hostname. A name the switch does not have is a
  campaign that rings nothing; `aicc doctor` warns (`outbound_gateway`,
  `OUTBOUND_GATEWAY_MISSING`) and lists the gateways that do exist.
- The single `%s` is where the number goes. The value must start with `sofia/`
  and carry exactly one `%s`, or the application refuses to start. A direct
  endpoint (`sofia/sip:…/%s`) works too, and then there is no gateway to check.
- The customer sees the campaign's DID as the caller id; the switch's own
  `effective_caller_id_number` does not apply on this path, because an AI
  outbound call is originated straight to the endpoint rather than through a
  dialplan route.
- The gateway may be written with the profile that holds it, the way the switch
  prints it: `sofia/gateway/external::pstn_gateway/%s` is as good as
  `sofia/gateway/pstn_gateway/%s`.
- A campaign fills `%s` with the number in the form `AICC_OUTBOUND_DIAL_FORM`
  names (E.164 with a `+` by default); a single `POST /calls` uses the number as
  sent.
- Empty is allowed: the deployment simply takes calls in and places none.
  A campaign then refuses to start (`409 OUTBOUND_NOT_CONFIGURED`) instead of
  dialling every contact into nothing. One that is already running — the
  application restarted without the endpoint — is paused on its first attempt
  with the reason `OUTBOUND_NOT_CONFIGURED`, that attempt voided rather than
  retried, and resuming it is refused with the same code until the endpoint is
  set. Setting the endpoint and then resuming is the whole recovery.
- Recreate the application after changing it, and the switch after changing the
  gateway file: `docker compose up -d aicc` and
  `docker compose exec freeswitch fs_cli -P 18021 -p <ESL_PASSWORD> -x "sofia profile external rescan"`
  (`<ESL_PASSWORD>` is that line's value in `.env`).

## Place a first test call

One AI call to a telephone of your own, through the API alone, once the trunk is up and
`AICC_OUTBOUND_ENDPOINT` is set. **It rings a real telephone, and the bot spends your provider's
quota.** Run the commands in one shell, in the install directory, on the host itself; the port is
`HTTP_PORT` in `.env`.

1. Make a setup key on the host. It only prepares the call: the number and the key that places it.
   Each secret goes to a file only you can read and is never printed. On macOS, leave out `sudo`.

   ```sh
   API=http://127.0.0.1:8080/api/v1
   SETUP="$HOME/.aicc-first-call-setup.key"
   TEST="$HOME/.aicc-first-call.key"
   keep='import json,os,sys; k=json.load(sys.stdin); fd=os.open(sys.argv[1],os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600); os.write(fd,k["secret"].encode()); os.close(fd); print(k["id"])'
   api() { key=$1; shift; printf 'Authorization: Bearer %s\n' "$(cat "$key")" | curl -sS -H @- -H 'Content-Type: application/json' "$@"; }
   SETUP_ID=$(sudo docker compose exec -T aicc aicc apikey create -name first-call-setup \
     -scopes keys:manage,config:read,config:write -json | python3 -c "$keep" "$SETUP")
   ```

2. You need a number that allows outbound, has recording on and runs a published flow. A published
   flow has a `publishedRevisionId`. In the first list, look at `number`, `flowId`, `allowOutbound`
   and `isRecordingEnabled`.

   ```sh
   api "$SETUP" "$API/dids" | python3 -m json.tool
   api "$SETUP" "$API/flows" | python3 -m json.tool
   ```

   For a number that is not listed, create it with your number and flow in place of the two
   placeholders. Change a listed one with `PUT /dids/{didId}`, sending the whole number: a field left
   out takes its default.

   ```sh
   api "$SETUP" -d '{"number":"<your number>","flowId":"<flowId>","allowInbound":true,"allowOutbound":true,"isRecordingEnabled":true}' "$API/dids"
   ```

3. Issue the key that places the call and reads what happened:

   ```sh
   TEST_ID=$(api "$SETUP" -d '{"name":"first-call","scopes":["calls:create","calls:create:ai","history:read:all"]}' \
     "$API/api-keys" | python3 -c "$keep" "$TEST")
   ```

4. Place the call. `callId` is a UUIDv7 you make, so sending the same request again does not dial
   twice.

   ```sh
   DID='<your number>'
   TO='<the telephone to ring>'
   CALL_ID=$(python3 -c 'import os,time,uuid; b=bytearray(int(time.time()*1000).to_bytes(6,"big")+os.urandom(10)); b[6]=0x70|b[6]&15; b[8]=0x80|b[8]&63; print(uuid.UUID(bytes=bytes(b)))')
   api "$TEST" -d "{\"callId\":\"$CALL_ID\",\"kind\":\"AI_OUTBOUND\",\"to\":\"$TO\",\"did\":\"$DID\"}" "$API/calls"
   ```

   An answer with an `error` means nothing was dialled: put it right before you go on.

5. Answer the telephone, talk to the bot, and hang up. The CDR answers 404 until the call has ended.
   A recorded call then reads `recordingState: PENDING` until its recording is stored, or `FAILED`
   when that has not happened within 10 minutes of the call's end.

   ```sh
   until api "$TEST" "$API/cdrs/$CALL_ID" | grep -q '"recordingState"'; do sleep 5; done
   while api "$TEST" "$API/cdrs/$CALL_ID" | grep -q '"recordingState":"PENDING"'; do sleep 10; done
   ```

6. Look at `status`, `hangupCause`, `billSec` and `recordingState`, then at what was said and, when
   the state is `STORED`, at the recording:

   ```sh
   api "$TEST" "$API/cdrs/$CALL_ID" | python3 -m json.tool
   api "$TEST" "$API/calls/$CALL_ID/transcript" | python3 -m json.tool
   REC=$(api "$TEST" "$API/calls/$CALL_ID/recordings" | python3 -c 'import json,sys; print(json.load(sys.stdin)["items"][0]["id"])')
   api "$TEST" -L -o "$HOME/first-call.wav" "$API/recordings/$REC/audio"
   ```

7. Revoke both keys and remove their files:

   ```sh
   api "$SETUP" -X POST "$API/api-keys/$TEST_ID/revoke"
   api "$SETUP" -X POST "$API/api-keys/$SETUP_ID/revoke"
   rm "$SETUP" "$TEST"
   ```

## Test numbers and the carrier's own limits

A team that tests campaigns on its own phones can put those numbers on the list of test numbers
(`/test-numbers`), and neither the cross-campaign frequency window (`AICC_CAMPAIGN_FREQUENCY_WINDOW`)
nor the daily dial cap (`AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY`, below) then holds them back.
That exemption is the application's alone. A carrier
line often limits calls to one callee by itself (a number of calls to one callee per hour or per
day), and that limit still applies to a test number unless the carrier exempts the number too: a
test campaign that dials the same few phones many times can be refused by the trunk even though the
application lets it through. In particular a test number's 4th dial of the day is sent even with the
default cap of 3, and a line that refuses the 4th call of the day refuses it. Ask the carrier to
exempt the numbers, or keep the test volume under its limit.

## Line limits to set at bring-up

Set the application's own limits to match the line's, so a campaign waits instead of being refused:

- `AICC_CAMPAIGN_FREQUENCY_WINDOW` (default `24h`): how long after one campaign reached a number no
  other campaign dials it.
- `AICC_OUTBOUND_MAX_DIALS_PER_NUMBER_PER_DAY` (default `3`, `0` turns it off): the most dials to one
  callee number in the contact's local day, counting every campaign, every attempt (a no-answer, a
  retry after a system failure, an attempt in flight) and ad-hoc outbound calls. A campaign contact
  whose number has reached it is not dialled: it waits for its calling window on the next local day
  and spends no attempt. Set it to the lowest per-callee daily limit the carrier enforces; a
  development setup that dials one phone repeatedly needs `0`. Ad-hoc dials made before the cap
  existed are not counted.

## A called-number prefix

Some trunks route a call only when the called number carries a prefix the
carrier assigned, for example `a1b2cc13800000000` for `13800000000`. Put the
prefix on the gateway, not in the dial string:

```xml
<gateway name="pstn_gateway">
  <param name="proxy" value="…"/>
  <param name="destination-prefix" value="a1b2cc"/>
</gateway>
```

- `destination-prefix` puts the string in front of the user part of the
  Request-URI and of the To header of every call dialled through that gateway.
  It changes nothing else: the leg's called number stays the plain number, so
  the API's `to`, the party numbers, every event, the CDR's `toNumber`, the
  webhook and contact matching all keep it. The prefix exists only on the SIP
  wire towards the trunk.
- `AICC_OUTBOUND_ENDPOINT` stays `sofia/gateway/pstn_gateway/%s`, and dialplan
  rules bridge `sofia/gateway/pstn_gateway/$1`. Neither carries the prefix.
  A prefix in the dial string becomes part of the leg's destination number: it
  shows up in party numbers, the CDR's `toNumber` and the webhook, and a call
  no longer matches its contact, which is compared by exact number.
- Do not put the prefix in the number given to the API either: a number with
  letters is refused, and a numeric prefix would be stored as part of the
  number.
- It applies to every outbound call through the gateway: an AI outbound call, a
  campaign attempt, an agent's outbound call and a transfer to an outside
  number.
- `AICC_OUTBOUND_DIAL_FORM` is the form the trunk expects after the prefix:
  `NATIONAL` for a trunk that takes national numbers, so a contact imported as
  `+8613900000001` goes out as `a1b2cc13900000001`.
- Apply a changed gateway between calls: `sofia profile external killgw
  pstn_gateway`, then `sofia profile external rescan`, both with
  `docker compose exec freeswitch fs_cli -P 18021 -p <ESL_PASSWORD> -x "…"`.
  Or restart the switch. A call already up keeps the form it was placed with.
- Check it on the wire: `sofia global siptrace on`, place one call, read the
  INVITE (the Request-URI and To users are the prefix plus the number), then
  `sofia global siptrace off`. Trace output is verbose; leave it on only for
  that call.
- Limits:
  - Letters and digits only. Any other character in a SIP URI user needs
    escaping.
  - Inbound is untouched. A trunk that also prefixes the numbers it sends
    needs a dialplan rule before `public/05_aicc.xml` that removes the prefix;
    that is not covered here.

## A campaign that pauses as CARRIER_REFUSED_NUMBERS

A carrier that answers every INVITE with a 404 or a 484 because the number is
in the wrong form, or lacks the `destination-prefix`, looks exactly like a
list of numbers that do not exist. After `AICC_CARRIER_REFUSAL_BREAKER_COUNT`
such refusals in a row (default 20) the campaign pauses as
`CARRIER_REFUSED_NUMBERS` and the contacts the carrier refused go back to the
waiting list. Check `AICC_OUTBOUND_DIAL_FORM` and the gateway's
`destination-prefix` as above, apply the change, then resume: those numbers are
dialled again. A number the carrier refuses a second time is settled as an
invalid number for good and does not pause the campaign again.

## A carrier that ends an unanswered call itself

Some carriers give up on an unanswered call before the application's own ring
timeout and end it themselves while the customer's phone is still ringing. The
ring timeout of a campaign call is always the campaign's `ringTimeoutSec`;
`AICC_OUTBOUND_RING_TIMEOUT` (45 s by default) applies only to a call placed
without one of its own, such as a single AI call or a click-to-dial. A carrier
ends such a call in one of two ways:

- with a final `408 Request Timeout`, which the switch reports with the hangup
  cause `RECOVERY_ON_TIMER_EXPIRE`;
- with a final `487 Request Terminated` of its own, without any CANCEL from the
  switch, which the switch reports with the hangup cause `ORIGINATOR_CANCEL`.
  What makes a network end a call this way (its own ring timer, a customer
  who declines) cannot be told from the application's side.

How the application treats them:

- A call that rang and then ended with a 408 from the carrier counts as
  `NO_ANSWER` from the release after v0.8.6; one that rang and then ended with
  the carrier's own 487 counts as `NO_ANSWER` from the release after v0.8.7. A
  campaign retries it by the campaign's usual rules and counts it against
  `maxAttempts`, exactly like a call the application itself cancelled at its
  ring timeout, and a run of them does not pause the campaign. Nothing needs to
  be configured.
- Before those releases such calls were treated as a system failure. A campaign
  retried them within minutes without spending `maxAttempts`, and a long run of
  them could pause the campaign as a trunk outage. Lowering the campaign's ring
  timeout below the carrier's own timer, so that the application's cancel came
  first, worked around the 408; it is no longer needed and can be removed.
- The call detail shows what the carrier did: `ringSec` counts from the first
  180 or 183 the carrier sent, and the call's `tech` carries `sipStatus` (the
  status the carrier ended the call with), `ringStartedAt` (when it first rang)
  and `endedBy` (`PEER` when the carrier ended the call, `PLATFORM` when the
  application did, for example at its ring timeout). A 408 or a 487 without any
  ringing before it is still treated as a failure of the line, since nothing
  shows the customer's phone was reached.
- The application log's `ai outbound placed` line carries `ringTimeoutSec`, the
  ring timeout the call was placed with, so a call ended by the carrier before
  that time can be told from one the application cancelled.
