// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// #1024: speech and cuts over the opening's tail queued behind a later turn are
// dated against that tail.
//

// tailWords are words that are neither an acknowledgement, a greeting nor a
// refusal.
const tailWords = "那就办吧。"

// tailRig is a guarded opening rig whose leg is a real queue, so that what a
// later turn queues lies behind the opening's tail and a flush takes both.
type tailRig struct{ *guardedOpeningRig }

func newTailRig(t *testing.T, profile provider.Profile) tailRig {
	t.Helper()
	logs := &syncBuffer{}
	r := tailRig{&guardedOpeningRig{sessionLogs: logs, leadRig: newLeadRig(t, leadRigOptions{
		profile: profile, opening: heldOpeningLine, sessionLogs: logs, bargeGuard: time.Hour})}}
	r.leg.manual()
	return r
}

// audio has the turn in progress queue frames 20 ms frames.
func (r tailRig) audio(frames int) {
	frameBytes := 2 * media.RateProviderOut / 50
	for sent := 0; sent < frames; sent += 50 {
		r.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(min(50, frames-sent) * frameBytes)})
	}
}

// telling has turn say the opening, with all but its first 10 frames still
// queued when its response has ended. isLine marks a spoken line, as a replay
// is.
func (r tailRig) telling(t *testing.T, turn int, isLine bool) {
	t.Helper()
	r.tellingAs(t, turn, provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: isLine})
}

// tellingAs is telling, with the event that starts the turn.
func (r tailRig) tellingAs(t *testing.T, turn int, start provider.Event) {
	t.Helper()
	r.send(start)
	r.audio(r.openingFrames)
	waitLong(t, "the telling to be queued", func() bool { return r.leg.Pending() >= r.openingFrames-2 })
	r.leg.play(10)
	r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true})
	r.ended()
	waitLong(t, "the telling's response to end", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq == turn && !r.session.isResponding && r.session.isOpeningTailQueued
	})
}

// refused has the callee say "好的" inside the guard and a new response call a
// guarded tool, which rule A refuses. The response is left open.
func (r tailRig) refused(t *testing.T) {
	t.Helper()
	clears, spoken := r.leg.clears(), len(r.model.spokenLines())
	r.saysInsideTheGuard(t, "u1", "好的")
	r.started()
	r.assertRefusedWithoutAReplay(t, r.calls(t, movesToALead)[0], clears, spoken)
}

// replies has a response queue a second of speech behind the opening's tail.
func (r tailRig) replies(t *testing.T) {
	t.Helper()
	before := r.leg.Pending()
	r.started()
	r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问您听清了吗？", IsFinal: true})
	r.audio(50)
	waitFor(t, "the reply to be queued", func() bool { return r.leg.Pending() >= before+48 })
}

// guardPasses dates the audio on the leg as audible for longer than the
// barge-in guard.
func (r tailRig) guardPasses() {
	r.session.mu.Lock()
	r.session.audibleSince = time.Now().Add(-2 * time.Hour)
	r.session.mu.Unlock()
}

// The two orders an engine that cuts by itself may report a cut in.
func (r tailRig) speechThenCut(item string) {
	r.speechStarted(item)
	r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
	r.speechStopped(item)
}

func (r tailRig) cutThenSpeech(item string) {
	r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
	r.callerSpoke(item)
}

// agrees has the next response answer words, the final of item, with a move
// into a lead phase, and returns the tool's answer.
func (r tailRig) agrees(t *testing.T, item, words string) string {
	t.Helper()
	r.started()
	r.final(item, words)
	out := r.calls(t, movesToALead)[0]
	r.ended()
	return out
}

// assertNoLead checks the agreement was refused.
func (r tailRig) assertNoLead(t *testing.T, out string) {
	t.Helper()
	r.assertRefused(t, out, `"ok":"0"`)
}

// After rule A has refused a call over the opening, whatever the callee says
// while the opening is still unheard records no lead, a real cut has the
// opening said again once, and words that cut nothing ask for no replay.
func TestWordsOverTheOpeningsQueuedTailRecordNoLead(t *testing.T) {
	cases := []struct {
		name  string
		isCut bool
		// say has the callee say u2 after the refusal, whose response is
		// still open.
		say func(t *testing.T, r tailRig)
	}{
		{"the engine cuts the open reply", true, func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.speechThenCut("u2")
		}},
		{"the engine reports the cut of the open reply first", true, func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.cutThenSpeech("u2")
		}},
		{"the session cuts the ended reply", true, func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.ended()
			r.guardPasses()
			r.callerSpoke("u2")
		}},
		{"the engine cuts the response that made the call", true, func(t *testing.T, r tailRig) {
			r.speechThenCut("u2")
		}},
		{"a second word inside the guard", false, func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.ended()
			r.saysInsideTheGuard(t, "u2", "好的")
		}},
		{"the session cuts the opening behind the ended response that made the call", true, func(t *testing.T, r tailRig) {
			r.ended()
			r.guardPasses()
			r.callerSpoke("u2")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTailRig(t, provider.Profile{})
			r.telling(t, 1, false)
			r.refused(t)
			tc.say(t, r)
			words := "好的"
			if tc.isCut {
				words = "喂？"
			}
			r.assertNoLead(t, r.agrees(t, "u2", words))
			if !tc.isCut {
				r.probe(t)
				r.assertReplays(t, 0)
				if got := r.leg.clears(); got != 0 {
					t.Errorf("the queue was flushed %d times, want the opening to play on", got)
				}
				return
			}
			waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) >= 1 })
			r.probe(t)
			r.assertReplays(t, 1)
		})
	}
}

// A real cut of the tail has the opening said again once when the reply calls
// no guarded tool, as it is when the opening is the turn in progress.
func TestACutOfTheOpeningsQueuedTailSaysTheOpeningAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  func(t *testing.T, r tailRig)
	}{
		{"the engine's cut after the speech start", func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.speechThenCut("u2")
		}},
		{"the engine's cut before the speech start", func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.cutThenSpeech("u2")
		}},
		{"the engine's cut of the response that made the call", func(t *testing.T, r tailRig) {
			r.speechThenCut("u2")
		}},
		{"the engine's late cancellation of a replaced response", func(t *testing.T, r tailRig) {
			// The response that made the call has not ended when the reply
			// starts, so the cancellation is not of the turn in progress.
			r.replies(t)
			r.cutThenSpeech("u2")
		}},
		{"the session's barge-in", func(t *testing.T, r tailRig) {
			r.ended()
			r.replies(t)
			r.ended()
			r.guardPasses()
			r.callerSpoke("u2")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTailRig(t, provider.Profile{})
			r.telling(t, 1, false)
			r.refused(t)
			tc.cut(t, r)
			r.started()
			r.final("u2", "喂？")
			waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) >= 1 })
			r.ended()
			r.probe(t)
			r.assertReplays(t, 1)
		})
	}
}

// The same second word after a response that called a tool the lead guard does
// not judge: no refusal came before it.
func TestWordsOverTheTailBehindANoteRecordNoLead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile provider.Profile
		isLater bool
	}{
		{"inside the guard", provider.Profile{}, false},
		{"after the guard", provider.Profile{}, true},
		{"after the guard, on an engine whose client interrupts", provider.OpenAIProfile(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTailRig(t, tc.profile)
			r.telling(t, 1, false)
			r.probe(t)
			if tc.isLater {
				r.guardPasses()
			}
			r.callerSpoke("u2")
			r.started()
			r.final("u2", "我听听看")
			if r.hold != nil {
				r.session.noteCallerAnswerAsked("u2")
				r.started()
			}
			out := r.calls(t, movesToALead)[0]
			r.ended()
			r.assertNoLead(t, out)
			// After the guard the words cut the opening (#1030): the refusal has
			// it said again.
			replays := 0
			if tc.isLater {
				replays = 1
			}
			r.assertLine(t, 1, "guard=A", "verdict=OPENING_UNHEARD", fmt.Sprintf("isOpeningSaidAgain=%v", tc.isLater))
			r.assertReplays(t, replays)
		})
	}
}

// The tail of a replay is dated as the opening's is.
func TestACutOfAReplaysQueuedTailRecordsNoLead(t *testing.T) {
	r := newTailRig(t, provider.Profile{})
	r.started()
	r.ended()
	waitFor(t, "the opening to be asked for again", func() bool { return len(r.model.spokenLines()) >= 1 })
	r.telling(t, 2, true)
	r.refused(t)
	r.ended()
	r.replies(t)
	r.cutThenSpeech("u2")
	r.assertNoLead(t, r.agrees(t, "u2", "喂？"))
	waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) >= 2 })
	r.probe(t)
	r.assertReplays(t, 2)
}

// Control: with no later turn, an engine's cut of
// its own turn is judged as made while generating, so speech in its final clause
// still finds it unheard.
func TestAnEnginesCutOfTheOpeningsOwnTurnIsDatedAsBefore(t *testing.T) {
	r := newTailRig(t, provider.Profile{})
	r.telling(t, 1, false)
	r.leg.play(r.leg.Pending() - 90)
	r.speechThenCut("u1")
	r.assertNoLead(t, r.agrees(t, "u1", tailWords))
	r.assertLine(t, 1, "guard=A", "verdict=OPENING_UNHEARD")
}

// drainsAtTheGuardsRead has the last of the queue leave the leg just after the
// guard's n-th read of it (from 1). Other readers do not count.
func (r tailRig) drainsAtTheGuardsRead(n int) {
	reads := 0
	r.leg.mu.Lock()
	defer r.leg.mu.Unlock()
	r.leg.afterPending = func() {
		if !isCalledFrom("refusesInterest") {
			return
		}
		if reads++; reads == n {
			r.leg.play(r.openingFrames)
		}
	}
}

// isCalledFrom reports whether a function whose name ends in name is on the
// calling goroutine's stack.
func isCalledFrom(name string) bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// The opening's last frame plays while the guard decides: whenever it does, the
// opening is on its way or heard, and is not said again.
func TestTheOpeningDrainingUnderTheGuardIsNotSaidAgain(t *testing.T) {
	for n := 1; n <= 2; n++ {
		t.Run(fmt.Sprintf("after read %d", n), func(t *testing.T) {
			r := newTailRig(t, provider.Profile{})
			r.telling(t, 1, false)
			r.saysInsideTheGuard(t, "u1", "好的")
			r.started()
			r.drainsAtTheGuardsRead(n)
			r.assertRefusedWithoutAReplay(t, r.calls(t, movesToALead)[0], 0, 0)
			r.ended()
			if got := r.leg.Pending(); got != 0 {
				t.Errorf("%d frames still queued, want them gone under the guard", got)
			}
		})
	}
}

// A cut in the final clause leaves the opening owed until the words are in, and
// heard all the same: a second utterance begun before then is an answer to it.
func TestAYesAfterACutInTheFinalClauseRuns(t *testing.T) {
	// speaking has the response to u2 queue a second of speech.
	speaking := func(t *testing.T, r tailRig) {
		r.audio(50)
		waitFor(t, "the reply to be queued", func() bool { return r.leg.Pending() >= 48 })
		r.guardPasses()
	}
	for _, where := range []struct {
		name   string
		isTail bool
	}{{"the rest behind a later turn", true}, {"the opening's own turn", false}} {
		for _, tc := range []struct {
			name   string
			second func(t *testing.T, r tailRig)
			// isGivenTheEarlierWord says the engine reported the second cut
			// before naming its speech, so the cut is taken for the first
			// word's: the call is refused as an acknowledgement's, as for any
			// two words in that order.
			isGivenTheEarlierWord bool
		}{
			{"the reply to the first has said nothing", func(t *testing.T, r tailRig) {
				r.callerSpoke("u3")
				r.ended()
			}, false},
			{"the session cuts the reply to the first", func(t *testing.T, r tailRig) {
				speaking(t, r)
				r.callerSpoke("u3")
			}, false},
			{"the engine cuts the reply to the first", func(t *testing.T, r tailRig) {
				speaking(t, r)
				r.speechThenCut("u3")
			}, false},
			{"the engine reports that cut first", func(t *testing.T, r tailRig) {
				speaking(t, r)
				r.cutThenSpeech("u3")
			}, true},
		} {
			t.Run(where.name+", "+tc.name, func(t *testing.T) {
				r := newTailRig(t, provider.Profile{})
				r.telling(t, 1, false)
				if where.isTail {
					r.probe(t)
				}
				r.leg.play(r.leg.Pending() - 90)
				if where.isTail {
					r.replies(t)
					r.ended()
				}
				r.guardPasses()
				r.callerSpoke("u2")
				waitFor(t, "the first word to cut", func() bool { return r.leg.Pending() == 0 })
				r.started()
				tc.second(t, r)
				r.final("u2", "嗯")
				out := r.agrees(t, "u3", "可以，办吧。")
				if tc.isGivenTheEarlierWord {
					r.assertRefused(t, out, "只是应了一声")
				} else {
					r.assertAgreed(t, out)
				}
				r.probe(t)
				r.assertReplays(t, 0)
			})
		}
	}
}

// Words in the tail's final clause, or after the tail has drained, have heard
// the opening: the agreement runs.
func TestWordsAtTheEndOfTheOpeningsQueuedTailAreHeard(t *testing.T) {
	// inFinalClause is what is left of the telling: 1.8 of its 11 seconds.
	const inFinalClause = 90
	for _, tc := range []struct {
		name string
		left int
		say  func(t *testing.T, r tailRig)
	}{
		{"speech that cuts nothing", inFinalClause, func(t *testing.T, r tailRig) {
			r.guardPasses()
			r.callerSpoke("u2")
		}},
		{"the engine's cut after the speech start", inFinalClause, func(t *testing.T, r tailRig) {
			r.replies(t)
			r.speechThenCut("u2")
		}},
		{"the engine's cut before the speech start", inFinalClause, func(t *testing.T, r tailRig) {
			r.replies(t)
			r.cutThenSpeech("u2")
		}},
		{"the session's barge-in", inFinalClause, func(t *testing.T, r tailRig) {
			r.replies(t)
			r.ended()
			r.guardPasses()
			r.callerSpoke("u2")
		}},
		{"speech after the tail has drained", 0, func(t *testing.T, r tailRig) {
			r.callerSpoke("u2")
		}},
		{"speech after the tail has drained, over the reply behind it", inFinalClause, func(t *testing.T, r tailRig) {
			r.replies(t)
			r.leg.play(r.leg.Pending() - 20)
			r.guardPasses()
			r.callerSpoke("u2")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTailRig(t, provider.Profile{})
			r.telling(t, 1, false)
			r.probe(t)
			r.leg.play(r.leg.Pending() - tc.left)
			tc.say(t, r)
			out := r.agrees(t, "u2", tailWords)
			r.assertAgreed(t, out)
			r.assertReplays(t, 0)
			if !strings.Contains(r.guardLines()[0], "isOpeningHeard=true") {
				t.Errorf("decision line %q, want the opening heard", r.guardLines()[0])
			}
		})
	}
}
