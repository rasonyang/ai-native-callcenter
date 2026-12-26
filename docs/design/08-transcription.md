# Design 08 — Real-time transcription (as built)

## What shipped, and where it lives

| Piece | Where |
|---|---|
| The tap: the switch streams the agent's leg over its WebSocket | `freeswitch/` (`mod_audio_stream` in the image), `internal/streamin` |
| Recognition: the OpenAI-Realtime transcription client and the DashScope one | `internal/transcribe` |
| Ordering: one actor per call, `seq` allocated in receipt order, finals stored, partials never stored | `internal/transcript`, table `transcripts` (migration `00009`) |
| Post-call ASR of a recording, two channels, retry and a daily cap | `internal/postcall`, tables `call_transcriptions` / `call_transcription_segments` (migration `00035`) |
| The API | `GET /calls/{callId}/transcript?sinceSeq=&limit=` (`getCallTranscript`) |
| The stream | `CALL_TRANSCRIPT` (finals and partials) and `CALL_TRANSCRIPTION_STATE` (catalog in 04 §4) |
| The screens | `web/src/components/live-transcript.tsx` in the cockpit, `web/src/components/call-detail.tsx` on the CDR page |

Configuration is the `AICC_TRANSCRIPTION_*`, `AICC_STREAM_*`, `AICC_TRANSCRIBE_*`
and `AICC_POSTCALL_TRANSCRIBE_*` settings; `.env.example` is their registry and
their comments say what each one does. There is no partials switch: partials go
to the stream and never to the database, always.

## The module guard (the old §B.5 — `freeswitch/docker-entrypoint.sh` refers here)

The guarantee is deliberately **not** "the module is in the image" — that is a
property of whoever built the image, and a future image can drop it silently.
The guarantee is **a stack configured to transcribe cannot start without it**,
which survives changes to the image because it is checked at every boot.

| Configuration | Result |
|---|---|
| enabled, module absent | **refuses to start**, exit 1, naming what would otherwise happen |
| disabled, module absent | starts, exit 0, logs "live transcription disabled" |
| enabled, module present | starts, exit 0, and `<load module="mod_audio_stream"/>` is in `modules.conf.xml` |
