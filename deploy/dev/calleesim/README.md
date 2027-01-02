# Conversation scenarios for a development stack

`conversations.zh.json` holds five callee scripts (L1 to L5) for the
development stack's flow `campaign_lead_followup` on DID 95072. Each script is
a `TURNS` uplink: a turn starts when the bot has been quiet, when the bot is
speaking, or after a fixed time, and plays synthesised speech, a tone or a
hang-up.

## Render the speech cache

The speech is not committed. On a host with the speech key and the provider
endpoint set in the shell (`ALIYUN_API_KEY` and `AICC_PROVIDER_ENDPOINT`), from
the repository root:

```sh
go run ./cmd/aicc-calleesim render -scenario deploy/dev/calleesim/conversations.zh.json
```

It writes each missing text as an 8 kHz mono 16-bit WAV into the audio cache
(`aicc-partysim` under the user's cache directory, or the directory named with
`-audio`). Running it again prints that nothing was rendered, and the
simulator then needs no key or network: it only reads the cache and refuses to
start when a text's audio is missing, naming the text and the voice.

## Run on the development stack

On the development machine itself, behind the trunk that routes the test
numbers to it over UDP, start the simulator with the address the switch can
reach:

```sh
go build -o /tmp/calleesim ./cmd/aicc-calleesim
/tmp/calleesim -listen <lan-ip>:5090 -advertise <lan-ip> -rtp-min 30000 -rtp-max 30100 \
  -http 127.0.0.1:8779 -scenario deploy/dev/calleesim/conversations.zh.json -out /tmp/record.json
```

The report is served at `http://127.0.0.1:8779/report`. Place the calls as AI
outbound calls through `POST /calls` with `kind` `AI_OUTBOUND`, the DID 95072
and the numbers in the scenario file, one at a time. Each case also has a
`byeAfterMs` backstop: 90 s, and 150 s for L3.

## A callee on a loudspeaker

An uplink of any kind takes an `echo`: what the callee hears is mixed into what
it sends, `delayMs` later and at `levelDb` against what was heard (0 is as loud,
negative is quieter). `afterMs` keeps the line clean for that long after media
starts, so that the bot's opening can play through and a later line is the first
the echo cuts:

```json
{"uplink": {"kind": "TURNS",
  "echo": {"delayMs": 400, "levelDb": -18, "afterMs": 9000},
  "turns": [{"when": "BOT_QUIET", "afterMs": 900, "text": "你好，你说吧。", "language": "zh"}]}}
```

The record's uplink stamps (`uplinkFirstFrameSentAfterInviteMs` and the turns'
sent times) are of the callee's own audio, never of an echo alone. The bot's log
says what its measurement made of it: `isEchoLikely` and `echoLagMs` on the
interruption lines, and `ai echo measurement` at the end of the call.

## Recognise what the callee heard

A behaviour with `isDownlinkKept: true` keeps its dialog's received audio as
one 8 kHz mono 16-bit WAV, written when the dialog ends into the directory of
the simulator's `-out` file and named on the dialog record as
`downlinkAudioFile` once the file is complete. A dialog that ended before
media started has none, and a scenario that asks for it needs `-out`. Only
behaviours that ask keep it; `conversations.zh.json` asks on L1 to L5.

After a call, `aicc-e2e hear` cuts the kept WAV at the record's audible runs
into stretches (runs joined across gaps under 1000 ms), recognises each stretch
with the product's batch recogniser, and judges the given lines against the
text:

```sh
go build -o /tmp/e2e ./cmd/aicc-e2e
/tmp/e2e hear -record /tmp/record.json -call '<dialog callId>' -language zh \
  -line '<the opening>' -line '<the closing line>' -out /tmp/heard.json
```

`-wav <file>` recognises any 8 kHz mono 16-bit WAV instead of a record's
dialog, measuring its runs by the simulator's rule. `hear` needs
`ALIYUN_API_KEY` and `AICC_PROVIDER_ENDPOINT` in the shell (as `render` does)
and is billed by audio minute; it never prints the key, the endpoint or a URL.
`-out` writes the same stretches and line verdicts as JSON as the command
prints, one line per stretch and one per line.
