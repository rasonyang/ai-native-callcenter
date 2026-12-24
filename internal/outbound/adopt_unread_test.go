// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// What becomes of a bot call that outlived a crash when the switch did not
// confirm its hangup, or could not read its legs, on the cold pass (#1036).

var oldBridge = heldBotAge{name: "bridge 90s old", bridgedAgo: 90 * time.Second}

// elapse moves the clock, and the clock the switch stamps on the given
// channels' dumps with it.
func (r *recoveryRig) elapse(d time.Duration, ids ...string) {
	r.clock.advance(d)
	for _, id := range ids {
		r.sw.setDumpHeader(id, "Event-Date-Timestamp", strconv.FormatInt(r.clock.now().UnixMicro(), 10))
	}
}

// fireAll fires every timer that is still set, once.
func (r *recoveryRig) fireAll() {
	for i := range r.timers.count() {
		r.timers.fireAt(i)
	}
}

// failDumps makes the switch fail to give the dumps of the given channels.
func (r *recoveryRig) failDumps(ids ...string) {
	r.sw.setOnAPI(func(cmd string) (string, error, bool) {
		id, isDump := strings.CutPrefix(cmd, "uuid_dump ")
		if isDump && slices.Contains(ids, strings.TrimSuffix(id, " json")) {
			return "", esl.ErrTimeout, true
		}
		return "", nil, false
	})
}

func mustBeHungUpOnce(t *testing.T, rig *recoveryRig, cust, bot string) {
	t.Helper()
	want := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
	if kills := rig.sw.killList(); !slices.Equal(kills, want) {
		t.Fatalf("kills = %v, want the customer's leg and then the bot's: %v", kills, want)
	}
}

func mustNotBeHungUp(t *testing.T, rig *recoveryRig, why string) {
	t.Helper()
	if kills := rig.sw.killList(); len(kills) != 0 {
		t.Fatalf("hung up %v: %s", kills, why)
	}
}

// endsWithOneRow delivers both hangups and wants recovery's cause on one row.
func endsWithOneRow(t *testing.T, rig *recoveryRig, book *cdrBook, cust, bot string) {
	t.Helper()
	rig.hangup(t, cust, ReconcileCause, rig.clock.now())
	rig.hangup(t, bot, ReconcileCause, rig.clock.now().Add(10*time.Millisecond))
	if cdr := waitCDRs(t, book, 1)[0]; cdr.HangupCause != ReconcileCause {
		t.Errorf("hangupCause = %q, want %q", cdr.HangupCause, ReconcileCause)
	}
}

// An old bridge whose kill never ran on the switch stays held, and the call is
// ended once the switch answers again: on the reconnect, or on the retry timer.
func TestAnOldBotCallWhoseKillIsLostIsEndedLater(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		isByTheHook bool
	}{
		{"the kill is not sent, then a reconnect", esl.ErrDown, true},
		{"the kill is not sent, then the retry timer", esl.ErrDown, false},
		{"the kill is not confirmed, then a reconnect", esl.ErrTimeout, true},
		{"the kill is not confirmed, then the retry timer", esl.ErrTimeout, false},
	} {
		for _, dir := range bothBotDirections {
			t.Run(tc.name+"/"+dir.name, func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
				rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
					if strings.HasPrefix(cmd, "uuid_kill "+cust) {
						rig.sw.setDown(true)
						return "", tc.err, true
					}
					return "", nil, false
				})
				rig.reconcile(t)
				rig.sw.setOnAPI(nil)

				// The link stays down for longer than EndLeg's follow-up waits.
				rig.elapse(telephony.HangupCheckAfter+time.Second, cust, bot)
				rig.fireAll()
				mustNotBeHungUp(t, rig, "the link was down")

				rig.sw.setDown(false)
				rig.elapse(botSessionGrace, cust, bot)
				if tc.isByTheHook {
					rig.reconcile(t)
				} else {
					rig.fireAll()
				}
				mustBeHungUpOnce(t, rig, cust, bot)
				rig.sw.isStubborn = true // still clearing the legs
				for range 3 {
					rig.elapse(time.Minute)
					rig.reconcile(t)
					rig.fireAll()
				}
				mustBeHungUpOnce(t, rig, cust, bot)
				endsWithOneRow(t, rig, book, cust, bot)
			})
		}
	}
}

// The caller of an old bridge moves to another leg after the kill that was not
// confirmed: nothing may hang them up any more.
func TestAnOldBotCallsCallerWhoMovedOnAfterALostKillIsLeftAlone(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			rig, book, call, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "uuid_kill ") {
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})
			rig.reconcile(t)
			rig.sw.setOnAPI(nil)

			agent := uuid.Must(uuid.NewV7())
			rig.sw.add(rig.clock.now(), personLeg(agent, call, cust))
			rig.sw.setDumpHeader(cust, "Other-Leg-Unique-ID", agent.String())

			rig.elapse(telephony.HangupCheckAfter+time.Second, cust, bot)
			rig.fireAll()
			rig.reconcile(t)
			mustNotBeHungUp(t, rig, "the caller had moved to another leg")

			end := rig.clock.now()
			rig.hangup(t, bot, "NORMAL_CLEARING", end)
			rig.hangup(t, agent.String(), "NORMAL_CLEARING", end)
			rig.hangup(t, cust, "NORMAL_CLEARING", end)
			waitCDRs(t, book, 1)
		})
	}
}

func personLeg(id, call uuid.UUID, cust string) chanSpec {
	return chanSpec{id: id, callState: "ACTIVE", answered: true, application: "bridge",
		age: 5 * time.Second, peer: cust, vars: map[string]string{
			"aicc_call_id": call.String(), "aicc_extension": "1007", "aicc_dest": "1007",
		}}
}

// unreadCases are the ways the cold pass can fail to read the legs it listed.
var unreadCases = []struct {
	name string
	fail func(rig *recoveryRig, cust, bot string)
}{
	{"the bot's leg", func(rig *recoveryRig, _, bot string) { rig.failDumps(bot) }},
	{"the customer's leg", func(rig *recoveryRig, cust, _ string) { rig.failDumps(cust) }},
	{"both legs", func(rig *recoveryRig, cust, bot string) { rig.failDumps(cust, bot) }},
	{"the link drops after the listing", func(rig *recoveryRig, _, _ string) {
		rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
			if strings.HasPrefix(cmd, "uuid_dump ") {
				rig.sw.setDown(true)
			}
			return "", nil, false
		})
	}},
}

// A leg the cold pass listed and could not read is not settled by it: the first
// pass that can read it judges the call as the cold pass would have.
func TestABotCallTheColdPassCouldNotReadIsEndedByALaterPass(t *testing.T) {
	for _, tc := range unreadCases {
		for _, age := range []heldBotAge{bothHeldAges[0], oldBridge} {
			for _, dir := range bothBotDirections {
				t.Run(tc.name+"/"+age.name+"/"+dir.name, func(t *testing.T) {
					rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)
					tc.fail(rig, cust, bot)
					rig.reconcile(t)
					mustNotBeHungUp(t, rig, "the call had not been read")

					rig.sw.setOnAPI(nil)
					rig.sw.setDown(false)
					rig.elapse(time.Second, cust, bot)
					rig.reconcile(t)
					if age.bridgedAgo < botSessionGrace {
						mustNotBeHungUp(t, rig, "the bridge was younger than the grace")
						rig.elapse(botSessionGrace, cust, bot)
						rig.fireAll()
					}
					mustBeHungUpOnce(t, rig, cust, bot)
					rig.sw.isStubborn = true // still clearing the legs
					rig.reconcile(t)
					rig.fireAll()
					mustBeHungUpOnce(t, rig, cust, bot)
					endsWithOneRow(t, rig, book, cust, bot)
				})
			}
		}
	}
}

// The row is the one the call gets when the cold pass reads both legs: a bot leg
// read before its customer's must not decide the call's type or its numbers.
func TestACallReadByALaterPassGetsTheRowOfTheColdPass(t *testing.T) {
	for _, dir := range bothBotDirections {
		rowOf := func(t *testing.T, fail func(rig *recoveryRig, cust, bot string)) [4]string {
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
			rig.sw.setDumpHeader(cust, "Caller-Caller-ID-Number", "18688886661")
			fail(rig, cust, bot)
			rig.reconcile(t)
			rig.sw.setOnAPI(nil)
			rig.sw.setDown(false)
			rig.sw.isStubborn = true
			rig.reconcile(t)
			rig.hangup(t, cust, ReconcileCause, rig.clock.now())
			rig.hangup(t, bot, ReconcileCause, rig.clock.now())
			row := waitCDRs(t, book, 1)[0]
			return [4]string{string(row.CallType), row.FromNumber, row.ToNumber, row.HangupCause}
		}
		for _, tc := range unreadCases {
			t.Run(tc.name+"/"+dir.name, func(t *testing.T) {
				want := rowOf(t, func(*recoveryRig, string, string) {})
				if got := rowOf(t, tc.fail); got != want {
					t.Errorf("row = %q, want %q", got, want)
				}
			})
		}
	}
}

// Both legs unread, and the switch gives them one at a time.
func TestABotCallWhoseLegsAreReadOnePassApartIsEnded(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, isBotFirst := range []bool{true, false} {
			t.Run(dir.name+"/bot first "+strconv.FormatBool(isBotFirst), func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
				rig.failDumps(cust, bot)
				rig.reconcile(t)
				second := bot
				if isBotFirst {
					second = cust
				}
				rig.failDumps(second)
				rig.reconcile(t)
				mustNotBeHungUp(t, rig, "one leg was still unread")
				rig.sw.setOnAPI(nil)
				rig.reconcile(t)
				mustBeHungUpOnce(t, rig, cust, bot)
				endsWithOneRow(t, rig, book, cust, bot)
			})
		}
	}
}

// By the pass that reads the leg, this process may have opened its session.
func TestAnUnreadLegWithASessionByTheLaterPassIsLeftAlone(t *testing.T) {
	for _, tc := range unreadCases {
		for _, dir := range bothBotDirections {
			t.Run(tc.name+"/"+dir.name, func(t *testing.T) {
				rig, book, call, cust, bot := botCallRig(t, dir.inbound, oldBridge, false)
				tc.fail(rig, cust, bot)
				rig.reconcile(t)

				rig.sessions[call] = true
				rig.sw.setDumpVar(cust, "aicc_bot_started", "true")
				rig.sw.setOnAPI(nil)
				rig.sw.setDown(false)
				rig.reconcile(t)
				rig.fireAll()
				mustNotBeHungUp(t, rig, "the call has a session in this process")

				rig.hangup(t, cust, "NORMAL_CLEARING", rig.clock.now())
				rig.hangup(t, bot, "NORMAL_CLEARING", rig.clock.now())
				waitCDRs(t, book, 0) // the row is the session's
			})
		}
	}
}

// An unread leg that turns out to be a caller on a person, or in a queue.
func TestAnUnreadLegThatIsNotOnABotIsLeftAlone(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, isQueued := range []bool{false, true} {
			t.Run(dir.name+"/queued "+strconv.FormatBool(isQueued), func(t *testing.T) {
				rig := newRecoveryRig(t)
				call, cust, agent := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
				c := chanSpec{id: cust, inbound: dir.inbound, callState: "ACTIVE", answered: true,
					application: "callcenter", age: 90 * time.Second,
					vars: map[string]string{"aicc_call_id": call.String(), "aicc_did": "95099", "aicc_bot_started": "true"}}
				if !isQueued {
					c.application, c.peer = "bridge", agent.String()
					rig.sw.add(t0, personLeg(agent, call, cust.String()))
				}
				rig.sw.add(t0, c)
				rig.failDumps(cust.String())
				rig.reconcile(t)
				rig.sw.setOnAPI(nil)
				rig.reconcile(t)
				rig.fireAll()
				mustNotBeHungUp(t, rig, "the caller was not on a bot")
			})
		}
	}
}

// The later pass that settles an unread leg ends no other call for want of a
// session: not one the cold pass had not listed, nor one it had read.
func TestALaterPassJudgesOnlyTheCallsTheColdPassCouldNotRead(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			rig, _, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
			readCust, readBot := deadBot(rig, nil)
			hasSession := true
			rig.hasBotFn = func(uuid.UUID) bool { return hasSession }
			rig.failDumps(cust, bot)
			rig.reconcile(t)

			hasSession = false
			newCust, newBot := deadBot(rig, nil)
			rig.sw.setOnAPI(nil)
			rig.reconcile(t)
			rig.fireAll()
			mustBeHungUpOnce(t, rig, cust, bot)
			for _, id := range []string{readCust, readBot, newCust, newBot} {
				if _, isKilled := rig.sw.killed(id); isKilled {
					t.Errorf("%s was hung up for want of a session on a later pass", id)
				}
			}
		})
	}
}

// The service asks for another pass until each unread channel is read or gone,
// and only for the cold pass's.
func TestALaterPassIsNeededUntilEveryUnreadChannelIsReadOrGone(t *testing.T) {
	rig, _, _, cust, bot := botCallRig(t, true, oldBridge, true)
	rig.failDumps(cust, bot)
	for range 2 {
		rig.reconcile(t)
		if !rig.svc.HasUnreadChannels() {
			t.Fatal("no later pass is asked for with two channels unread")
		}
	}
	rig.failDumps(cust)
	rig.reconcile(t)
	if !rig.svc.HasUnreadChannels() {
		t.Fatal("no later pass is asked for with one channel unread")
	}
	rig.sw.end(cust)
	rig.failDumps(bot) // read once already
	rig.reconcile(t)
	if rig.svc.HasUnreadChannels() {
		t.Error("a later pass is still asked for, with each channel read or gone")
	}
}

// A later pass runs beside the event stream. A leg that was ringing when it was
// read and has been answered since is not armed again.
func TestALegAnsweredSinceItWasReadIsNotArmedAgain(t *testing.T) {
	rig := newRecoveryRig(t)
	rig.cold = false
	call, id := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	rig.sw.add(t0, chanSpec{id: id, callState: "RINGING", age: 10 * time.Second,
		vars: aiVars(call, "95099", "en", "18688886666")})
	rig.svc.armUntil(id.String(), t0.Add(50*time.Second), continuation{proceed: func() {}})
	rig.svc.releaseLeg(id.String())

	live, err := rig.coord.AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rig.svc.HandleSwitchEvent(telephony.SwitchEvent{Kind: telephony.KindChannelAnswer, ChannelID: id.String()})
	rig.svc.Recover(t.Context(), live, rig.hasBot, false)

	if rig.pendingLeg(id.String()) != nil {
		t.Error("a leg that had been answered was armed again")
	}
}

// A call that ends while a later pass is reading the switch stays ended, and
// keeps its one row.
func TestACallThatEndsDuringALaterPassIsNotAdoptedAgain(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, bothHeldAges[0], true)
			rig.reconcile(t)
			slow := uuid.Must(uuid.NewV7())
			rig.sw.add(t0, chanSpec{id: slow, callState: "ACTIVE"})
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "uuid_dump "+slow.String()) {
					rig.hangup(t, cust, "NORMAL_CLEARING", rig.clock.now())
					rig.hangup(t, bot, "NORMAL_CLEARING", rig.clock.now())
				}
				return "", nil, false
			})
			rig.reconcile(t)
			waitCDRs(t, book, 1)
			if bound := rig.registry.BoundChannels(); len(bound) != 0 {
				t.Errorf("the ended call is back on the books: %v", bound)
			}
		})
	}
}

// The retry of a lost kill meets a reconnect: each leg is hung up once.
func TestTheRetryOfALostKillRacingAReconnectEndsTheCallOnce(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "uuid_kill ") {
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})
			rig.reconcile(t)
			rig.sw.setOnAPI(nil)
			rig.sw.isStubborn = true
			rig.elapse(botSessionGrace, cust, bot)

			var wg sync.WaitGroup
			wg.Go(rig.fireAll)
			wg.Go(func() { rig.reconcile(t) })
			wg.Wait()
			// The attempt that found the other in flight left the call to it.
			mustBeHungUpOnce(t, rig, cust, bot)
			endsWithOneRow(t, rig, book, cust, bot)
		})
	}
}

// The later pass meets the caller's own hangup: nothing of the call is left
// behind, and it never gets two rows.
func TestALaterPassRacingTheCallersHangupLeavesNothingBehind(t *testing.T) {
	for _, tc := range unreadCases[:3] {
		for _, dir := range bothBotDirections {
			t.Run(tc.name+"/"+dir.name, func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
				tc.fail(rig, cust, bot)
				rig.reconcile(t)
				rig.sw.setOnAPI(nil)

				var wg sync.WaitGroup
				wg.Go(func() { rig.reconcile(t) })
				wg.Go(func() {
					rig.hangup(t, cust, "NORMAL_CLEARING", rig.clock.now())
					rig.hangup(t, bot, "NORMAL_CLEARING", rig.clock.now())
				})
				wg.Wait()
				rig.fireAll()
				time.Sleep(30 * time.Millisecond) // let a second writer show itself
				if got := book.all(); len(got) > 1 {
					t.Errorf("%d rows, want at most one", len(got))
				}
				if bound := rig.registry.BoundChannels(); len(bound) != 0 {
					t.Errorf("legs of an ended call are on the books: %v", bound)
				}
			})
		}
	}
}

// The two legs fail on different passes: the call is still judged by the first
// pass that sees it whole, and the retry runs until then.
func TestABotCallWhoseLegsFailOnDifferentPassesIsEnded(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, isBoth := range []bool{false, true} {
			for _, isBotFirst := range []bool{false, true} {
				name := dir.name + "/cold pass read neither " + strconv.FormatBool(isBoth) + "/bot unread first " + strconv.FormatBool(isBotFirst)
				t.Run(name, func(t *testing.T) {
					rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldBridge, true)
					first, second := cust, bot
					if isBotFirst {
						first, second = bot, cust
					}
					passes := [][]string{{first}, {second}, {first}}
					if isBoth {
						passes[0] = []string{cust, bot}
					}
					for i, fails := range passes {
						rig.failDumps(fails...)
						rig.reconcile(t)
						mustNotBeHungUp(t, rig, "the call had not been seen whole")
						if !rig.svc.HasUnreadChannels() {
							t.Fatalf("no later pass is asked for after pass %d", i+1)
						}
					}
					rig.sw.setOnAPI(nil)
					rig.reconcile(t)
					mustBeHungUpOnce(t, rig, cust, bot)
					if rig.svc.HasUnreadChannels() {
						t.Error("a later pass is still asked for")
					}
					endsWithOneRow(t, rig, book, cust, bot)
				})
			}
		}
	}
}

// While a channel is unread no call can be said to be over.
func TestACallMayBeLiveWhileAChannelIsUnread(t *testing.T) {
	for _, tc := range unreadCases {
		t.Run(tc.name, func(t *testing.T) {
			rig, _, call, cust, bot := botCallRig(t, false, oldBridge, true)
			rig.svc.isLive = rig.registry.IsLive
			tc.fail(rig, cust, bot)
			rig.reconcile(t)
			if !rig.svc.MayBeLive(call) {
				t.Fatal("a call that is up was given up for lost after the cold pass")
			}
			rig.sw.setOnAPI(nil)
			rig.sw.setDown(false)
			rig.reconcile(t)
			if !rig.svc.MayBeLive(call) || rig.svc.MayBeLive(uuid.Must(uuid.NewV7())) {
				t.Error("with every channel read, the calls that may be live are not the registry's")
			}
		})
	}
}

// addHandDialled puts on the switch a leg an agent dialled by hand on a DID.
func addHandDialled(rig *recoveryRig) string {
	id := uuid.Must(uuid.NewV7())
	rig.sw.add(t0, chanSpec{id: id, callState: "ACTIVE", answered: true, age: 30 * time.Second,
		vars: map[string]string{"aicc_call_id": uuid.Must(uuid.NewV7()).String(), "aicc_did": "95011", "aicc_dest": "13900000009"}})
	return id.String()
}

// A hand-dialled leg that hangs up after the pass read it takes no line: its
// hangup has come and gone, and nothing else would give the line back.
func TestAHandDialledLegThatEndedSinceItWasReadTakesNoLine(t *testing.T) {
	rig := newRecoveryRig(t)
	ended, up := addHandDialled(rig), addHandDialled(rig)
	live, err := rig.coord.AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rig.hangup(t, ended, "NORMAL_CLEARING", rig.clock.now())
	rig.svc.Recover(t.Context(), live, rig.hasBot, false)
	if got := rig.svc.LinesInUse("95011"); got != 1 {
		t.Errorf("%d lines in use, want 1: the leg that is up", got)
	}
	rig.hangup(t, up, "NORMAL_CLEARING", rig.clock.now())
	if got := rig.svc.LinesInUse("95011"); got != 0 {
		t.Errorf("%d lines in use after both ended, want 0", got)
	}
}

// A hand-dialled leg created after the listing keeps the line it was counted
// for; one whose hangup was lost gives it back.
func TestAHandDialledLegCreatedSinceTheListingKeepsItsLine(t *testing.T) {
	rig := newRecoveryRig(t)
	lost := addHandDialled(rig)
	rig.reconcile(t)
	rig.sw.end(lost) // the hangup never arrives
	live, err := rig.coord.AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	created := addHandDialled(rig)
	if !rig.svc.lines.Observe(created, uuid.Must(uuid.NewV7()), "95011") {
		t.Fatal("setup: the new leg was not counted")
	}
	rig.svc.Recover(t.Context(), live, rig.hasBot, false)
	if got := rig.svc.lines.Observed(); !slices.Equal(got, []string{created}) {
		t.Errorf("counted legs = %v, want only the one that is up: %s", got, created)
	}
}

// A pass can take longer than an answer is remembered for. A leg read while it
// was parked, a moment after its answer, is on the bot by the time the pass
// comes to it, and is left alone. One that had long been parked when it was
// read is ended.
func TestALegReadJustAfterItsAnswerIsNotHungUpByASlowPass(t *testing.T) {
	for _, tc := range []struct {
		name           string
		answeredBefore time.Duration
		isEnded        bool
	}{
		{"parked for a moment", time.Second, false},
		{"parked for long", recentFor, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRecoveryRig(t)
			call, id := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
			rig.sw.add(t0, chanSpec{id: id, callState: "ACTIVE", answered: true, application: "park",
				age: 40 * time.Second, vars: aiVars(call, "95099", "en", "18688886666")})
			rig.svc.markAnswered(id.String())
			rig.clock.advance(tc.answeredBefore)
			live, err := rig.coord.AdoptLiveChannels(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			// Four dumps after this one timed out.
			live[0].ReadAge = 40 * time.Second
			rig.clock.advance(live[0].ReadAge)
			rig.svc.markAnswered("another leg")

			rig.svc.Recover(t.Context(), live, rig.hasBot, false)
			if _, isKilled := rig.sw.killed(id.String()); isKilled != tc.isEnded {
				t.Errorf("hung up = %v, want %v", isKilled, tc.isEnded)
			}
			rig.svc.HandleSwitchEvent(telephony.SwitchEvent{Kind: telephony.KindChannelHangup, ChannelID: id.String()})
			if _, isKept := rig.svc.answered[id.String()]; isKept {
				t.Error("the answer of a leg that hung up is still remembered")
			}
		})
	}
}

// The hangup of a hand-dialled leg meets the pass at any point: the line is free
// once both are done.
func TestAHandDialledLegsHangupRacingAPassFreesTheLine(t *testing.T) {
	rig := newRecoveryRig(t)
	leg := addHandDialled(rig)
	var wg sync.WaitGroup
	wg.Go(func() { rig.reconcile(t) })
	wg.Go(func() { rig.hangup(t, leg, "NORMAL_CLEARING", rig.clock.now()) })
	wg.Wait()
	if got := rig.svc.LinesInUse("95011"); got != 0 {
		t.Errorf("%d lines in use after the leg ended, want 0", got)
	}
}

// failExists makes the switch give no answer about whether a channel is up.
func (r *recoveryRig) failExists() {
	r.sw.setOnAPI(func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "uuid_exists ") {
			return "", esl.ErrTimeout, true
		}
		return "", nil, false
	})
}

// addPlaced puts on the switch an AI outbound leg that rings on 95099, and
// returns its call and its channel.
func addPlaced(rig *recoveryRig) (uuid.UUID, string) {
	call, id := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	rig.sw.add(t0, chanSpec{id: id, callState: "RINGING", age: 5 * time.Second,
		vars: aiVars(call, "95099", "en", "18688886666")})
	return call, id.String()
}

// The hangup of a hand-dialled leg is lost and the switch does not answer the
// question about it. The line is given back once it does, without another pass,
// and a leg that turns out to be up keeps its line.
func TestALegTheSwitchDidNotAnswerAboutIsAskedAboutAgain(t *testing.T) {
	for _, isUp := range []bool{false, true} {
		t.Run("up "+strconv.FormatBool(isUp), func(t *testing.T) {
			rig := newRecoveryRig(t)
			leg := addHandDialled(rig)
			rig.reconcile(t)
			if !isUp {
				rig.sw.end(leg) // the hangup never arrives
			}
			rig.failExists()
			// Two passes whose listing does not show the leg: the second meets
			// the retry of the first.
			for range 2 {
				rig.svc.Recover(t.Context(), nil, rig.hasBot, false)
			}
			rig.fireAll()
			if n := rig.timers.count(); n != 2 {
				t.Errorf("%d timers, want one per question that is open: 2 in turn", n)
			}
			if got := rig.svc.LinesInUse("95011"); got != 1 {
				t.Fatalf("%d lines in use without an answer, want 1", got)
			}
			rig.sw.setOnAPI(nil)
			rig.fireAll()
			want := 0
			if isUp {
				want = 1
			}
			if got := rig.svc.LinesInUse("95011"); got != want {
				t.Errorf("%d lines in use after the answer, want %d", got, want)
			}
			if n := rig.timers.count(); n != 2 {
				t.Errorf("the switch is asked again after its answer: %d timers, want 2", n)
			}
		})
	}
}

// An AI outbound call that ends after the pass read its leg has given its line
// back already, and nothing would give it back a second time. That holds also
// when the switch does not answer the first question about the leg.
func TestAPlacedCallThatEndedSinceItWasReadTakesNoLine(t *testing.T) {
	for _, isAnswerLost := range []bool{false, true} {
		t.Run("first answer lost "+strconv.FormatBool(isAnswerLost), func(t *testing.T) {
			rig := newRecoveryRig(t)
			ended, endedLeg := addPlaced(rig)
			up, _ := addPlaced(rig)
			live, err := rig.coord.AdoptLiveChannels(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			rig.hangup(t, endedLeg, "NORMAL_CLEARING", rig.clock.now())
			rig.svc.CallEnded(ended)
			if isAnswerLost {
				rig.failExists()
			}
			rig.svc.Recover(t.Context(), live, rig.hasBot, false)
			rig.sw.setOnAPI(nil)
			if isAnswerLost {
				rig.fireLineChecks()
			}
			if rig.svc.lines.Holds(ended) || !rig.svc.lines.Holds(up) {
				t.Errorf("the ended call holds a line = %v, the one that is up = %v; want false, true",
					rig.svc.lines.Holds(ended), rig.svc.lines.Holds(up))
			}
			if got := rig.svc.LinesInUse("95099"); got != 1 {
				t.Errorf("%d lines in use, want 1", got)
			}
		})
	}
}

// fireLineChecks fires the timers that ask again about a line, and no other.
func (r *recoveryRig) fireLineChecks() {
	r.timers.mu.Lock()
	timers := slices.Clone(r.timers.timers)
	r.timers.mu.Unlock()
	for i, timer := range timers {
		if timer.d == lineRecheck {
			r.timers.fireAt(i)
		}
	}
}
