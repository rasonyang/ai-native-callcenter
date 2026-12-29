// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"slices"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// #1038: speech held on an engine whose client controls interruption, over
// audio an earlier turn queued (laterRig).
//

// assertPlaysOn checks item was declined: nothing flushed, the model told
// nothing and no turn asked for.
func (r laterRig) assertPlaysOn(t *testing.T, item string) {
	t.Helper()
	waitFor(t, "the words to be declined", func() bool { return slices.Contains(r.hold.declines(), item) })
	if r.leg.clears() != 0 || r.leg.Pending() == 0 {
		t.Errorf("flushed %d times with %d frames left, want the bot to play on", r.leg.clears(), r.leg.Pending())
	}
	if got := r.hold.answers(); len(got) != 0 {
		t.Errorf("turns asked for = %v, want none", got)
	}
	if got := r.model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("the model was told of %v, want nothing", got)
	}
}

// assertTookTheFloor checks item flushed the queue and is to be answered.
func (r laterRig) assertTookTheFloor(t *testing.T, item string) {
	t.Helper()
	waitFor(t, "a turn to be asked for", func() bool { return slices.Equal(r.hold.answers(), []string{item}) })
	if r.leg.clears() != 1 || r.leg.Pending() != 0 {
		t.Errorf("flushed %d times with %d frames left, want the queue flushed once", r.leg.clears(), r.leg.Pending())
	}
	if got := r.hold.declines(); len(got) != 0 {
		t.Errorf("declined %v, want nothing", got)
	}
}

// heldPlaces is where the callee speaks on an engine whose client holds speech.
// isOpening says the words land on the opening or a replay.
var heldPlaces = []struct {
	name      string
	isOpening bool
	start     func(t *testing.T, r laterRig)
}{
	{"the opening behind a reply, ended", true, func(t *testing.T, r laterRig) {
		r.telling(t, 1, false)
		r.replies(t)
		r.awaitEnded(t)
	}},
	{"the opening behind a reply, open", true, func(t *testing.T, r laterRig) {
		r.telling(t, 1, false)
		r.replies(t)
	}},
	{"the opening behind a tool only response, ended", true, func(t *testing.T, r laterRig) {
		r.telling(t, 1, false)
		r.notes(t)
		r.awaitEnded(t)
	}},
	{"the opening behind a tool only response, open", true, func(t *testing.T, r laterRig) {
		r.telling(t, 1, false)
		r.notes(t)
	}},
	{"a replay behind a reply", true, func(t *testing.T, r laterRig) {
		r.replayTold(t)
		r.replies(t)
		r.awaitEnded(t)
	}},
	{"a replay behind a tool only response", true, func(t *testing.T, r laterRig) {
		r.replayTold(t)
		r.notes(t)
		r.awaitEnded(t)
	}},
	{"control: the opening as the turn in progress", true, func(t *testing.T, r laterRig) {
		r.telling(t, 1, false)
	}},
	{"an ordinary turn behind a tool only response", false, func(t *testing.T, r laterRig) {
		playing[2].start(t, r)
		r.notes(t)
		r.awaitEnded(t)
	}},
	{"control: an ordinary turn in progress", false, func(t *testing.T, r laterRig) {
		playing[2].start(t, r)
	}},
	{"control: a reply, the opening before it drained", false, func(t *testing.T, r laterRig) {
		r.telling(t, 1, false)
		r.replies(t)
		r.awaitEnded(t)
		r.leg.play(r.leg.Pending() - 20)
	}},
}

// replayTold has an opening that played nothing said again, its replay queued.
func (r laterRig) replayTold(t *testing.T) {
	t.Helper()
	r.started()
	r.ended()
	waitFor(t, "the opening to be asked for again", func() bool { return len(r.model.spokenLines()) == 1 })
	r.telling(t, 2, true)
}

// On an engine whose client controls interruption, a greeting over the
// opening's or a replay's audio and an acknowledgement over any audio are
// declined, and words flush it, whatever turn is in progress.
func TestHeldSpeechOverAnEarlierTurnsAudioIsJudgedAsOverThatTurn(t *testing.T) {
	const greeting, ack, content = "greeting", "acknowledgement", "words"
	for lang, words := range map[string]map[string][]string{
		"zh": {greeting: {"喂？", "你好"}, ack: {"嗯"}, content: {"我不需要"}},
		"en": {greeting: {"hello?"}, ack: {"okay"}, content: {"not interested"}},
	} {
		for _, place := range heldPlaces {
			for kind, list := range words {
				for _, said := range list {
					for _, isPartial := range []bool{false, true} {
						name := strings.Join([]string{lang, place.name, kind, said}, "/")
						if isPartial {
							name += " with a partial"
						}
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							r := newLaterRig(t, provider.OpenAIProfile(), lang, false)
							place.start(t, r)
							r.says("u2", said, isPartial)
							if kind == ack || (kind == greeting && place.isOpening) {
								r.assertPlaysOn(t, "u2")
							} else {
								r.assertTookTheFloor(t, "u2")
							}
						})
					}
				}
			}
		}
	}
}

// A greeting so far over the opening's queued rest does not flush it at the
// cap, and with no final by the second one is declined.
func TestAGreetingWithNoFinalOverTheOpeningsRestIsDeclinedAtTheSecondCap(t *testing.T) {
	r := newLaterRig(t, provider.OpenAIProfile(), "zh", false)
	r.telling(t, 1, false)
	r.notes(t)
	r.awaitEnded(t)
	r.speechStarted("u2")
	r.partial("u2", "喂")
	r.speechStopped("u2")
	waitFor(t, "the partial", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return len(r.session.bc.utterances) == 1 && r.session.bc.utterances[0].text == "喂" &&
			r.session.bc.utterances[0].isStopped
	})
	r.replay.advance(holdCap)
	if got := r.leg.clears(); got != 0 {
		t.Fatalf("flushed %d times at the first cap", got)
	}
	r.replay.advance(holdCap)
	r.assertPlaysOn(t, "u2")
}

// An agreement called after a declined greeting answers nobody: no lead.
func TestAnAgreementAfterAGreetingDeclinedOverTheOpeningsRestRecordsNoLead(t *testing.T) {
	for _, place := range heldPlaces[:6] {
		t.Run(place.name, func(t *testing.T) {
			r := newLaterRig(t, provider.OpenAIProfile(), "zh", false)
			place.start(t, r)
			r.says("u2", "喂？", false)
			r.started()
			r.assertNoLead(t, r.calls(t, movesToALead)[0])
			r.assertPlaysOn(t, "u2")
		})
	}
}
