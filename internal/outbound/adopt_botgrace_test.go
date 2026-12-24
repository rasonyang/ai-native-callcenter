// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

type botCallDirection struct {
	name    string
	inbound bool
}

var bothBotDirections = []botCallDirection{
	{name: "outbound", inbound: false},
	{name: "inbound", inbound: true},
}

type heldBotAge struct {
	name        string
	bridgedAgo  time.Duration
	unknownAge  bool
	wantGrace   time.Duration
	wantHeldRep int
}

var bothHeldAges = []heldBotAge{
	{name: "bridge 2s old", bridgedAgo: 2 * time.Second, wantGrace: botSessionGrace - 2*time.Second, wantHeldRep: 1},
	{name: "bridge age unknown", unknownAge: true, wantGrace: botSessionGrace, wantHeldRep: 0},
}

// botCallRig sets up a recovery rig with a CDR ledger attached and a bridged
// customer+bot call. started puts aicc_bot_started on the customer leg (a
// session that had already started before the crash); leaving it false models
// a bridge whose session may still be opening.
func botCallRig(t *testing.T, inbound bool, age heldBotAge, started bool) (*recoveryRig, *cdrBook, uuid.UUID, string, string) {
	t.Helper()
	rig := newRecoveryRig(t)
	book := &cdrBook{}
	rig.coord.AttachCDR(telephony.NewCDRAssembler(book, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil))))

	call := uuid.Must(uuid.NewV7())
	cust := uuid.Must(uuid.NewV7())
	bot := uuid.Must(uuid.NewV7())

	custVars := aiVars(call, "95099", "en", "18688886666")
	if inbound {
		custVars = map[string]string{
			"aicc_call_id":  call.String(),
			"aicc_did":      "95099",
			"aicc_language": "en",
		}
	}
	if started {
		custVars["aicc_bot_started"] = "true"
	}
	c := chanSpec{
		id: cust, inbound: inbound, callState: "ACTIVE", answered: true,
		application: "bridge", age: 10 * time.Second, peer: bot.String(),
		vars: custVars, bridgedAgo: age.bridgedAgo, noBridgeTimes: age.unknownAge,
	}
	b := chanSpec{
		id: bot, callState: "ACTIVE", answered: true, application: "bridge",
		age: 8 * time.Second, peer: cust.String(),
		bridgedAgo: age.bridgedAgo, noBridgeTimes: age.unknownAge,
		vars: map[string]string{
			"aicc_call_id": call.String(),
			"aicc_did":     "95099",
			"aicc_dest":    "95099",
		},
	}
	rig.sw.add(t0, c)
	rig.sw.add(t0, b)
	return rig, book, call, cust.String(), bot.String()
}

func waitCDRs(t *testing.T, book *cdrBook, want int) []store.CDR {
	t.Helper()
	if want > 0 {
		deadline := time.Now().Add(2 * time.Second)
		for len(book.all()) < want && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	time.Sleep(30 * time.Millisecond) // let any stray second writer settle
	got := book.all()
	if len(got) != want {
		t.Fatalf("%d CDRs written, want %d: %+v", len(got), want, got)
	}
	return got
}

// A bot call bridged under the grace (2 s old) or with unknown bridge age, and
// still without a session once the grace passes, is ended on the second look
// (customer leg first, then bot leg, with RECOVERY_ON_TIMER_EXPIRE) and gets
// exactly one CDR.
func TestHeldBotCallWithNoSessionIsEndedAfterGraceAndGetsOneCDR(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, age := range bothHeldAges {
			t.Run(dir.name+"/"+age.name, func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

				rep := rig.reconcile(t)
				if rep.OrphanedBot != 0 || rep.Held != age.wantHeldRep {
					t.Fatalf("cold pass report = %+v, want OrphanedBot=0 Held=%d", rep, age.wantHeldRep)
				}
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Fatalf("cold pass hung up %v, want nothing hung up yet", kills)
				}
				if got := rig.timers.count(); got != 1 {
					t.Fatalf("%d timers started, want 1 second-look timer", got)
				}
				if got := rig.timers.lastDuration(); got != age.wantGrace {
					t.Errorf("second-look delay = %v, want %v", got, age.wantGrace)
				}

				rig.clock.advance(age.wantGrace)
				rig.timers.fire(t)

				kills := rig.sw.killList()
				wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
				if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
					t.Fatalf("kills = %v, want customer then bot: %v", kills, wantKills)
				}

				end := rig.clock.now()
				rig.hangup(t, cust, ReconcileCause, end)
				rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))

				cdrs := waitCDRs(t, book, 1)
				if cdrs[0].HangupCause != ReconcileCause {
					t.Errorf("hangupCause = %q, want %q", cdrs[0].HangupCause, ReconcileCause)
				}
			})
		}
	}
}

// A held bot call whose caller hangs up before the second look is not hung up
// by us and still gets exactly one CDR, with the caller's own cause.
func TestHeldBotCallEndedByCallerBeforeSecondLookGetsOneCDR(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, age := range bothHeldAges {
			t.Run(dir.name+"/"+age.name, func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

				rig.reconcile(t)
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Fatalf("cold pass hung up %v", kills)
				}

				rig.clock.advance(time.Second)
				end := rig.clock.now()
				rig.hangup(t, cust, "NORMAL_CLEARING", end)
				rig.hangup(t, bot, "NORMAL_CLEARING", end.Add(10*time.Millisecond))

				cdrs := waitCDRs(t, book, 1)
				if cdrs[0].HangupCause != "NORMAL_CLEARING" {
					t.Errorf("hangupCause = %q, want NORMAL_CLEARING", cdrs[0].HangupCause)
				}

				rig.clock.advance(age.wantGrace)
				if rig.timers.count() > 0 {
					rig.timers.fire(t)
				}
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Errorf("second look hung up %v after caller had already ended", kills)
				}
				waitCDRs(t, book, 1)
			})
		}
	}
}

// A held bot call whose session opens during the grace is left alone at the
// second look, and when it later ends the telephony path writes no CDR (the
// row stays the bot's).
func TestHeldBotCallWhoseSessionOpensDuringGraceIsNotHungUpAndWritesNoTelephonyCDR(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, age := range bothHeldAges {
			t.Run(dir.name+"/"+age.name, func(t *testing.T) {
				// No aicc_bot_started yet at the cold pass: the session has not
				// started yet and is still opening.
				rig, book, call, cust, bot := botCallRig(t, dir.inbound, age, false)

				rig.reconcile(t)

				// Session opens during the grace and stamps aicc_bot_started.
				rig.sessions[call] = true
				rig.sw.setDumpVar(cust, "aicc_bot_started", "true")

				rig.clock.advance(age.wantGrace)
				if rig.timers.count() > 0 {
					rig.timers.fire(t)
				}
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Fatalf("second look hung up a live session: %v", kills)
				}

				// The call ends normally: the bot owns the CDR, so the
				// telephony path must write none.
				end := rig.clock.now().Add(10 * time.Second)
				rig.hangup(t, cust, "NORMAL_CLEARING", end)
				rig.hangup(t, bot, "NORMAL_CLEARING", end.Add(10*time.Millisecond))

				waitCDRs(t, book, 0)
			})
		}
	}
}

// If the bot's leg has already ended and the caller is still up at the second
// look (e.g. moved on to the fallback queue or a person), the second look does
// not hang the caller up, and the call gets one CDR when it eventually ends.
func TestHeldBotCallWhoseCallerLeftTheBotLegIsLeftAlone(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, age := range bothHeldAges {
			t.Run(dir.name+"/"+age.name, func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

				rig.reconcile(t)

				// The bot leg ends while the caller stays up.
				rig.clock.advance(time.Second)
				rig.hangup(t, bot, "NORMAL_CLEARING", rig.clock.now())

				rig.clock.advance(age.wantGrace)
				if rig.timers.count() > 0 {
					rig.timers.fire(t)
				}
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Fatalf("second look hung up a caller who had left the bot leg: %v", kills)
				}

				// Caller eventually hangs up: one CDR.
				rig.hangup(t, cust, "NORMAL_CLEARING", rig.clock.now().Add(5*time.Second))
				waitCDRs(t, book, 1)
			})
		}
	}
}

// A reconnect during the grace does not cut the call early and does not end it
// twice when the grace passes.
func TestReconnectDuringGraceEndsDeadBotCallOnce(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0] // 2 s old, 3 s grace left
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			// Reconnect 1 s later, still inside the grace.
			rig.clock.advance(time.Second)
			rig.reconcile(t)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("reconnect during grace hung up %v", kills)
			}

			// Grace passes: ended once, customer then bot.
			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)

			// Another reconnect while the switch is still clearing the legs.
			rig.sw.isStubborn = true
			rig.reconcile(t)

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want once each (customer then bot): %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// A second look that arrives while the ESL link is down is not lost: once the
// link comes back and reconciles, the call is ended once (customer then bot)
// and gets one CDR.
func TestSecondLookWhileLinkIsDownEndsCallOnceOnReconnect(t *testing.T) {
	for _, dir := range bothBotDirections {
		for _, age := range bothHeldAges {
			t.Run(dir.name+"/"+age.name, func(t *testing.T) {
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

				rig.reconcile(t)

				// Link drops before the grace ends.
				rig.sw.setDown(true)
				rig.clock.advance(age.wantGrace)
				rig.timers.fire(t)
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Fatalf("kills while link down = %v, want none", kills)
				}

				// Link comes back: reconcile ends the call once.
				rig.sw.setDown(false)
				rig.sw.isStubborn = true
				rig.reconcile(t)
				// A second reconnect right after must not kill again.
				rig.reconcile(t)

				kills := rig.sw.killList()
				wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
				if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
					t.Fatalf("kills = %v, want once each (customer then bot): %v", kills, wantKills)
				}

				end := rig.clock.now()
				rig.hangup(t, cust, ReconcileCause, end)
				rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
				waitCDRs(t, book, 1)
			})
		}
	}
}

// Control: a bridge older than the grace is ended on the cold pass itself, as
// today, and gets one CDR (passes on main as well).
func TestControlOldBotBridgeIsEndedOnColdPass(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			oldAge := heldBotAge{name: "90s", bridgedAgo: 90 * time.Second}
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, oldAge, true)

			rep := rig.reconcile(t)
			if rep.OrphanedBot != 1 {
				t.Fatalf("cold pass report = %+v, want OrphanedBot=1", rep)
			}
			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want customer then bot: %v", kills, wantKills)
			}

			end := t0.Add(95 * time.Second)
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			cdrs := waitCDRs(t, book, 1)
			if cdrs[0].HangupCause != ReconcileCause {
				t.Errorf("hangupCause = %q, want %q", cdrs[0].HangupCause, ReconcileCause)
			}
		})
	}
}

// Concurrency: the second look racing a reconnect once the grace has passed
// ends the call once and writes one CDR.
func TestSecondLookRacingReconnectEndsCallOnce(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)
			if rig.timers.count() != 1 {
				t.Fatalf("timers = %d, want 1", rig.timers.count())
			}
			rig.sw.isStubborn = true
			rig.clock.advance(age.wantGrace)

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				rig.timers.fire(t)
			}()
			go func() {
				defer wg.Done()
				rig.reconcile(t)
			}()
			wg.Wait()

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want once each: %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// Concurrency: the second look racing the caller hanging up before it completes
// never panics, never races, and writes exactly one CDR.
func TestSecondLookRacingCallerHangupWritesOneCDR(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)
			if rig.timers.count() != 1 {
				t.Fatalf("timers = %d, want 1", rig.timers.count())
			}
			rig.clock.advance(age.wantGrace)

			end := rig.clock.now()
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				rig.timers.fire(t)
			}()
			go func() {
				defer wg.Done()
				rig.hangup(t, cust, "NORMAL_CLEARING", end)
				rig.hangup(t, bot, "NORMAL_CLEARING", end.Add(10*time.Millisecond))
			}()
			wg.Wait()

			waitCDRs(t, book, 1)
		})
	}
}

// PR #1032 review #1: when the second look's switch question fails (e.g.
// esl.ErrTimeout) while the ESL link stays up, no reconnect need follow; the
// second look must retry on a timer and end the call once the switch answers.
func TestSecondLookRetriesOnTimerWhenSwitchCheckTimesOut(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)
			if rig.timers.count() != 1 {
				t.Fatalf("timers = %d, want 1", rig.timers.count())
			}

			var failedOnce atomic.Bool
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if (strings.HasPrefix(cmd, "uuid_dump ") || strings.HasPrefix(cmd, "uuid_exists ")) &&
					failedOnce.CompareAndSwap(false, true) {
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})

			// First second look times out while link stays up: nothing killed,
			// and a retry timer is scheduled.
			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("kills after timeout = %v, want none", kills)
			}
			if got := rig.timers.count(); got != 2 {
				t.Fatalf("timers after timeout = %d, want 2 (a retry timer scheduled)", got)
			}

			// Retry timer fires without any reconnect: switch answers now and
			// both legs are hung up (customer then bot).
			rig.clock.advance(botSessionGrace)
			rig.timers.fire(t)

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want customer then bot: %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// PR #1032 review #2: a reconnect during the grace whose bot-leg uuid_dump
// fails leaves PeerChannelID empty on the customer leg, which is missing data,
// not evidence that the caller moved on. The hold must survive it.
func TestReconnectDuringGraceWithUnreadableBotDumpKeepsHold(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			// 1 s into grace: reconnect where the bot leg's uuid_dump fails.
			rig.clock.advance(time.Second)
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if cmd == "uuid_dump "+bot+" json" {
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})
			rig.reconcile(t)
			rig.sw.setOnAPI(nil)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("reconnect during grace hung up %v", kills)
			}

			// After the grace: a normal reconnect ends the call once.
			rig.clock.advance(age.wantGrace)
			rig.sw.isStubborn = true
			rig.reconcile(t)

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want customer then bot: %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// PR #1032 review #3: if the link drops between the second look's check and
// its kills (Hangup returns esl.ErrDown) — whether from the timer or during a
// reconnect settle — the hold is not lost and reap does not swallow the retry:
// the call is ended once on the next reconnect or retry timer.
func TestLinkDropBetweenSecondLookCheckAndKillsStillEndsCallOnce(t *testing.T) {
	for _, tc := range []struct {
		name             string
		dropOnReconnect  bool
		recoverViaReconn bool
	}{
		{name: "timer drop then reconnect", recoverViaReconn: true},
		{name: "timer drop then retry timer", recoverViaReconn: false},
		{name: "reconnect settle drop then reconnect", dropOnReconnect: true, recoverViaReconn: true},
	} {
		for _, dir := range bothBotDirections {
			t.Run(tc.name+"/"+dir.name, func(t *testing.T) {
				age := bothHeldAges[0]
				rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

				rig.reconcile(t)

				// Check/adopt succeeds, then link drops right as uuid_kill is sent.
				var dropped atomic.Bool
				rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
					if strings.HasPrefix(cmd, "uuid_kill ") && dropped.CompareAndSwap(false, true) {
						rig.sw.setDown(true)
						return "", esl.ErrDown, true
					}
					return "", nil, false
				})

				rig.clock.advance(age.wantGrace)
				if tc.dropOnReconnect {
					rig.reconcile(t)
				} else {
					rig.timers.fire(t)
				}
				if kills := rig.sw.killList(); len(kills) != 0 {
					t.Fatalf("kills when link dropped before Hangup = %v, want none", kills)
				}
				if got := rig.timers.count(); got != 2 {
					t.Fatalf("timers after failed kill = %d, want 2 (retry timer scheduled)", got)
				}

				// Switch is reachable again.
				rig.sw.setOnAPI(nil)
				rig.sw.setDown(false)
				rig.sw.isStubborn = true
				if tc.recoverViaReconn {
					rig.reconcile(t)
					rig.reconcile(t)
				} else {
					rig.clock.advance(botSessionGrace)
					rig.timers.fire(t)
					rig.reconcile(t)
				}

				kills := rig.sw.killList()
				wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
				if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
					t.Fatalf("kills = %v, want once each (customer then bot): %v", kills, wantKills)
				}

				end := rig.clock.now()
				rig.hangup(t, cust, ReconcileCause, end)
				rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
				waitCDRs(t, book, 1)
			})
		}
	}
}

// PR #1032 review #4: if the caller is now bridged to another leg (e.g. an
// agent) while the old bot leg is still up in teardown, the second look must
// leave the caller alone.
func TestHeldBotCallWhoseCallerBridgedToAnotherLegWhileBotLegStillUpIsLeftAlone(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, call, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			// Caller moves onto an agent leg while the bot leg has not cleared yet.
			agent := uuid.Must(uuid.NewV7())
			rig.sw.add(t0.Add(time.Second), chanSpec{
				id: agent, callState: "ACTIVE", answered: true, application: "bridge",
				age: time.Second, peer: cust,
				vars: map[string]string{
					"aicc_call_id":   call.String(),
					"aicc_extension": "1007",
					"aicc_dest":      "1007",
				},
			})
			rig.sw.setDumpHeader(cust, "Other-Leg-Unique-ID", agent.String())

			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("second look hung up a caller bridged to another leg: %v", kills)
			}

			// Call ends normally: 1 CDR.
			end := rig.clock.now().Add(5 * time.Second)
			rig.hangup(t, bot, "NORMAL_CLEARING", end)
			rig.hangup(t, agent.String(), "NORMAL_CLEARING", end.Add(10*time.Millisecond))
			rig.hangup(t, cust, "NORMAL_CLEARING", end.Add(20*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// PR #1032 review 2 #1: if the customer leg's uuid_kill returns esl.ErrTimeout
// (link closed after write, kill never ran) and the link is down, a reconnect
// 1 s later must kill customer first and then bot — never the bot leg alone —
// and no blind EndLeg follow-up may hang up a caller who moved on later.
func TestUnconfirmedCustomerKillNeverKillsBotLegAlone(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run("reconnect kills customer then bot/"+dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			// Customer kill is written as the link closes -> ErrTimeout (not
			// run on the switch), and any subsequent switch command gets ErrDown.
			var timedOut atomic.Bool
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if cmd == "uuid_kill "+cust+" "+ReconcileCause && timedOut.CompareAndSwap(false, true) {
					rig.sw.setDown(true)
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})

			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("kills after unconfirmed customer kill = %v, want none", kills)
			}

			// Link is back 1 s later (well inside recentFor=30s): both legs
			// must be hung up, customer first then bot, never bot alone.
			rig.sw.setOnAPI(nil)
			rig.sw.setDown(false)
			rig.sw.isStubborn = true
			rig.clock.advance(time.Second)
			rig.reconcile(t)

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want customer then bot (never bot alone): %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})

		t.Run("no stray follow-up kills caller after move/"+dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			var timedOut atomic.Bool
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if cmd == "uuid_kill "+cust+" "+ReconcileCause && timedOut.CompareAndSwap(false, true) {
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})

			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)
			rig.sw.setOnAPI(nil)

			// Before the retry fires, the bot leg ends and the caller moves on.
			rig.hangup(t, bot, "NORMAL_CLEARING", rig.clock.now().Add(time.Second))

			// Advance past HangupCheckAfter and fire any scheduled timer:
			// caller must NOT be hung up.
			rig.clock.advance(telephony.HangupCheckAfter + botSessionGrace)
			for i := 0; i < rig.timers.count(); i++ {
				rig.timers.fireAt(i)
			}
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("stray follow-up hung up caller who had left the bot: %v", kills)
			}

			rig.hangup(t, cust, "NORMAL_CLEARING", rig.clock.now().Add(time.Second))
			waitCDRs(t, book, 1)
		})
	}
}

// PR #1032 review 2 #2: if kills return esl.ErrTimeout (never ran) and the
// link is down past HangupCheckAfter, the call must stay held and be ended
// once when the link comes back on a later reconnect.
func TestUnconfirmedKillsStillEndCallAfterLinkOutage(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			// Kills return ErrTimeout without running on the switch.
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "uuid_kill ") {
					return "", esl.ErrTimeout, true
				}
				return "", nil, false
			})

			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)

			// Link is down past HangupCheckAfter (20 s) when follow-up fires.
			rig.sw.setOnAPI(nil)
			rig.sw.setDown(true)
			rig.clock.advance(telephony.HangupCheckAfter + botSessionGrace)
			rig.timers.fire(t)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("kills while link down = %v, want none", kills)
			}

			// Link comes back; three reconnects end the call once (customer
			// then bot).
			rig.sw.setDown(false)
			rig.sw.isStubborn = true
			rig.reconcile(t)
			rig.reconcile(t)
			rig.reconcile(t)

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want once each (customer then bot): %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// PR #1032 review 2 #3: settleHeldBot must re-check that the caller is still
// bridged to the bot leg before killing, not trust an earlier listing if the
// bot leg ended between AdoptLiveChannels and Recover.
func TestReconnectSettleRechecksBridgeBeforeKilling(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)

			// Link down when grace ends -> hold stays due.
			rig.sw.setDown(true)
			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)
			rig.sw.setDown(false)

			// Reconnect reads the listing while the bot leg is still up...
			live, err := rig.coord.AdoptLiveChannels(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			// ...then the bot leg ends before Recover runs.
			rig.hangup(t, bot, "NORMAL_CLEARING", rig.clock.now().Add(100*time.Millisecond))

			rig.svc.Recover(t.Context(), live, rig.hasBot, false)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("reconnect settle hung up a caller whose bot leg ended after the listing: %v", kills)
			}

			rig.hangup(t, cust, "NORMAL_CLEARING", rig.clock.now().Add(time.Second))
			waitCDRs(t, book, 1)
		})
	}
}

// Deterministic test holding heldBotCall.inFlight: a reconnect landing while
// the second look is in the middle of its first kill must not send a second
// pair of kills.
func TestReconnectDuringInFlightSecondLookDoesNotDoubleKill(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, _, cust, bot := botCallRig(t, dir.inbound, age, true)

			rig.reconcile(t)
			rig.sw.isStubborn = true
			var nested atomic.Bool
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if strings.HasPrefix(cmd, "uuid_kill "+cust) && nested.CompareAndSwap(false, true) {
					rig.reconcile(t)
				}
				return "", nil, false
			})

			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)

			kills := rig.sw.killList()
			wantKills := []string{cust + " " + ReconcileCause, bot + " " + ReconcileCause}
			if len(kills) != 2 || kills[0] != wantKills[0] || kills[1] != wantKills[1] {
				t.Fatalf("kills = %v, want customer then bot once: %v", kills, wantKills)
			}

			end := rig.clock.now()
			rig.hangup(t, cust, ReconcileCause, end)
			rig.hangup(t, bot, ReconcileCause, end.Add(10*time.Millisecond))
			waitCDRs(t, book, 1)
		})
	}
}

// If a bot session opens while the second look's AreBridged dumps are on the
// wire, the final hasBot re-check before hanging up must save the call and
// leave the CDR to the bot.
func TestSessionOpeningDuringSecondLookCheckSavesTheCall(t *testing.T) {
	for _, dir := range bothBotDirections {
		t.Run(dir.name, func(t *testing.T) {
			age := bothHeldAges[0]
			rig, book, call, cust, bot := botCallRig(t, dir.inbound, age, false)

			rig.reconcile(t)

			// Session opens while AreBridged is reading the bot leg's dump
			// (after the first hasBot check already returned false).
			var opened atomic.Bool
			rig.sw.setOnAPI(func(cmd string) (string, error, bool) {
				if cmd == "uuid_dump "+bot+" json" && opened.CompareAndSwap(false, true) {
					rig.sessions[call] = true
					rig.sw.setDumpVar(cust, "aicc_bot_started", "true")
				}
				return "", nil, false
			})

			rig.clock.advance(age.wantGrace)
			rig.timers.fire(t)
			if kills := rig.sw.killList(); len(kills) != 0 {
				t.Fatalf("second look hung up a session that opened during AreBridged: %v", kills)
			}

			end := rig.clock.now().Add(5 * time.Second)
			rig.hangup(t, cust, "NORMAL_CLEARING", end)
			rig.hangup(t, bot, "NORMAL_CLEARING", end.Add(10*time.Millisecond))
			waitCDRs(t, book, 0)
		})
	}
}
