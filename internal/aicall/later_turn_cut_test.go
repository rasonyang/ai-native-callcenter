// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// #1030, #1038: caller speech over audio an earlier turn queued is judged by
// what the caller hears, whatever response has started since.
//

const englishOpeningLine = "Hello, this is the renewals desk. Renewing now is twenty percent off, would you like it?"

// laterRig is a tailRig with the words of its call's language.
type laterRig struct{ tailRig }

// newLaterRig is a rig on profile in lang; isOffer has the flow declare
// global.isOfferInOpening.
func newLaterRig(t *testing.T, profile provider.Profile, lang string, isOffer bool) laterRig {
	t.Helper()
	logs := &syncBuffer{}
	opts := leadRigOptions{profile: profile, lang: lang, opening: heldOpeningLine, sessionLogs: logs, bargeGuard: time.Hour}
	if lang == "en" {
		opts.opening = englishOpeningLine
	}
	if isOffer {
		opts.opening, opts.flow = twoPartOpeningLine, offerLeadFlowOf(true)
	}
	r := laterRig{tailRig{&guardedOpeningRig{sessionLogs: logs, leadRig: newLeadRig(t, opts)}}}
	r.leg.manual()
	return r
}

// notes has a response call a tool the lead guard does not judge and say
// nothing. It is left open.
func (r laterRig) notes(t *testing.T) {
	t.Helper()
	before := len(r.model.recordedToolResults())
	r.started()
	r.call("fc_note", "note", `{"value":"x"}`)
	r.result(t, before+1)
}

// partial sends a partial transcript of item.
func (r laterRig) partial(item, text string) {
	r.send(provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: text})
}

// says has the callee say words, with the first letters of them as a partial
// transcript when isPartial.
func (r laterRig) says(item, words string, isPartial bool) {
	r.speechStarted(item)
	if isPartial {
		runes := []rune(words)
		r.partial(item, string(runes[:(len(runes)+1)/2]))
	}
	r.speechStopped(item)
	r.final(item, words)
}

// awaitEnded waits until the turn in progress has ended.
func (r laterRig) awaitEnded(t *testing.T) {
	t.Helper()
	r.ended()
	waitFor(t, "the turn to end", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return !r.session.isResponding
	})
}

// What is playing when the callee speaks. Each leaves most of it queued, with
// its response ended, and returns how often the opening has been said again.
var playing = []struct {
	name      string
	isOpening bool
	start     func(t *testing.T, r laterRig) (replays int)
}{
	{"the opening", true, func(t *testing.T, r laterRig) int {
		r.telling(t, 1, false)
		return 0
	}},
	{"a replay, the budget spent", true, func(t *testing.T, r laterRig) int {
		r.telling(t, 1, false)
		r.guardPasses()
		r.callerSpoke("u1")
		waitFor(t, "the opening to be cut", func() bool { return r.leg.Pending() == 0 })
		r.started()
		r.final("u1", "喂？")
		waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) == 1 })
		r.awaitEnded(t)
		r.telling(t, 3, true)
		return 1
	}},
	{"an ordinary turn", false, func(t *testing.T, r laterRig) int {
		r.telling(t, 1, false)
		r.leg.play(r.leg.Pending())
		r.awaitOpeningHeard(t)
		r.started()
		r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "续约后每月多送一百分钟通话。", IsFinal: true})
		r.audio(200)
		r.leg.awaitQueued(t, 198)
		r.awaitEnded(t)
		return 0
	}},
}

// What has started since, on an engine that cuts by itself, and how the callee
// then cuts.
var laterTurns = []struct {
	name string
	say  func(t *testing.T, r laterRig, item string)
}{
	{"tool only, ended", func(t *testing.T, r laterRig, item string) {
		r.notes(t)
		r.awaitEnded(t)
		r.callerSpoke(item)
	}},
	{"tool only, open, speech first", func(t *testing.T, r laterRig, item string) {
		r.notes(t)
		r.speechThenCut(item)
	}},
	{"tool only, open, cut first", func(t *testing.T, r laterRig, item string) {
		r.notes(t)
		r.cutThenSpeech(item)
	}},
	{"a reply, ended", func(t *testing.T, r laterRig, item string) {
		r.replies(t)
		r.awaitEnded(t)
		r.callerSpoke(item)
	}},
	{"a reply, open, speech first", func(t *testing.T, r laterRig, item string) {
		r.replies(t)
		r.speechThenCut(item)
	}},
	{"a reply, open, cut first", func(t *testing.T, r laterRig, item string) {
		r.replies(t)
		r.cutThenSpeech(item)
	}},
}

// eachLaterCut runs f for every flow, playing audio, later turn and word, those
// of ordinaryWords over an ordinary turn, with the callee's speech u2 sent over
// it, past the barge-in guard as it was measured before the later turn began.
func eachLaterCut(t *testing.T, ordinaryWords []string, f func(t *testing.T, r laterRig, isOpening bool, replays int, words string)) {
	openingWords := []string{"喂？", "好的", "", "我不需要"}
	for _, isOffer := range []bool{false, true} {
		flowName := "plain flow"
		if isOffer {
			flowName = "offer in opening"
		}
		for _, p := range playing {
			caseWords := openingWords
			if !p.isOpening {
				caseWords = ordinaryWords
			}
			for _, l := range laterTurns {
				for _, words := range caseWords {
					t.Run(strings.Join([]string{flowName, p.name, l.name, "words=" + words}, "/"), func(t *testing.T) {
						t.Parallel()
						r := newLaterRig(t, provider.Profile{}, "zh", isOffer)
						replays := p.start(t, r)
						r.guardPasses()
						l.say(t, r, "u2")
						waitFor(t, "the queue to be flushed", func() bool { return r.leg.Pending() == 0 })
						f(t, r, p.isOpening, replays, words)
					})
				}
			}
		}
	}
}

// The speech flushes what is playing; the opening is said again on the budget
// it always had, and no other turn is.
func TestSpeechOverAnEarlierTurnsAudioFlushesIt(t *testing.T) {
	eachLaterCut(t, []string{"喂？", "好的", "", "我不需要"}, func(t *testing.T, r laterRig, isOpening bool, replays int, words string) {
		want := replays
		if isOpening && replays == 0 && words != "我不需要" {
			want = 1
		}
		r.started()
		r.final("u2", words)
		waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) >= want })
		r.ended()
		r.probe(t)
		r.assertReplays(t, want)
	})
}

// An agreement called on the words that cut records no lead: over the opening
// whatever they were, over another turn when they only acknowledge.
func TestWordsThatCutAnEarlierTurnsAudioRecordNoLead(t *testing.T) {
	// Other words over an ordinary turn are judged by what they say, as ever.
	eachLaterCut(t, []string{"好的"}, func(t *testing.T, r laterRig, _ bool, _ int, words string) {
		r.assertNoLead(t, r.agrees(t, "u2", words))
	})
}

// Control: once the audio has drained, speech behind a tool only response is
// the caller's turn: nothing to flush, nothing held.
func TestSpeechAfterAnEarlierTurnsAudioDrainedCutsNothing(t *testing.T) {
	for _, profile := range []provider.Profile{provider.QwenProfile(), provider.OpenAIProfile()} {
		t.Run(profile.Name, func(t *testing.T) {
			r := newLaterRig(t, profile, "zh", false)
			r.telling(t, 1, false)
			r.notes(t)
			r.awaitEnded(t)
			r.leg.play(r.leg.Pending())
			r.awaitOpeningHeard(t)
			r.guardPasses()
			r.says("u2", "喂？", false)
			if r.hold != nil {
				waitFor(t, "a turn to be asked for", func() bool { return slices.Equal(r.hold.answers(), []string{"u2"}) })
			}
			r.probe(t)
			if r.leg.clears() != 0 || len(r.model.recordedInterrupts()) != 0 {
				t.Errorf("flushed %d times, the model told of %v, want neither", r.leg.clears(), r.model.recordedInterrupts())
			}
			r.assertReplays(t, 0)
		})
	}
}

// Control: a later turn does not lift the barge-in guard.
func TestSpeechInsideTheGuardOverAnEarlierTurnsAudioIsIgnored(t *testing.T) {
	r := newLaterRig(t, provider.Profile{}, "zh", false)
	r.telling(t, 1, false)
	r.notes(t)
	r.awaitEnded(t)
	r.callerSpoke("u2")
	r.final("u2", "我不需要")
	r.probe(t)
	if r.leg.clears() != 0 || r.leg.Pending() == 0 {
		t.Errorf("flushed %d times with %d frames left, want the opening to play on", r.leg.clears(), r.leg.Pending())
	}
}

// laterSession is a session on a leg that is a real queue, whose first turn has
// queued 100 frames, 10 of them heard, and has ended unless isOpen.
func laterSession(t *testing.T, cfg Config, isOpen bool) (*Session, *fakeLeg, *fakeModel) {
	t.Helper()
	session, leg, model := startBridgeModel(t, provider.QwenProfile(), cfg, nil)
	leg.manual()
	awaitBridgeEvent(t, session, EventTypeReady)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(100 * 960)}
	if isOpen {
		leg.awaitQueued(t, 100)
	} else {
		model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		awaitBridgeEvent(t, session, EventTypeTurnDone)
	}
	leg.play(10)
	return session, leg, model
}

// What the consumer and the provider are told of a cut of an earlier turn: the
// turn the caller was hearing and how much of it they heard; and, of the turn
// in progress, that nothing is known to trim when it queued no audio (its item
// is the only one Interrupt can name), or that none of it was heard.
func TestACutOfAnEarlierTurnIsReportedAsThatTurns(t *testing.T) {
	const frame = 20 * time.Millisecond
	for _, tc := range []struct {
		name            string
		hasAudio, isEnd bool
		// isEngineFirst has the engine report its cut before the speech.
		isEngineFirst bool
		// isFirstOpen leaves the first turn's response without an end.
		isFirstOpen bool
		by          provider.InterruptReason
		want        Event
		wantMs      int
	}{
		{"tool only, ended", false, true, false, false, provider.InterruptReasonSpeech,
			Event{Turn: 1, Played: 10 * frame, Unplayed: 90 * frame}, -1},
		{"tool only, open", false, false, false, false, provider.InterruptReasonSpeech,
			Event{Turn: 1, Played: 10 * frame, Unplayed: 90 * frame}, -1},
		{"tool only, open, the engine first", false, false, true, false, provider.InterruptReasonSpeech,
			Event{Turn: 1, Played: 10 * frame, Unplayed: 90 * frame}, 0},
		{"tool only, ended, a key", false, true, false, false, provider.InterruptReasonDTMF,
			Event{Turn: 1, Played: 10 * frame, Unplayed: 90 * frame}, -1},
		{"tool only, open, a key", false, false, false, false, provider.InterruptReasonDTMF,
			Event{Turn: 1, Played: 10 * frame, Unplayed: 90 * frame}, -1},
		{"control: a reply, ended", true, true, false, false, provider.InterruptReasonSpeech,
			Event{Turn: 2, Unplayed: 140 * frame}, 0},
		{"control: a reply, open", true, false, false, false, provider.InterruptReasonSpeech,
			Event{Turn: 2, Unplayed: 140 * frame, IsGenerating: true}, 0},
		{"tool only, open, the first unfinished", false, false, false, true, provider.InterruptReasonSpeech,
			Event{Turn: 1, Played: 10 * frame, Unplayed: 90 * frame, IsGenerating: true}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, leg, model := laterSession(t, quietConfig(), tc.isFirstOpen)
			model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			if tc.hasAudio {
				model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(50 * 960)}
				leg.awaitQueued(t, 140)
			}
			if tc.isEnd {
				model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			}
			waitFor(t, "the later turn", func() bool {
				session.mu.Lock()
				defer session.mu.Unlock()
				return session.turnSeq == 2 && session.isResponding == !tc.isEnd
			})
			told := []interrupt{{tc.by, tc.wantMs}}
			switch {
			case tc.by == provider.InterruptReasonDTMF:
				leg.digits <- "5"
			case tc.isEngineFirst:
				told = nil // the engine has cancelled its own response
				model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: tc.by}
			default:
				model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
			}
			got := awaitBridgeEvent(t, session, EventTypeBargeIn)
			if got.Turn != tc.want.Turn || got.Played != tc.want.Played || got.Unplayed != tc.want.Unplayed ||
				got.IsGenerating != tc.want.IsGenerating {
				t.Errorf("barge-in = turn %d played %v unplayed %v generating %v, want %d %v %v %v",
					got.Turn, got.Played, got.Unplayed, got.IsGenerating,
					tc.want.Turn, tc.want.Played, tc.want.Unplayed, tc.want.IsGenerating)
			}
			if leg.Pending() != 0 {
				t.Errorf("%d frames left, want the queue flushed", leg.Pending())
			}
			if got := model.recordedInterrupts(); !slices.Equal(got, told) {
				t.Errorf("the model was told %v, want %v", got, told)
			}
		})
	}
}

// The cut fences off what the open response still sends, and the next turn
// plays.
func TestACutOfAnEarlierTurnFencesTheOpenResponseOnly(t *testing.T) {
	session, leg, model := laterSession(t, quietConfig(), false)
	audio := provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(50 * 960)}
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
	model.events <- audio
	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for {
		if done := awaitBridgeEvent(t, session, EventTypeTurnDone); done.Turn == 2 {
			break
		}
	}
	if got := len(leg.sentFrames()); got != 100 {
		t.Errorf("%d frames sent, want the first turn's 100", got)
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- audio
	leg.awaitQueued(t, 50)
}

// One cut of the opening counts once, though the engine confirms it on the turn
// that was open behind it.
func TestACutOfTheOpeningBehindAnOpenResponseCountsOnce(t *testing.T) {
	for _, tc := range laterTurns[1:3] {
		t.Run(tc.name, func(t *testing.T) {
			r := newLaterRig(t, provider.Profile{}, "zh", false)
			r.telling(t, 1, false)
			r.guardPasses()
			tc.say(t, r, "u2")
			r.final("u2", "喂？")
			r.probe(t)
			r.session.bc.mu.Lock()
			defer r.session.bc.mu.Unlock()
			if got := r.session.bc.cuts; got != (turnCutTally{words: 1, opening: 1}) {
				t.Errorf("cuts = %+v, want one of the opening, by words", got)
			}
		})
	}
}

// An opening whose response never finished has no known end, so an
// acknowledgement near the end of what it had queued is not over its final
// clause: it is said again.
func TestAnUnfinishedOpeningCutBehindALaterResponseIsSaidAgain(t *testing.T) {
	for name, cut := range map[string]func(r laterRig, item string){
		"the speech first":       func(r laterRig, item string) { r.speechThenCut(item) },
		"the engine's cut first": func(r laterRig, item string) { r.cutThenSpeech(item) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newLaterRig(t, provider.Profile{}, "zh", false)
			r.started()
			r.audio(r.openingFrames / 2)
			waitFor(t, "half of the opening to be queued", func() bool { return r.leg.Pending() >= r.openingFrames/2-2 })
			r.leg.play(r.leg.Pending() - 10)
			r.started()
			r.guardPasses()
			cut(r, "u2")
			waitFor(t, "the queue to be flushed", func() bool { return r.leg.Pending() == 0 })
			r.final("u2", "好的")
			r.probe(t)
			r.ended()
			waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) == 1 })
			r.assertReplays(t, 1)
		})
	}
}

// The engine's late word that it cancelled a replaced response: the turn in
// progress already answers the words that cut, so what the callee says next is
// judged by itself.
func TestALateCancellationOfAnEarlierTurnIsAnsweredByTheTurnInProgress(t *testing.T) {
	r := newLaterRig(t, provider.Profile{}, "zh", false)
	r.telling(t, 1, false)
	r.leg.play(r.leg.Pending())
	r.awaitOpeningHeard(t)
	r.started()
	r.audio(200)
	r.leg.awaitQueued(t, 198)
	r.started()
	r.guardPasses()
	r.cutThenSpeech("u2")
	waitFor(t, "the queue to be flushed", func() bool { return r.leg.Pending() == 0 })
	waitFor(t, "the call log to say the engine cut the bot", func() bool {
		return strings.Contains(r.sessionLogs.String(), "the provider took the floor back")
	})
	r.final("u2", "好的")
	r.speaks("请问您要办理哪个套餐？")
	r.leg.play(r.leg.Pending())
	r.awaitEnded(t)
	r.callerSpoke("u3")
	r.assertAgreed(t, r.agrees(t, "u3", "我要办理这个套餐"))
}
