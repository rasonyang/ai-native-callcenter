// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #1180: what became of the opening line of a call placed to a customer, as the
// bot's row carries it (userData.botOpening), whichever way the call went. The
// leg is a queue only the test drains, so "generated" and "heard" are never the
// same thing here.

// customerLeaves is the callee hanging up: the leg stops with whatever is still
// queued on it unsent. It returns the row the bot writes.
func (h *claimsHarness) customerLeaves(t *testing.T) store.CDR {
	t.Helper()
	h.leg.Stop()
	facts := testFacts()
	if h.session.cfg.IsPlacedToCustomer {
		facts.callType, facts.isPlacedToCustomer = callTypeOutbound, true
	}
	return botRow(t, h.recorder, h.done, facts)
}

// botRow is the row recorder writes once drive is over.
func botRow(t *testing.T, recorder *callRecorder, driven <-chan struct{}, facts *callFacts) store.CDR {
	t.Helper()
	select {
	case <-driven:
	case <-time.After(15 * time.Second):
		t.Fatal("drive did not return after the call ended")
	}
	ledger := newFakeLedger()
	recorder.finish(ledger, facts, discard())
	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d cdrs, want 1", len(ledger.cdrs))
	}
	return ledger.cdrs[0]
}

func checkBotOpening(t *testing.T, cdr store.CDR, want campaign.BotOpening) {
	t.Helper()
	got, ok := cdr.UserData[store.CDRUserDataBotOpening]
	if want == "" {
		if ok {
			t.Errorf("userData.botOpening = %v, want none", got)
		}
		return
	}
	if got != string(want) {
		t.Errorf("userData.botOpening = %v, want %s", got, want)
	}
}

// cutWith has the engine cut what is playing for the callee's words, and its
// reply to them start.
func (r tailRig) cutWith(t *testing.T, item, words string) {
	t.Helper()
	clears := r.leg.clears()
	r.speechThenCut(item)
	waitFor(t, "the cut", func() bool { return r.leg.clears() > clears })
	r.started()
	r.final(item, words)
}

// saysMore has the turn in progress say one more sentence of a second, and
// waits until it is queued.
func (r tailRig) saysMore(t *testing.T) {
	t.Helper()
	before := r.leg.Pending()
	r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问您方便说话吗？", IsFinal: true})
	r.audio(50)
	waitFor(t, "the reply to be queued", func() bool { return r.leg.Pending() >= before+48 })
}

func TestTheRowSaysWhatBecameOfTheOpening(t *testing.T) {
	for _, tc := range []struct {
		name string
		play func(t *testing.T, r tailRig)
		want campaign.BotOpening
	}{
		{"heard, and the conversation went on", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(heldOpeningFrames)
			r.callerSpoke("u1")
			r.started()
			r.final("u1", "好的，您说。")
			r.saysMore(t)
			r.leg.play(50)
		}, campaign.BotOpeningHeard},
		{"left right after it", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(heldOpeningFrames)
		}, campaign.BotOpeningHeard},
		{"left during it, all of it generated and queued", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(100)
		}, campaign.BotOpeningLeftDuring},
		{"left during it, while it was still being made", func(t *testing.T, r tailRig) {
			r.started()
			r.audio(100)
			r.leg.awaitQueued(t, 98)
			r.leg.play(60)
		}, campaign.BotOpeningLeftDuring},
		{"left in its last word", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(r.leg.Pending() - 5)
		}, campaign.BotOpeningLeftDuring},
		{"left before a word of it was played", func(t *testing.T, r tailRig) {
			r.started()
			r.audio(100)
			r.leg.awaitQueued(t, 98)
		}, campaign.BotOpeningLeftDuring},
		{"left before it was made", func(*testing.T, tailRig) {}, campaign.BotOpeningLeftDuring},
		{"spoken over, and the conversation went on", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(90)
			r.cutWith(t, "u1", tailWords)
			r.saysMore(t)
			r.leg.play(20)
		}, campaign.BotOpeningSpokenOver},
		{"spoken over, and two turns later the callee leaves", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(90)
			r.cutWith(t, "u1", tailWords)
			r.saysMore(t)
			r.leg.play(50)
			r.ended()
			r.callerSpoke("u2")
			r.started()
			r.final("u2", tailWords)
			r.saysMore(t) // none of this one is heard
		}, campaign.BotOpeningSpokenOver},
		{"spoken over, and left before the reply was heard", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(90)
			r.cutWith(t, "u1", tailWords)
			r.saysMore(t)
		}, campaign.BotOpeningLeftDuring},
		{"spoken over, and the reply was muted", func(t *testing.T, r tailRig) {
			r.telling(t, 1, false)
			r.leg.play(90)
			r.cutWith(t, "u1", tailWords)
			r.saysMore(t)
			r.leg.play(20)
			r.session.MuteTurn(2, "test")
		}, campaign.BotOpeningLeftDuring},
		{"cut by a greeting, said again and heard", func(t *testing.T, r tailRig) {
			r.greetedOver(t)
			r.telling(t, 3, true)
			r.leg.play(heldOpeningFrames)
		}, campaign.BotOpeningHeard},
		{"cut twice, and left", func(t *testing.T, r tailRig) {
			r.greetedOver(t)
			r.telling(t, 3, true)
			r.leg.play(60)
			r.cutWith(t, "u2", "喂？")
		}, campaign.BotOpeningLeftDuring},
		{"cut twice, and gone on", func(t *testing.T, r tailRig) {
			r.greetedOver(t)
			r.telling(t, 3, true)
			r.leg.play(60)
			r.cutWith(t, "u2", tailWords)
			r.saysMore(t)
			r.leg.play(30)
		}, campaign.BotOpeningSpokenOver},
		{"cut by a greeting, asked for twice and heard", func(t *testing.T, r tailRig) {
			r.greetedOver(t)
			r.askedForTwice(t)
			r.leg.play(heldOpeningFrames)
		}, campaign.BotOpeningHeard},
		{"cut by a greeting, asked for twice, and left during it", func(t *testing.T, r tailRig) {
			r.greetedOver(t)
			r.askedForTwice(t)
			r.leg.play(60)
		}, campaign.BotOpeningLeftDuring},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTailRig(t, provider.Profile{})
			tc.play(t, r)
			checkBotOpening(t, r.customerLeaves(t), tc.want)
		})
	}
}

// greetedOver has the callee's greeting cut the opening and the opening asked
// for again, in place of the engine's reply to it.
func (r tailRig) greetedOver(t *testing.T) {
	t.Helper()
	r.telling(t, 1, false)
	r.leg.play(90)
	r.cutWith(t, "u1", "喂？")
	waitFor(t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) >= 1 })
	r.ended()
}

// askedForTwice has the replay's turn, the third, make a tool call and say
// nothing, so the provider asks for the line once more and the fourth says it.
func (r tailRig) askedForTwice(t *testing.T) {
	t.Helper()
	r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true})
	r.send(provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "c3", ToolName: "no_such_tool", ToolArgs: "{}"})
	r.send(provider.Event{Type: provider.EventTypeResponseDone, IsLineAskedAgain: true})
	r.tellingAs(t, 4, provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true, IsLineAskedAgain: true})
}

// What is not an opening heard or unheard: a flow without one, a call whose
// provider failed, whatever was heard before it did, and a call the platform did
// not place.
func TestTheRowOfACallWithNoOpeningToJudge(t *testing.T) {
	t.Run("a flow with no opening line", func(t *testing.T) {
		r := newLeadRig(t, leadRigOptions{})
		r.started()
		r.speaks("您好。")
		r.ended()
		checkBotOpening(t, r.customerLeaves(t), campaign.BotOpeningNone)
	})
	t.Run("the provider fails after the opening was heard", func(t *testing.T) {
		r := newTailRig(t, provider.Profile{})
		r.telling(t, 1, false)
		r.leg.play(heldOpeningFrames)
		r.send(provider.Event{Type: provider.EventTypeError, IsFatal: true, Text: "the provider went away"})
		waitFor(t, "drive to end the call", func() bool {
			select {
			case <-r.done:
				return true
			default:
				return false
			}
		})
		cdr := r.customerLeaves(t)
		if cdr.Status != store.CDRStatusFailed {
			t.Fatalf("status = %s, want the call to have failed", cdr.Status)
		}
		checkBotOpening(t, cdr, "")
	})
	t.Run("a call a customer placed", func(t *testing.T) {
		r := newLeadRig(t, leadRigOptions{opening: heldOpeningLine, isInbound: true})
		checkBotOpening(t, r.customerLeaves(t), "")
	})
}

// A call that listens first: the callee's greeting is no cut of an opening
// nobody has heard yet, and one who leaves while the bot still listens left
// before the opening was heard.
func TestTheRowOfACallThatListensFirst(t *testing.T) {
	leaves := func(t *testing.T, r *unplayedOpeningRig) store.CDR {
		t.Helper()
		r.leg.Stop()
		driven := make(chan struct{})
		go func() {
			defer close(driven)
			for {
				r.actions.recorder.mu.Lock()
				isOver := r.actions.recorder.opening != ""
				r.actions.recorder.mu.Unlock()
				if isOver || t.Context().Err() != nil {
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
		return botRow(t, r.actions.recorder, driven, r.actions.facts)
	}
	t.Run("left while the bot listened", func(t *testing.T) {
		r := newUnplayedOpeningRig(t, unplayedOpeningCall{isQuiet: true, noInput: -1})
		// The end of the call releases the opening the pump holds; a leg that has
		// stopped queues it and sends none of it.
		r.leg.manual()
		r.saysTheOpening(false, nil, false)
		waitLong(t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
		r.play(scenario(slots('n', 800), slots('v', 400)))
		if n := len(r.leg.sentFrames()); n != 0 {
			t.Fatalf("%d frames were played while the bot listened", n)
		}
		checkBotOpening(t, leaves(t, r), campaign.BotOpeningLeftDuring)
	})
	t.Run("said hello and heard it", func(t *testing.T) {
		r := newUnplayedOpeningRig(t, unplayedOpeningCall{isQuiet: true, noInput: -1})
		r.leg.manual()
		r.saysTheOpening(false, nil, false)
		waitLong(t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
		r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300)))
		waitLong(t, "all of the opening to be queued", func() bool {
			r.session.mu.Lock()
			defer r.session.mu.Unlock()
			return r.session.isOpeningTailQueued
		})
		r.leg.play(r.leg.Pending())
		checkBotOpening(t, leaves(t, r), campaign.BotOpeningHeard)
	})
}
