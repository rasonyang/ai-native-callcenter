// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const (
	errorTranscriptText = "[ERROR: Failed to create agent for this step]"
	errorTranscriptWarn = "the provider's error text arrived as the output transcript"
	errorTranscriptDone = "the response whose output transcript was the provider's error text ended"
)

// errorTranscriptCount reads aicc_provider_error_transcript_total for one
// provider from the one meter reader the provider tests share.
func errorTranscriptCount(t *testing.T, provider string) int64 {
	t.Helper()
	setUnansweredReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(unansweredReader)))
	})
	var rm metricdata.ResourceMetrics
	if err := unansweredReader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "aicc_provider_error_transcript_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if p, _ := dp.Attributes.Value("provider"); p.AsString() == provider {
					total += dp.Value
				}
			}
		}
	}
	return total
}

// logLine returns the single log line at level that contains phrase.
func logLine(t *testing.T, logs *syncBuffer, level, phrase string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level="+level) && strings.Contains(line, phrase) {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d %s lines containing %q, want 1:\n%s", len(found), level, phrase, logs.String())
	}
	return found[0]
}

// startTranscriptCall starts a session whose opening turn has ended, on a fake
// that accepts the session and sends only what the test tells it to.
func startTranscriptCall(t *testing.T, profile Profile) (*fakeProvider, *Realtime, *syncBuffer) {
	t.Helper()
	f := newFakeProvider(t, acceptSession)
	session, logs := loggedSession(t, f, profile)
	if err := session.Start(t.Context(), basicConfig()); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	f.send(map[string]any{"type": "response.created",
		"response": map[string]any{"id": "resp_opening"}})
	awaitEvent(t, session, EventTypeResponseStarted)
	f.send(map[string]any{"type": "response.done",
		"response": map[string]any{"status": statusCompleted}})
	awaitEvent(t, session, EventTypeResponseDone)
	return f, session, logs
}

// eventsBeforeEnd returns every event before one of type end.
func eventsBeforeEnd(t *testing.T, session *Realtime, end EventType) []Event {
	t.Helper()
	var out []Event
	for {
		event := nextEvent(t, session)
		if event.Type == end {
			return out
		}
		out = append(out, event)
	}
}

func outputTranscripts(events []Event) []Event {
	var out []Event
	for _, event := range events {
		if event.Type == EventTypeOutputTranscript {
			out = append(out, event)
		}
	}
	return out
}

// transcriptProfile names a profile and both wire names for its output
// transcript: the older response.audio_transcript.* qwen sends and the newer
// response.output_audio_transcript.* OpenAI sends.
type transcriptProfile struct {
	name       string
	profile    Profile
	deltaEvent string
	doneEvent  string
}

var transcriptProfiles = []transcriptProfile{
	{"qwen", QwenProfile(), "response.audio_transcript.delta", "response.audio_transcript.done"},
	{"openai", OpenAIProfile(), "response.output_audio_transcript.delta", "response.output_audio_transcript.done"},
}

// #788: the provider's error marker arriving as a response's output transcript
// is not the bot's words. It is dropped whole, logged once at WARN and counted
// once, whether it arrives as one final or split across deltas, with or
// without audio, and whatever status the response ends with.
func TestAnErrorTranscriptIsDroppedAsOneFinalOrSplitDeltas(t *testing.T) {
	parts := []string{"[", "ERROR: Fai", "led to create agent for this step]"}
	for _, tp := range transcriptProfiles {
		for _, shape := range []string{"final", "deltas"} {
			for _, hasAudio := range []bool{false, true} {
				for _, status := range []string{statusCompleted, statusCancelled, "failed"} {
					name := fmt.Sprintf("%s/%s/hasAudio=%v/status=%s", tp.name, shape, hasAudio, status)
					t.Run(name, func(t *testing.T) {
						f, session, logs := startTranscriptCall(t, tp.profile)
						before := errorTranscriptCount(t, tp.profile.Name)
						responseID := "resp_error"
						f.send(map[string]any{"type": "response.created",
							"response": map[string]any{"id": responseID}})
						awaitEvent(t, session, EventTypeResponseStarted)
						if hasAudio {
							f.send(map[string]any{"type": "response.audio.delta",
								"delta": base64.StdEncoding.EncodeToString(make([]byte, 320))})
							awaitEvent(t, session, EventTypeAudioDelta)
						}
						if shape == "final" {
							f.send(map[string]any{"type": tp.doneEvent, "transcript": errorTranscriptText})
						} else {
							for _, part := range parts {
								f.send(map[string]any{"type": tp.deltaEvent, "delta": part})
							}
							f.send(map[string]any{"type": tp.doneEvent, "transcript": errorTranscriptText})
						}
						f.send(map[string]any{"type": "response.done",
							"response": map[string]any{"id": responseID, "status": status}})
						end := EventTypeResponseDone
						if status == statusCancelled {
							end = EventTypeInterrupted
						}
						seen := eventsBeforeEnd(t, session, end)
						if outputs := outputTranscripts(seen); len(outputs) != 0 {
							t.Errorf("an OUTPUT_TRANSCRIPT event was emitted for the error text: %+v", outputs)
						}
						if got := countWarnings(logs, ""); got != 1 {
							t.Errorf("%d WARN lines, want 1:\n%s", got, logs.String())
						}
						warn := logLine(t, logs, "WARN", errorTranscriptWarn)
						if !strings.Contains(warn, "responseId="+responseID) {
							t.Errorf("WARN has no response id %q: %s", responseID, warn)
						}
						if want := fmt.Sprintf("hasResponseAudio=%v", hasAudio); !strings.Contains(warn, want) {
							t.Errorf("WARN does not say %s: %s", want, warn)
						}
						if !strings.Contains(warn, errorTranscriptText) {
							t.Errorf("WARN does not carry the transcript text: %s", warn)
						}
						done := logLine(t, logs, "INFO", errorTranscriptDone)
						if !strings.Contains(done, "status="+status) {
							t.Errorf("response.done line does not say status=%s: %s", status, done)
						}
						if want := fmt.Sprintf("hasResponseAudio=%v", hasAudio); !strings.Contains(done, want) {
							t.Errorf("response.done line does not say %s: %s", want, done)
						}
						if got := errorTranscriptCount(t, tp.profile.Name) - before; got != 1 {
							t.Errorf("aicc_provider_error_transcript_total rose by %d, want 1", got)
						}
					})
				}
			}
		}
	}
}

// The WARN carries no more than 200 characters of the transcript.
func TestTheErrorTranscriptWarnCutsTheTextTo200Characters(t *testing.T) {
	long := "[ERROR: " + strings.Repeat("错", 300) + "]"
	f, session, logs := startTranscriptCall(t, QwenProfile())
	f.send(map[string]any{"type": "response.created",
		"response": map[string]any{"id": "resp_long"}})
	awaitEvent(t, session, EventTypeResponseStarted)
	f.send(map[string]any{"type": "response.audio_transcript.done", "transcript": long})
	f.send(map[string]any{"type": "response.done",
		"response": map[string]any{"id": "resp_long", "status": statusCompleted}})
	eventsBeforeEnd(t, session, EventTypeResponseDone)

	warn := logLine(t, logs, "WARN", errorTranscriptWarn)
	runes := []rune(long)
	if want := string(runes[:200]); !strings.Contains(warn, want) {
		t.Errorf("WARN does not contain the first 200 characters: %s", warn)
	}
	if cut := string(runes[:201]); strings.Contains(warn, cut) {
		t.Errorf("WARN contains more than 200 characters: %s", warn)
	}
}

// The response after an error transcript is ordinary: its deltas and final
// arrive unchanged, with nothing of the marker prepended to them.
func TestAnOrdinaryResponseAfterAnErrorTranscriptIsUnchanged(t *testing.T) {
	for _, tp := range transcriptProfiles {
		t.Run(tp.name, func(t *testing.T) {
			f, session, logs := startTranscriptCall(t, tp.profile)
			before := errorTranscriptCount(t, tp.profile.Name)

			f.send(map[string]any{"type": "response.created",
				"response": map[string]any{"id": "resp_error"}})
			awaitEvent(t, session, EventTypeResponseStarted)
			f.send(map[string]any{"type": tp.doneEvent, "transcript": errorTranscriptText})
			f.send(map[string]any{"type": "response.done",
				"response": map[string]any{"id": "resp_error", "status": statusCompleted}})
			if seen := eventsBeforeEnd(t, session, EventTypeResponseDone); len(outputTranscripts(seen)) != 0 {
				t.Fatalf("the error response emitted a transcript: %+v", seen)
			}

			deltas := []string{"您好，", "请问有什么", "可以帮您？"}
			final := strings.Join(deltas, "")
			f.send(map[string]any{"type": "response.created",
				"response": map[string]any{"id": "resp_next"}})
			awaitEvent(t, session, EventTypeResponseStarted)
			var seen []Event
			for _, delta := range deltas {
				f.send(map[string]any{"type": tp.deltaEvent, "delta": delta})
				seen = append(seen, nextEvent(t, session))
			}
			f.send(map[string]any{"type": tp.doneEvent, "transcript": final})
			seen = append(seen, nextEvent(t, session))
			f.send(map[string]any{"type": "response.done",
				"response": map[string]any{"id": "resp_next", "status": statusCompleted}})
			eventsBeforeEnd(t, session, EventTypeResponseDone)

			outputs := outputTranscripts(seen)
			if len(outputs) != len(deltas)+1 {
				t.Fatalf("got %d transcript events, want %d: %+v", len(outputs), len(deltas)+1, outputs)
			}
			for i, delta := range deltas {
				if outputs[i].Text != delta || outputs[i].IsFinal {
					t.Errorf("delta %d = %q final=%v, want %q non-final", i, outputs[i].Text, outputs[i].IsFinal, delta)
				}
			}
			last := outputs[len(deltas)]
			if last.Text != final || !last.IsFinal {
				t.Errorf("final = %q final=%v, want %q final", last.Text, last.IsFinal, final)
			}
			for _, event := range outputs {
				if strings.Contains(event.Text, "[ERROR:") {
					t.Errorf("the ordinary response carried the marker text: %q", event.Text)
				}
			}
			if got := countWarnings(logs, ""); got != 1 {
				t.Errorf("%d WARN lines after marker and ordinary response, want 1:\n%s", got, logs.String())
			}
			if got := errorTranscriptCount(t, tp.profile.Name) - before; got != 1 {
				t.Errorf("aicc_provider_error_transcript_total rose by %d, want 1", got)
			}
		})
	}
}

// #788 review: the marker check belongs to one transcript item, not one
// response. A response that speaks two items resets the hold at the first
// item's done, so the second item's deltas are held and its marker is dropped
// while the first item's words pass unchanged.
func TestOneResponseWithTwoSpokenItemsResetsTheTranscriptHold(t *testing.T) {
	for _, tp := range transcriptProfiles {
		t.Run(tp.name, func(t *testing.T) {
			f, session, logs := startTranscriptCall(t, tp.profile)
			before := errorTranscriptCount(t, tp.profile.Name)
			f.send(map[string]any{"type": "response.created",
				"response": map[string]any{"id": "resp_two_items"}})
			awaitEvent(t, session, EventTypeResponseStarted)

			f.send(map[string]any{"type": "response.output_item.added",
				"item": map[string]any{"id": "item_1", "type": "message"}})
			firstDeltas := []string{"您好，", "请问有什么可以帮您？"}
			firstFinal := strings.Join(firstDeltas, "")
			for _, delta := range firstDeltas {
				f.send(map[string]any{"type": tp.deltaEvent, "item_id": "item_1", "delta": delta})
				event := nextEvent(t, session)
				if event.Type != EventTypeOutputTranscript || event.Text != delta || event.IsFinal {
					t.Errorf("first item delta event = %+v, want %q non-final", event, delta)
				}
			}
			f.send(map[string]any{"type": tp.doneEvent, "item_id": "item_1", "transcript": firstFinal})
			if final := nextEvent(t, session); final.Type != EventTypeOutputTranscript ||
				final.Text != firstFinal || !final.IsFinal {
				t.Errorf("first item final event = %+v, want %q final", final, firstFinal)
			}

			f.send(map[string]any{"type": "response.output_item.added",
				"item": map[string]any{"id": "item_2", "type": "message"}})
			for _, part := range []string{"[", "ERROR: Fai", "led to create agent for this step]"} {
				f.send(map[string]any{"type": tp.deltaEvent, "item_id": "item_2", "delta": part})
			}
			f.send(map[string]any{"type": tp.doneEvent,
				"item_id": "item_2", "transcript": errorTranscriptText})
			f.send(map[string]any{"type": "response.done",
				"response": map[string]any{"id": "resp_two_items", "status": statusCompleted}})
			seen := eventsBeforeEnd(t, session, EventTypeResponseDone)
			if outputs := outputTranscripts(seen); len(outputs) != 0 {
				t.Errorf("the marker item emitted OUTPUT_TRANSCRIPT: %+v", outputs)
			}
			if got := countWarnings(logs, ""); got != 1 {
				t.Errorf("%d WARN lines, want 1:\n%s", got, logs.String())
			}
			if got := errorTranscriptCount(t, tp.profile.Name) - before; got != 1 {
				t.Errorf("aicc_provider_error_transcript_total rose by %d, want 1", got)
			}
		})
	}
}

// Control: ordinary transcripts pass through exactly as on main. These pass
// without the fix too; they guard against delaying ordinary words or treating
// a transcript that merely starts like the marker but is not one as an error.
func TestControlOrdinaryOutputTranscriptsPassThroughUnchanged(t *testing.T) {
	cases := []struct {
		name        string
		deltas      []string
		transparent bool
	}{
		{"three deltas", []string{"您好，", "请问有什么", "可以帮您？"}, true},
		{"ERROR in the middle", []string{"请稍等，", "让我查一下 ERROR ", "日志。"}, true},
		{"bracket greeting", []string{"[笑] ", "好的。"}, true},
		{"starts like [ERROR: but is ordinary", []string{"[ERR", "OR: x] ", "好的，", "我帮您查一下。"}, false},
	}
	for _, tp := range transcriptProfiles {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/control/%s", tp.name, tc.name), func(t *testing.T) {
				f, session, logs := startTranscriptCall(t, tp.profile)
				before := errorTranscriptCount(t, tp.profile.Name)
				final := strings.Join(tc.deltas, "")
				f.send(map[string]any{"type": "response.created",
					"response": map[string]any{"id": "resp_ordinary"}})
				awaitEvent(t, session, EventTypeResponseStarted)

				if tc.transparent {
					for _, delta := range tc.deltas {
						f.send(map[string]any{"type": tp.deltaEvent, "delta": delta})
						event := nextEvent(t, session)
						if event.Type != EventTypeOutputTranscript || event.Text != delta || event.IsFinal {
							t.Errorf("immediate delta event = %+v, want %q non-final", event, delta)
						}
					}
					f.send(map[string]any{"type": tp.doneEvent, "transcript": final})
					event := nextEvent(t, session)
					if event.Type != EventTypeOutputTranscript || event.Text != final || !event.IsFinal {
						t.Errorf("final event = %+v, want %q final", event, final)
					}
					f.send(map[string]any{"type": "response.done",
						"response": map[string]any{"id": "resp_ordinary", "status": statusCompleted}})
					eventsBeforeEnd(t, session, EventTypeResponseDone)
				} else {
					for _, delta := range tc.deltas {
						f.send(map[string]any{"type": tp.deltaEvent, "delta": delta})
					}
					f.send(map[string]any{"type": tp.doneEvent, "transcript": final})
					f.send(map[string]any{"type": "response.done",
						"response": map[string]any{"id": "resp_ordinary", "status": statusCompleted}})
					seen := eventsBeforeEnd(t, session, EventTypeResponseDone)
					outputs := outputTranscripts(seen)
					var deltaText strings.Builder
					var finals []Event
					for _, event := range outputs {
						if event.IsFinal {
							finals = append(finals, event)
						} else {
							deltaText.WriteString(event.Text)
						}
					}
					if deltaText.String() != final {
						t.Errorf("joined deltas = %q, want the final %q", deltaText.String(), final)
					}
					if len(finals) != 1 || finals[0].Text != final {
						t.Errorf("final events = %+v, want one %q", finals, final)
					}
				}
				if got := countWarnings(logs, ""); got != 0 {
					t.Errorf("%d WARN lines for an ordinary transcript, want 0:\n%s", got, logs.String())
				}
				if strings.Contains(logs.String(), errorTranscriptDone) {
					t.Errorf("an ordinary transcript logged the response.done error line:\n%s", logs.String())
				}
				if got := errorTranscriptCount(t, tp.profile.Name) - before; got != 0 {
					t.Errorf("aicc_provider_error_transcript_total rose by %d, want 0", got)
				}
			})
		}
	}
}
