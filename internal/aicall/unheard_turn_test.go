// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// A turn the caller heard none of (#754), at the session: the final BOT_SAID of
// a turn the provider cancelled before a frame of its audio was queued is
// flagged unheard, whichever of the transcript and the cancellation is
// reported first. A turn that played, in full or in part, is never flagged.
//

// botFinals collects the final BOT_SAIDs a session emits.
type botFinals struct {
	mu     sync.Mutex
	finals []Event
}

func collectBotFinals(session *Session) *botFinals {
	c := &botFinals{}
	go func() {
		for event := range session.Events() {
			if event.Type == EventTypeBotSaid && event.IsFinal {
				c.mu.Lock()
				c.finals = append(c.finals, event)
				c.mu.Unlock()
			}
		}
	}()
	return c
}

func (c *botFinals) await(t *testing.T, n int) []Event {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		got := append([]Event(nil), c.finals...)
		c.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("%d final transcripts, want %d", len(c.finals), n)
	return nil
}

func TestTheFinalOfATurnCancelledWithNoAudioIsFlaggedUnheardInEitherOrder(t *testing.T) {
	cancelled := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，再见。", IsFinal: true}
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	for name, order := range map[string][]provider.Event{
		"the final first":        {started, final, cancelled},
		"the cancellation first": {started, cancelled, final},
	} {
		t.Run(name, func(t *testing.T) {
			session, _, model := startBridgeModel(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1}, nil)
			awaitBridgeEvent(t, session, EventTypeReady)
			got := collectBotFinals(session)
			for _, event := range order {
				model.events <- event
			}
			finals := got.await(t, 1)
			if !finals[0].isUnheard {
				t.Errorf("the final of a turn cancelled with no audio was not flagged unheard: %+v", finals[0])
			}
		})
	}
}

func TestTheFinalOfATurnThatPlayedIsNeverFlaggedUnheard(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，再见。", IsFinal: true}
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	audio := provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	done := provider.Event{Type: provider.EventTypeResponseDone}
	for name, order := range map[string][]provider.Event{
		"played in full":                      {started, audio, final, done},
		"played in full, final after audio":   {started, final, audio, done},
		"a cut that played part of it":        {started, audio, final, cut},
		"a cut, the final after it":           {started, audio, cut, final},
		"ended with no audio and no cancel":   {started, final, done},
		"the final long after the turn ended": {started, done, final},
	} {
		t.Run(name, func(t *testing.T) {
			session, _, model := startBridgeModel(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1}, nil)
			awaitBridgeEvent(t, session, EventTypeReady)
			got := collectBotFinals(session)
			for _, event := range order {
				model.events <- event
			}
			finals := got.await(t, 1)
			if finals[0].isUnheard {
				t.Errorf("a turn the caller heard was flagged unheard: %+v", finals[0])
			}
			if finals[0].Text != final.Text {
				t.Errorf("text = %q", finals[0].Text)
			}
		})
	}
}

// A turn that never ends is not held for ever: the next turn beginning, or the
// model's session closing, publishes what was held, as heard.
func TestAFinalHeldForATurnThatNeverEndsIsPublishedWhenTheNextTurnBegins(t *testing.T) {
	session, _, model := startBridgeModel(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1}, nil)
	awaitBridgeEvent(t, session, EventTypeReady)
	got := collectBotFinals(session)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "你好。", IsFinal: true}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "还在吗？", IsFinal: true}
	model.events <- provider.Event{Type: provider.EventTypeClosed}
	finals := got.await(t, 2)
	for _, f := range finals {
		if f.isUnheard {
			t.Errorf("%q flagged unheard", f.Text)
		}
	}
}

// pcmTone is ms of an audible tone as the qwen profile's 24 kHz PCM16 (what a
// provider sends), pcmSilence the same length of digital silence.
func pcmTone(ms int) []byte {
	n := 24 * ms
	out := make([]byte, 2*n)
	for i := range n {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
		out[2*i], out[2*i+1] = byte(v), byte(v>>8)
	}
	return out
}

func pcmSilence(ms int) []byte { return make([]byte, 2*24*ms) }

// g711Frames is ms of G.711 in a law, as the OpenAI profile hands it to the
// leg unchanged: a tone, silence, or near-silence (amplitude 1).
func g711Frames(law media.Law, ms int, kind string) []byte {
	n := 8 * ms
	samples := make([]int16, n)
	for i := range samples {
		switch kind {
		case "tone":
			samples[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/8000))
		case "near":
			samples[i] = int16(1 - 2*(i%2))
		}
	}
	return law.Encode(nil, samples)
}

// startBridgeLaw is startBridgeModel on a leg of a chosen law.
func startBridgeLaw(t *testing.T, profile provider.Profile, law media.Law) (*Session, *fakeModel) {
	session, _, model := startBridgeLawLeg(t, profile, law)
	return session, model
}

func startBridgeLawLeg(t *testing.T, profile provider.Profile, law media.Law) (*Session, *fakeLeg, *fakeModel) {
	t.Helper()
	leg := newFakeLeg(law)
	model := newFakeModel()
	session, err := New(leg, model, withoutToolTalkHold(profile), Config{
		BargeGuard: -1, NoInput: -1,
		Session: provider.SessionConfig{Instructions: "answer the phone", Turn: provider.DefaultTurnDetection()},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })
	awaitBridgeEvent(t, session, EventTypeReady)
	return session, leg, model
}

// A turn that queued only silence (the model's leading silence, digital zero or
// near it) and was cut is a turn nobody heard, in either order; one audible
// frame makes it heard.
func TestATurnThatQueuedOnlySilenceAndWasCutIsUnheardInEitherOrder(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，先不打扰了。", IsFinal: true}
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for _, law := range []media.Law{media.LawMu, media.LawAlaw} {
		for _, kind := range []string{"silence", "near", "tone"} {
			audio := provider.Event{Type: provider.EventTypeAudioDelta, Audio: g711Frames(law, 100, kind)}
			wantUnheard := kind != "tone"
			for name, order := range map[string][]provider.Event{
				"final first, then audio, then the cut": {started, final, audio, cut},
				"audio, final, cut":                     {started, audio, final, cut},
				"audio, cut, final":                     {started, audio, cut, final},
			} {
				t.Run(law.String()+"/"+kind+"/"+name, func(t *testing.T) {
					session, model := startBridgeLaw(t, provider.OpenAIProfile(), law)
					got := collectBotFinals(session)
					for _, event := range order {
						model.events <- event
					}
					finals := got.await(t, 1)
					if finals[0].isUnheard != wantUnheard {
						t.Errorf("isUnheard = %v, want %v", finals[0].isUnheard, wantUnheard)
					}
				})
			}
		}
	}
}

// A turn that ends normally having queued only silence is published as heard,
// as before.
func TestATurnThatEndsHavingQueuedOnlySilenceIsPublishedAsHeard(t *testing.T) {
	session, model := startBridgeLaw(t, provider.OpenAIProfile(), media.LawMu)
	got := collectBotFinals(session)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: g711Frames(media.LawMu, 100, "silence")}
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "你好。", IsFinal: true}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	if finals := got.await(t, 1); finals[0].isUnheard {
		t.Error("a turn that ended normally was flagged unheard")
	}
}

// What reached the caller decides whether a turn was heard, not what was
// queued (#754, the 6714 shape): the provider delivers audio faster than real
// time, so at a cut the queue holds a silent lead-in and audible frames behind
// it, and only the lead-in has gone out.
func TestATurnIsHeardOnlyOnceAnAudibleFrameWasSent(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，先不打扰了，再见。", IsFinal: true}
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for _, law := range []media.Law{media.LawMu, media.LawAlaw} {
		// 4 silent frames, then 5 audible ones, queued in one delta.
		delta := provider.Event{Type: provider.EventTypeAudioDelta,
			Audio: append(g711Frames(law, 80, "silence"), g711Frames(law, 100, "tone")...)}
		for _, tt := range []struct {
			name        string
			sent        int
			wantUnheard bool
		}{
			{"nothing sent", 0, true},
			{"only the silent lead-in sent", 2, true},
			{"all of the lead-in sent", 4, true},
			{"one audible frame sent", 5, false},
			{"all sent", 9, false},
		} {
			for order, events := range map[string][]provider.Event{
				"the final first": {final, cut},
				"the cut first":   {cut, final},
			} {
				t.Run(law.String()+"/"+tt.name+"/"+order, func(t *testing.T) {
					session, leg, model := startBridgeLawLeg(t, provider.OpenAIProfile(), law)
					leg.manual()
					got := collectBotFinals(session)
					model.events <- started
					model.events <- delta
					leg.awaitQueued(t, 9)
					leg.play(tt.sent)
					for _, event := range events {
						model.events <- event
					}
					finals := got.await(t, 1)
					if finals[0].isUnheard != tt.wantUnheard {
						t.Errorf("isUnheard = %v, want %v", finals[0].isUnheard, tt.wantUnheard)
					}
				})
			}
		}
	}
}

// The session's own barge-in flush settles the same fate: the provider's cancel
// that follows finds the turn already judged.
func TestABargeInFlushOverQueuedButUnsentAudioLeavesTheTurnUnheard(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，先不打扰了，再见。", IsFinal: true}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for _, tt := range []struct {
		name        string
		sent        int
		wantUnheard bool
	}{{"lead-in sent only", 2, true}, {"audible frame sent", 5, false}} {
		for order, events := range map[string][]provider.Event{
			"the final first": {final, {Type: provider.EventTypeSpeechStarted, ItemID: "u1"}, cut},
			"the final last":  {{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}, cut, final},
		} {
			t.Run(tt.name+"/"+order, func(t *testing.T) {
				session, leg, model := startBridgeLawLeg(t, provider.QwenProfile(), media.LawMu)
				leg.manual()
				got := collectBotFinals(session)
				model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
				model.events <- provider.Event{Type: provider.EventTypeAudioDelta,
					Audio: append(pcmSilence(80), pcmTone(100)...)}
				leg.awaitQueued(t, 8)
				leg.play(tt.sent)
				for _, event := range events {
					model.events <- event
				}
				finals := got.await(t, 1)
				if finals[0].isUnheard != tt.wantUnheard {
					t.Errorf("isUnheard = %v, want %v", finals[0].isUnheard, tt.wantUnheard)
				}
				if leg.clears() == 0 {
					t.Error("the leg's queue was never flushed: the barge-in path was not taken")
				}
			})
		}
	}
}

// A turn queued behind the previous turn's tail has sent nothing of its own
// until the tail is out: the tail is not its audio.
func TestAPreviousTurnsTailIsNotThisTurnsAudio(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，再见。", IsFinal: true}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for _, tt := range []struct {
		name        string
		sent        int
		wantUnheard bool
	}{{"the tail is playing", 6, true}, {"the tail is out and the turn's first frame with it", 11, false}} {
		t.Run(tt.name, func(t *testing.T) {
			session, leg, model := startBridgeLawLeg(t, provider.OpenAIProfile(), media.LawMu)
			leg.manual()
			got := collectBotFinals(session)
			model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: g711Frames(media.LawMu, 200, "tone")}
			model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: g711Frames(media.LawMu, 100, "tone")}
			leg.awaitQueued(t, 15)
			leg.play(tt.sent)
			model.events <- final
			model.events <- cut
			finals := got.await(t, 1)
			if finals[len(finals)-1].isUnheard != tt.wantUnheard {
				t.Errorf("isUnheard = %v, want %v", finals[len(finals)-1].isUnheard, tt.wantUnheard)
			}
		})
	}
}

// toneBytes is n bytes of audible provider-output PCM16 (440 Hz at 24 kHz): a
// fixture opening that plays, where zero bytes are silence and a turn that
// queues only silence has played nothing (#754, #798).
func toneBytes(n int) []byte {
	out := make([]byte, n)
	for i := 0; i+1 < n; i += 2 {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i/2)/24000))
		out[i], out[i+1] = byte(v), byte(v>>8)
	}
	return out
}
