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
