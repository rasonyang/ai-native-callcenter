// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const normal = "NORMAL_CLEARING"

// answeredCall is a kind of call an agent has with one other leg: phone is the
// agent's leg and trunk the other one, whoever called whom.
type answeredCall struct {
	name string
	// call gives the legs up to the far one ringing, and says which is which.
	call func(t *testing.T) (k *placedCall, near, far string)
	// The legs while the far end rings and once the two talk.
	ringing, talking string
	// The row of a call the far end answers at 20 s and that ends at 300 s, with
	// %talk for the talk time, and its events. An inbound call is answered as the
	// caller is, before the queue.
	row, began, established, released string
}

var answeredCalls = []answeredCall{
	{"click-to-dial", func(t *testing.T) (*placedCall, string, string) {
		k := newPlacedCall(t, false)
		k.dial()
		return k, k.phone, k.trunk
	}, "phone DIALING, trunk RINGING", "phone TALKING, trunk TALKING",
		"ANSWERED answered 20 ring 0 talk %talk bill 280 NORMAL_CLEARING [TRUNK 280]",
		"0 phone DIALING", "trunk ESTABLISHED, phone ESTABLISHED", "300 trunk RELEASED, 300 phone RELEASED"},
	{"hand-dialled", func(t *testing.T) (*placedCall, string, string) {
		k := newPlacedCall(t, true)
		k.dial()
		return k, k.phone, k.trunk
	}, "phone DIALING, trunk RINGING", "phone TALKING, trunk TALKING",
		"ANSWERED answered 20 ring 0 talk %talk bill 280 NORMAL_CLEARING [TRUNK 280]",
		"0 phone DIALING", "trunk ESTABLISHED, phone ESTABLISHED", "300 trunk RELEASED, 300 phone RELEASED"},
	{"inbound queue", func(t *testing.T) (*placedCall, string, string) {
		k := newPlacedCall(t, false)
		k.leg(k.trunk, "trunk", map[string]string{"variable_aicc_call_id": k.callID.String(),
			"Caller-Caller-ID-Number": outsideNumber, "Caller-Context": "public"})
		k.leg(k.phone, "phone", map[string]string{"variable_dialed_user": agentExtension,
			"variable_cc_member_session_uuid": k.trunk, "variable_cc_queue": "support", "variable_cc_agent": "agent-a"})
		k.inbound[k.trunk] = true
		k.create(0, k.trunk, nil)
		k.answer(0, k.trunk)
		k.joinQueue(2)
		k.create(10, k.phone, nil)
		return k, k.trunk, k.phone
	}, "trunk DIALING, phone RINGING", "trunk TALKING, phone TALKING",
		"ANSWERED answered 0 ring 10 talk %talk bill 300 NORMAL_CLEARING [QUEUE 18, AGENT 280]",
		"0 trunk DIALING, 10 phone RINGING", "phone ESTABLISHED, trunk ESTABLISHED", "300 trunk RELEASED, 300 phone RELEASED"},
	{"extension to extension", func(t *testing.T) (*placedCall, string, string) {
		k := newPlacedCall(t, true)
		k.leg(k.phone, "phone", map[string]string{"variable_aicc_call_id": k.callID.String(),
			"variable_aicc_extension": agentExtension, "Caller-Context": "aicc"})
		k.leg(k.trunk, "trunk", map[string]string{"variable_aicc_parent_channel": k.phone,
			"variable_dialed_user": otherExtension, "Caller-Context": "aicc"})
		k.dial()
		return k, k.phone, k.trunk
	}, "phone DIALING, trunk RINGING", "phone TALKING, trunk TALKING",
		"ANSWERED answered 20 ring 19 talk %talk bill 0 NORMAL_CLEARING [AGENT 280]",
		"0 phone DIALING, 1 trunk RINGING", "trunk ESTABLISHED, phone ESTABLISHED", "300 trunk RELEASED, 300 phone RELEASED"},
}

func (a answeredCall) wantRow(talk string) string { return strings.ReplaceAll(a.row, "%talk", talk) }

// establishedAt is the events of the two legs' conversation, published at sec.
func (a answeredCall) establishedAt(sec string) string {
	first, second, _ := strings.Cut(a.established, ", ")
	return sec + " " + first + ", " + sec + " " + second
}

func (k *placedCall) joinQueue(sec int) {
	k.c.Handle(k.t.Context(), SwitchEvent{Kind: KindQueueMemberJoined, OccurredAt: at(sec), ChannelID: k.trunk,
		MemberChannelID: k.trunk, Queue: "support"})
	k.note(sec)
}

// pickUpUnheard is the far end's answer at 20 s, known to the switch alone.
func (k *placedCall) pickUpUnheard(far string) {
	k.answered[far] = 20
	if k.isHandDialed {
		k.answered[k.phone] = 20
	}
}

// bridgeUnheard is a bridge known to the switch alone.
func (k *placedCall) bridgeUnheard(sec int, near, far string) {
	k.peer[near], k.peer[far] = far, near
	k.bridgedAt[near], k.bridgedAt[far] = sec, sec
}

// talk is the call answered and bridged at 20 s, all of it heard.
func (k *placedCall) talk(near, far string) {
	k.answer(20, far)
	if k.isHandDialed {
		k.answer(20, k.phone)
	}
	if far == k.phone {
		k.queueBridged(20)
	}
	k.bridge(20, 20, near, far)
}

// queueBridged is mod_callcenter's own announcement of the bridge.
func (k *placedCall) queueBridged(sec int) {
	k.c.Handle(k.t.Context(), SwitchEvent{Kind: KindQueueBridgeStart, OccurredAt: at(sec), ChannelID: k.trunk,
		MemberChannelID: k.trunk, AgentChannelID: k.phone, Queue: "support"})
	k.note(sec)
}

// checkAgent is a check of one agent's legs with the link up, all of ids being on
// the switch. meanwhile happens once the last of them has been read.
func (k *placedCall) checkAgent(sec int, agentID uuid.UUID, meanwhile func(), ids ...string) {
	k.t.Helper()
	dumps := map[string]string{}
	for _, id := range ids {
		dumps["uuid_dump "+id+" json"] = k.dump(sec, id)
	}
	reads := 0
	k.cmd.replyFor = func(cmd string) (string, error) {
		dump, ok := dumps[cmd]
		if !ok {
			return "true", nil
		}
		if reads++; reads == 2 && meanwhile != nil {
			meanwhile()
		}
		return dump, nil
	}
	k.c.checkLegs(k.t.Context(), agentID)
	k.note(sec)
}

func (k *placedCall) wantStates(when, want string) {
	k.t.Helper()
	if got := k.states(); got != want {
		k.t.Errorf("%s the legs are %s, want %s", when, got, want)
	}
}

// wantSilence runs something that must publish nothing, of any type.
func (k *placedCall) wantSilence(what string, run func()) {
	k.t.Helper()
	k.note(0)
	before := len(k.pub.events)
	run()
	for _, ev := range k.pub.events[before:] {
		k.t.Errorf("%s published %s", what, ev.Type)
	}
}

func eachAnsweredCall(t *testing.T, run func(t *testing.T, kind answeredCall)) {
	t.Helper()
	for _, kind := range answeredCalls {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			run(t, kind)
		})
	}
}

// A bridge whose event was lost is found by the next reading of the switch, with
// the switch's times: on the reconnect, and by the check of the agent's legs
// when the link stayed up (#1070).
func TestALostBridgeIsFound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lose func(k *placedCall, near, far string)
	}{
		{"the answer and the bridge, on a reconnect", func(k *placedCall, near, far string) {
			k.pickUpUnheard(far)
			k.bridgeUnheard(20, near, far)
			k.adopt(25, near, far)
		}},
		{"the bridge only, on a reconnect", func(k *placedCall, near, far string) {
			k.answer(20, far)
			if k.isHandDialed {
				k.answer(20, k.phone)
			}
			k.bridgeUnheard(20, near, far)
			k.adopt(25, near, far)
		}},
		{"the bridge only, with the link up", func(k *placedCall, near, far string) {
			k.answer(20, far)
			if k.isHandDialed {
				k.answer(20, k.phone)
			}
			if far == k.phone {
				k.queueBridged(20)
			}
			k.bridgeUnheard(20, near, far)
			k.checkAgent(25, testAgentID, nil, near, far)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
				k, near, far := kind.call(t)
				k.wantStates("before the answer", kind.ringing)
				tc.lose(k, near, far)
				k.wantStates("after it", kind.talking)
				k.wantSilence("the second reading", func() {
					k.adopt(26, near, far)
					k.checkAgent(26, testAgentID, nil, near, far)
				})
				k.end(300, k.trunk, normal, normal)
				k.check(kind.wantRow("280"), kind.began+", "+kind.establishedAt("25")+", "+kind.released)
			})
		})
	}
}

// A reading that finds what is known announces nothing and touches nothing.
func TestAReadingOfAnUnchangedCallChangesNothing(t *testing.T) {
	t.Parallel()
	t.Run("talking", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.talk(near, far)
			isClaimed := func() (isHeld bool) {
				_ = k.registry.Do(k.callID, func(call *Call) { isHeld = len(call.transfers) == 1 })
				return isHeld
			}
			_ = k.registry.Do(k.callID, func(call *Call) { call.claimTransfer(k.trunk, time.Now()) })
			k.wantSilence("a reconnect", func() { k.adopt(100, near, far) })
			k.wantSilence("a check", func() { k.checkAgent(101, testAgentID, nil, near, far) })
			if !isClaimed() {
				t.Error("the transfer on its way is no longer claimed")
			}
			k.end(300, k.trunk, normal, normal)
			k.check(kind.wantRow("280"), kind.began+", "+kind.establishedAt("20")+", "+kind.released)
		})
	})
	t.Run("on hold", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.talk(near, far)
			k.send(50, "CHANNEL_HOLD", k.phone, nil)
			held := strings.Replace(kind.talking, "phone TALKING", "phone HELD", 1)
			k.wantSilence("a reconnect", func() { k.adopt(100, near, far) })
			k.wantStates("after the reconnect", held)
			k.wantSilence("a check", func() { k.checkAgent(101, testAgentID, nil, near, far) })
			k.end(300, k.trunk, normal, normal)
			k.check(kind.wantRow("280"), kind.began+", "+kind.establishedAt("20")+", 50 phone HELD, "+kind.released)
		})
	})
	// The switch has the two legs point at each other before it bridges them.
	t.Run("still ringing", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.peer[near], k.peer[far] = far, near
			k.wantSilence("a reconnect", func() { k.adopt(12, near, far) })
			k.wantSilence("a check", func() { k.checkAgent(13, testAgentID, nil, near, far) })
			k.wantStates("after the readings", kind.ringing)
		})
	})
}

// The switch leaves the pointers of an ended bridge on both legs, and takes its
// time from the leg a transfer moved (measured on 1.11.5).
func TestABridgeThatHasEndedDoesNotComeBack(t *testing.T) {
	t.Parallel()
	t.Run("its end was heard", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.talk(near, far)
			k.unbridge(200, near, far)
			k.wantSilence("a reconnect", func() { k.adopt(210, near, far) })
			k.wantSilence("a check", func() { k.checkAgent(211, testAgentID, nil, near, far) })
			k.end(300, k.trunk, normal, normal)
			k.check(kind.wantRow("180"), kind.began+", "+kind.establishedAt("20")+", "+kind.released)
		})
	})
	// The far end answers once the two are no longer bridged: the bridge is
	// older than its end, whatever the answer's time.
	t.Run("it was on early media", func(t *testing.T) {
		t.Parallel()
		eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
			k := newPlacedCall(t, isHandDialed)
			k.dial()
			k.ring(4)
			k.unbridge(10, k.phone, k.trunk)
			k.answered[k.trunk] = 20
			k.adopt(25, k.phone, k.trunk)
			k.checkAgent(26, testAgentID, nil, k.phone, k.trunk)
			k.wantStates("after the readings", "phone DIALING, trunk RINGING")
		})
	})
	// Neither the bridge nor its end was heard, and both legs are still up.
	t.Run("it was never heard of", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			for _, moved := range []string{"near", "far"} {
				k, near, far := kind.call(t)
				k.pickUpUnheard(far)
				k.bridgeUnheard(20, near, far)
				delete(k.bridgedAt, map[string]string{"near": near, "far": far}[moved])
				k.adopt(40, near, far)
				k.checkAgent(41, testAgentID, nil, near, far)
				k.wantStates("after the "+moved+" leg moved", kind.ringing)
			}
		})
	})
	// The agent's leg went with the bridge, and the other one stayed: a transfer
	// whose destination has not answered. The leg is given up two seconds after
	// the reading, and the talk time ends with it.
	t.Run("nothing of its end was heard", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.talk(near, far)
			delete(k.bridgedAt, k.trunk)
			k.wantSilence("the reconnect", func() { k.adopt(210, k.trunk) })
			k.c.now = func() time.Time { return at(212) }
			k.waits.end()
			k.note(212)
			k.wantStates("after the wait", strings.Replace(kind.talking, "phone TALKING", "phone RELEASED", 1))
			k.hangup(300, k.trunk, normal)
			cdr, party := k.result()
			if !strings.Contains(cdr, " talk 192 ") {
				t.Errorf("the row is %s, want talk 192", cdr)
			}
			if want := kind.began + ", " + kind.establishedAt("20") + ", 212 phone RELEASED, 300 trunk RELEASED"; party != want {
				t.Errorf("events\n got %s\nwant %s", party, want)
			}
		})
	})
}

// A transfer to a colleague is found like the first bridge, and the bridge it
// ended stays ended.
func TestATransferWhoseBridgeWasLostIsFound(t *testing.T) {
	t.Parallel()
	transfer := func(k *placedCall) string {
		id := uuid.NewString()
		k.leg(id, "colleague", map[string]string{"variable_dialed_user": otherExtension,
			"variable_aicc_call_id": k.callID.String(), "Caller-Context": "aicc"})
		return id
	}
	t.Run("with the link down over all of it", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.talk(near, far)
			colleague := transfer(k)
			k.created[colleague], k.answered[colleague] = 201, 205
			k.bridgeUnheard(205, k.trunk, colleague)
			k.adopt(210, k.trunk, colleague)
			k.c.now = func() time.Time { return at(212) }
			k.waits.end()
			k.note(212)
			k.wantStates("after the wait",
				strings.Replace(kind.talking, "phone TALKING", "phone RELEASED", 1)+", colleague TALKING")
			k.wantSilence("the second reading", func() { k.adopt(220, k.trunk, colleague) })
			k.unbridge(300, k.trunk, colleague)
			k.hangup(300, colleague, normal)
			k.hangup(300, k.trunk, normal)
			cdr, party := k.result()
			if !strings.Contains(cdr, " talk 280 ") {
				t.Errorf("the row is %s, want talk 280", cdr)
			}
			want := kind.began + ", " + kind.establishedAt("20") + ", 210 colleague RINGING, 210 colleague ESTABLISHED, " +
				"212 phone RELEASED, 300 colleague RELEASED, 300 trunk RELEASED"
			if party != want {
				t.Errorf("events\n got %s\nwant %s", party, want)
			}
		})
	})
	t.Run("with the link up and only the bridge dropped", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.talk(near, far)
			k.unbridge(200, near, far)
			k.hangup(200, k.phone, normal)
			colleague := transfer(k)
			k.create(201, colleague, nil)
			k.answer(205, colleague)
			k.bridgeUnheard(205, k.trunk, colleague)
			k.checkAgent(210, otherAgentID, nil, k.trunk, colleague)
			k.unbridge(300, k.trunk, colleague)
			k.hangup(300, colleague, normal)
			k.hangup(300, k.trunk, normal)
			cdr, party := k.result()
			if !strings.Contains(cdr, " talk 275 ") {
				t.Errorf("the row is %s, want talk 275", cdr)
			}
			want := kind.began + ", " + kind.establishedAt("20") + ", 200 phone RELEASED, 201 colleague RINGING, " +
				"210 colleague ESTABLISHED, 300 colleague RELEASED, 300 trunk RELEASED"
			if party != want {
				t.Errorf("events\n got %s\nwant %s", party, want)
			}
		})
	})
}

// What the check has read is old by the time it acts on it.
func TestACheckDoesNotBringBackWhatEndedAsItRead(t *testing.T) {
	t.Parallel()
	t.Run("the call", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.answer(20, far)
			k.bridgeUnheard(20, near, far)
			k.checkAgent(25, testAgentID, func() { k.end(25, k.trunk, normal, normal) }, near, far)
			// The call leaves the registry after it is reported finished.
			waitFor(t, func() bool { return k.registry.Count() == 0 })
			if _, party := k.result(); strings.Contains(party, "ESTABLISHED") {
				t.Errorf("events %s", party)
			}
		})
	})
	t.Run("the agent's leg", func(t *testing.T) {
		t.Parallel()
		eachAnsweredCall(t, func(t *testing.T, kind answeredCall) {
			k, near, far := kind.call(t)
			k.answer(20, far)
			k.bridgeUnheard(20, near, far)
			k.checkAgent(25, testAgentID, func() { k.hangup(25, k.phone, normal) }, near, far)
			for _, state := range strings.Split(k.states(), ", ") {
				if strings.HasSuffix(state, "TALKING") {
					t.Errorf("%s with nobody", state)
				}
			}
		})
	})
}

// The queue's own announcement of a bridge is a second event, and the wait on
// the row goes by it.
func TestTheQueuesWaitEndsAtABridgeItsAnnouncementOfWasLost(t *testing.T) {
	t.Parallel()
	kind := answeredCalls[2]
	t.Run("the bridge itself was heard", func(t *testing.T) {
		t.Parallel()
		k, near, far := kind.call(t)
		k.answer(20, far)
		k.bridge(20, 20, near, far)
		k.wantSilence("the reconnect", func() { k.adopt(25, near, far) })
		k.end(300, k.trunk, normal, normal)
		k.check(kind.wantRow("280"), kind.began+", "+kind.establishedAt("20")+", "+kind.released)
	})
	// The queue announces the bridge just before the switch makes it.
	t.Run("both were heard", func(t *testing.T) {
		t.Parallel()
		k, near, far := kind.call(t)
		k.answer(20, far)
		k.queueBridged(19)
		k.bridge(20, 20, near, far)
		k.adopt(25, near, far)
		k.end(300, k.trunk, normal, normal)
		if cdr, _ := k.result(); !strings.Contains(cdr, "[QUEUE 17, AGENT 280]") {
			t.Errorf("the row is %s", cdr)
		}
	})
	// Put back into the queue as the legs are read, the caller waits again: the
	// old bridge did not end that wait.
	t.Run("the caller is back in the queue", func(t *testing.T) {
		t.Parallel()
		k, near, far := kind.call(t)
		k.answer(20, far)
		k.queueBridged(20)
		k.bridgeUnheard(20, near, far)
		k.checkAgent(30, testAgentID, func() { k.joinQueue(30) }, near, far)
		k.end(300, k.trunk, normal, normal)
		if cdr, _ := k.result(); !strings.Contains(cdr, "[QUEUE 18, AGENT 280, QUEUE 0]") {
			t.Errorf("the row is %s", cdr)
		}
	})
}
