// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"errors"
	"slices"
	"testing"
)

// The machine kinds the bot writes as the CDR's userData.botMachineKind: three
// by the callee's wording (#409), one by how a call assistant that plays the
// customer speaks (#743).
var machineKinds = []string{"VOICEMAIL", "CALL_ASSISTANT", "CARRIER_ANNOUNCEMENT", "CUSTOMER_PLAYING_ASSISTANT"}

// An answered call the bot marked is MACHINE_ANSWERED whatever the kind: the
// kind is kept for reports and never decides (#664).
func TestAnAnsweredCallTheBotMarkedIsMachineAnsweredWhateverTheKind(t *testing.T) {
	for _, kind := range append(slices.Clone(machineKinds), "A_KIND_NOT_SEEN_YET") {
		t.Run(kind, func(t *testing.T) {
			for name, end := range map[string]CallEnd{
				"talked and hung up":           {HangupCause: "NORMAL_CLEARING", IsAnswered: true, HasBot: true},
				"ended at the session limit":   {HangupCause: "SESSION_LIMIT", IsAnswered: true, HasBot: true},
				"vanished after a bot talked":  {HangupCause: CauseVanished, IsAnswered: true, HasBot: true},
				"a cause that would retry":     {HangupCause: "USER_BUSY", IsAnswered: true, HasBot: true},
				"another bot reason":           {HangupCause: "NORMAL_CLEARING", IsAnswered: true, HasBot: true, BotReason: "FLOW_INSTRUCTED"},
				"the far end's 487 after ring": {HangupCause: CauseOriginatorCancel, IsAnswered: true, HasBot: true, SIPStatus: 487, HasRingProgress: true},
			} {
				end.MachineKind = kind
				got := Classify(end)
				if got != OutcomeMachineAnswered {
					t.Errorf("%s: Classify = %s, want MACHINE_ANSWERED", name, got)
				}
				if !IsAnsweredOutcome(got) || ClassOf(got) != ClassReached || !IsTouched(got) || !CountsTowardsDailyCap(got) || !DoesRing(got) {
					t.Errorf("%s: %s is not paid for as an answered call that reached a phone", name, got)
				}
			}
		})
	}
}

// A mark does not hide the bot side's failure: every BOT_FAILED case stays
// BOT_FAILED, so a marked call can still trip the provider breaker.
func TestAMarkedCallTheBotSideFailedOnIsStillBotFailed(t *testing.T) {
	for name, end := range map[string]CallEnd{
		"provider failed":                    {HangupCause: "MEDIA_OR_PROVIDER_FAILURE", IsAnswered: true, IsFailed: true, HasBot: true},
		"reaped by recovery":                 {HangupCause: CauseRecovery, IsAnswered: true, HasBot: true},
		"answered after the window closed":   {HangupCause: CauseLateAnswer, IsAnswered: true},
		"the bridge to the bot never ran":    {HangupCause: CauseBotBridgeUnconfirmed, IsAnswered: true},
		"the bot's session never started":    {HangupCause: CauseBotStartFailed, IsAnswered: true, HasBot: true},
		"the bot leg was refused":            {HangupCause: "NORMAL_TEMPORARY_FAILURE", IsAnswered: true, BotReason: BotReasonLegFailed},
		"vanished with no bot":               {HangupCause: CauseVanished, IsAnswered: true},
		"no bot slot":                        {HangupCause: CauseOverflow, IsAnswered: true},
		"no bot slot and the answer is lost": {HangupCause: CauseOverflow},
	} {
		want := OutcomeBotFailed
		if end.HangupCause == CauseOverflow {
			want = OutcomeOverflow
		}
		for _, kind := range machineKinds {
			end.MachineKind = kind
			if got := Classify(end); got != want {
				t.Errorf("%s, marked %s: Classify = %s, want %s", name, kind, got, want)
			}
		}
	}
}

// A call with no mark is classified as before, and a mark on a call nobody
// answered says nothing about the outcome.
func TestACallWithNoMarkIsClassifiedAsBefore(t *testing.T) {
	for name, tt := range map[string]struct {
		end  CallEnd
		want Outcome
	}{
		"talked and hung up":          {CallEnd{HangupCause: "NORMAL_CLEARING", IsAnswered: true, HasBot: true}, OutcomeAnswered},
		"hung up within a second":     {CallEnd{HangupCause: "NORMAL_CLEARING", IsAnswered: true}, OutcomeAnswered},
		"vanished after a bot talked": {CallEnd{HangupCause: CauseVanished, IsAnswered: true, HasBot: true}, OutcomeAnswered},
		"provider failed":             {CallEnd{HangupCause: "MEDIA_OR_PROVIDER_FAILURE", IsAnswered: true, IsFailed: true, HasBot: true}, OutcomeBotFailed},
	} {
		if got := Classify(tt.end); got != tt.want {
			t.Errorf("%s: Classify = %s, want %s", name, got, tt.want)
		}
	}
	for name, tt := range map[string]struct {
		end  CallEnd
		want Outcome
	}{
		"rang out":          {CallEnd{HangupCause: "NO_ANSWER", MachineKind: "VOICEMAIL"}, OutcomeNoAnswer},
		"busy":              {CallEnd{HangupCause: "USER_BUSY", MachineKind: "CARRIER_ANNOUNCEMENT"}, OutcomeBusy},
		"a placement error": {CallEnd{HangupCause: "GATEWAY_DOWN", IsPlacementFailure: true, MachineKind: "VOICEMAIL"}, OutcomeOriginateFailed},
	} {
		if got := Classify(tt.end); got != tt.want {
			t.Errorf("unanswered, %s: Classify = %s, want %s", name, got, tt.want)
		}
	}
}

// The redial is a retry outcome a campaign chooses, never a default, and it
// has an interval of its own (#664).
func TestTheRedialOfAMachineIsARetryOutcomeLeftOutOfTheDefault(t *testing.T) {
	t.Parallel()
	d := DefaultRetryPolicy()
	if slices.Contains(d.RetryOutcomes, OutcomeMachineAnswered) {
		t.Errorf("the default retry outcomes %v redial a machine", d.RetryOutcomes)
	}
	if d.IntervalSec[OutcomeMachineAnswered] != 2*3600 || d.IntervalSec[OutcomeMachineAnswered] != d.IntervalSec[OutcomeNoAnswer] {
		t.Errorf("the default interval after a machine = %d, want 7200, NO_ANSWER's default", d.IntervalSec[OutcomeMachineAnswered])
	}
	norm, err := d.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(norm.RetryOutcomes, OutcomeMachineAnswered) || norm.IntervalSec[OutcomeMachineAnswered] != 7200 {
		t.Errorf("the normalized default: %v %v, want no redial and an interval of 7200", norm.RetryOutcomes, norm.IntervalSec)
	}

	on := DefaultRetryPolicy()
	on.RetryOutcomes = append(on.RetryOutcomes, OutcomeMachineAnswered)
	on.IntervalSec = map[Outcome]int{OutcomeNoAnswer: 30 * 60}
	got, err := on.Normalize()
	if err != nil {
		t.Fatalf("a campaign that redials a machine is refused: %v", err)
	}
	if !slices.Contains(got.RetryOutcomes, OutcomeMachineAnswered) {
		t.Errorf("retry outcomes = %v, want MACHINE_ANSWERED kept", got.RetryOutcomes)
	}
	if got.IntervalSec[OutcomeMachineAnswered] != 7200 || got.IntervalSec[OutcomeNoAnswer] != 1800 {
		t.Errorf("intervals = %v, want 7200 after a machine whatever NO_ANSWER's is", got.IntervalSec)
	}

	own := DefaultRetryPolicy()
	own.RetryOutcomes = []Outcome{OutcomeMachineAnswered}
	own.IntervalSec = map[Outcome]int{OutcomeMachineAnswered: 3 * 3600}
	if got, err := own.Normalize(); err != nil || got.IntervalSec[OutcomeMachineAnswered] != 3*3600 ||
		!slices.Equal(got.RetryOutcomes, []Outcome{OutcomeMachineAnswered}) {
		t.Errorf("a campaign's own interval after a machine: %v %v %v", got.RetryOutcomes, got.IntervalSec, err)
	}
	for _, sec := range []int{30, 31 * 24 * 3600} {
		bad := DefaultRetryPolicy()
		bad.IntervalSec = map[Outcome]int{OutcomeMachineAnswered: sec}
		if _, err := bad.Normalize(); !errors.Is(err, ErrValidation) {
			t.Errorf("an interval of %d s after a machine: err = %v, want a validation error", sec, err)
		}
	}
	// The other answered outcomes are still no choice.
	for _, o := range []Outcome{OutcomeAnswered, OutcomeBotFailed, OutcomeOverflow} {
		p := DefaultRetryPolicy()
		p.RetryOutcomes = []Outcome{o}
		if _, err := p.Normalize(); !errors.Is(err, ErrValidation) {
			t.Errorf("%s as a retry outcome: err = %v, want a validation error", o, err)
		}
	}
}

// machineRedial is the default policy with the machine's redial asked for.
func machineRedial() RetryPolicy {
	p := DefaultRetryPolicy()
	p.RetryOutcomes = append(p.RetryOutcomes, OutcomeMachineAnswered)
	return p
}

// Without the redial a machine-answered contact is DONE, as an answered one
// always was, with or without a LOW or NONE lead.
func TestWithoutTheRedialAMachineAnsweredContactIsDone(t *testing.T) {
	s := settleWindow(t)
	now := at(t, "America/New_York", "2026-06-01 10:00")
	p := DefaultRetryPolicy()
	c := Counters{}.Add(OutcomeMachineAnswered)
	if got := Settle(p, c, OutcomeMachineAnswered, "", now, s); got.Status != ContactDone || got.Reason != SettleAnswered ||
		got.NextAttemptAt != nil || got.RetryAt != nil {
		t.Errorf("no lead: %+v, want DONE (ANSWERED) and no next attempt", got)
	}
	for _, lead := range []LeadIntent{LeadLow, LeadNone, LeadHigh, LeadMedium} {
		if got := Settle(p, c, OutcomeMachineAnswered, lead, now, s); got.Status != ContactDone || got.Reason != SettleLeadRecorded || got.NextAttemptAt != nil {
			t.Errorf("lead %s: %+v, want DONE (LEAD_RECORDED) and no next attempt", lead, got)
		}
	}
}

// With the redial a machine-answered contact is dialled again on maxAttempts,
// its own interval after the call, a LOW or NONE lead included; a HIGH or
// MEDIUM one is a customer's interest and ends it, and a DO_NOT_CALL wins.
func TestWithTheRedialAMachineAnsweredContactIsDialledAgain(t *testing.T) {
	s := settleWindow(t)
	now := at(t, "America/New_York", "2026-06-01 10:00")
	p := machineRedial()
	p.IntervalSec[OutcomeNoAnswer] = 30 * 60 // the machine's interval does not follow it
	c := Counters{}.Add(OutcomeMachineAnswered)
	if c.Attempts != 1 || c.SystemFailures != 0 {
		t.Fatalf("a machine-answered attempt costs %+v, want one of maxAttempts", c)
	}
	want := at(t, "America/New_York", "2026-06-01 12:00")
	for _, lead := range []LeadIntent{"", LeadLow, LeadNone} {
		got := Settle(p, c, OutcomeMachineAnswered, lead, now, s)
		if got.Status != ContactActive || got.Reason != SettleRetry || got.NextAttemptAt == nil || got.RetryAt == nil ||
			!got.NextAttemptAt.Equal(want) || !got.RetryAt.Equal(want) {
			t.Errorf("lead %q: %+v, want ACTIVE and due at 12:00, 2 h after the call", lead, got)
		}
	}
	for _, lead := range []LeadIntent{LeadHigh, LeadMedium} {
		if got := Settle(p, c, OutcomeMachineAnswered, lead, now, s); got.Status != ContactDone || got.NextAttemptAt != nil {
			t.Errorf("lead %s: %+v, want DONE and no next attempt", lead, got)
		}
	}
	if got := Settle(p, c, OutcomeMachineAnswered, LeadDoNotCall, now, s); got.Status != ContactDoNotCall || got.Reason != SettleLeadDoNotCall || got.NextAttemptAt != nil {
		t.Errorf("DO_NOT_CALL: %+v, want DNC", got)
	}
	// A policy stored before the outcome had an interval waits the default.
	old := machineRedial()
	delete(old.IntervalSec, OutcomeMachineAnswered)
	if got := Settle(old, c, OutcomeMachineAnswered, "", now, s); got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(want) {
		t.Errorf("a policy with no interval after a machine: next %v, want %v", got.NextAttemptAt, want)
	}
	// A campaign's own interval is waited.
	own := machineRedial()
	own.IntervalSec[OutcomeMachineAnswered] = 24 * 3600
	if got := Settle(own, c, OutcomeMachineAnswered, "", now, s); got.NextAttemptAt == nil ||
		!got.NextAttemptAt.Equal(at(t, "America/New_York", "2026-06-02 10:00")) {
		t.Errorf("a campaign's own interval of a day: next %v, want Tuesday 10:00", got.NextAttemptAt)
	}
}

// The last allowed attempt: with the redial on, a machine-answered contact
// whose budget is spent is EXHAUSTED, as for NO_ANSWER, or DONE when the call
// recorded a lead. One attempt before it is still dialled again.
func TestTheLastAllowedAttemptAnsweredByAMachine(t *testing.T) {
	s := settleWindow(t)
	now := at(t, "America/New_York", "2026-06-01 10:00")
	p := machineRedial()
	last := Counters{Attempts: p.MaxAttempts - 1}.Add(OutcomeMachineAnswered)
	if got := Settle(p, last, OutcomeMachineAnswered, "", now, s); got.Status != ContactExhausted || got.Reason != SettleBudgetSpent || got.NextAttemptAt != nil {
		t.Errorf("the last attempt, no lead: %+v, want EXHAUSTED (BUDGET_SPENT)", got)
	}
	for _, lead := range []LeadIntent{LeadLow, LeadNone} {
		if got := Settle(p, last, OutcomeMachineAnswered, lead, now, s); got.Status != ContactDone || got.Reason != SettleLeadRecorded || got.NextAttemptAt != nil {
			t.Errorf("the last attempt, lead %s: %+v, want DONE (LEAD_RECORDED)", lead, got)
		}
	}
	earlier := Counters{Attempts: p.MaxAttempts - 2}.Add(OutcomeMachineAnswered)
	if got := Settle(p, earlier, OutcomeMachineAnswered, LeadLow, now, s); got.Status != ContactActive {
		t.Errorf("one before the last, lead LOW: %+v, want ACTIVE", got)
	}
	// Without the redial the budget does not matter: DONE.
	if got := Settle(DefaultRetryPolicy(), last, OutcomeMachineAnswered, "", now, s); got.Status != ContactDone || got.Reason != SettleAnswered {
		t.Errorf("the last attempt without the redial: %+v, want DONE (ANSWERED)", got)
	}
}

// The redial lands in the contact's calling window, as any retry: 2 h after a
// call at 17:00 is 19:00, past the close, so it moves to the next morning, and
// past Friday's close to Monday; RetryAt keeps the policy's time.
func TestTheRedialOfAMachineLandsInsideTheCallingWindow(t *testing.T) {
	const zone = "America/New_York"
	s := settleWindow(t)
	p := machineRedial()
	for _, tt := range []struct {
		finished, retry, next string
	}{
		{"2026-06-01 10:00", "2026-06-01 12:00", "2026-06-01 12:00"},
		{"2026-06-01 17:00", "2026-06-01 19:00", "2026-06-02 09:00"},
		{"2026-06-05 17:30", "2026-06-05 19:30", "2026-06-08 09:00"},
	} {
		got := Settle(p, Counters{}.Add(OutcomeMachineAnswered), OutcomeMachineAnswered, "", at(t, zone, tt.finished), s)
		if got.Status != ContactActive || got.NextAttemptAt == nil || got.RetryAt == nil {
			t.Fatalf("finished %s: %+v, want ACTIVE with a next attempt", tt.finished, got)
		}
		if !got.RetryAt.Equal(at(t, zone, tt.retry)) || !got.NextAttemptAt.Equal(at(t, zone, tt.next)) {
			t.Errorf("finished %s: retry %v next %v, want retry %s next %s", tt.finished,
				got.RetryAt.In(s.Zone), got.NextAttemptAt.In(s.Zone), tt.retry, tt.next)
		}
		if !s.IsOpen(*got.NextAttemptAt) {
			t.Errorf("finished %s: next %v is outside the window", tt.finished, got.NextAttemptAt.In(s.Zone))
		}
	}
}

// A machine-answered call is an answered call for the provider breaker: the
// bot heard and judged the machine, so it ends a run of BOT_FAILED as
// ANSWERED does.
func TestAMachineAnsweredCallEndsTheProviderBreakersRun(t *testing.T) {
	const m = 5
	recent := slices.Concat(repeat(OutcomeBotFailed, 2), []Outcome{OutcomeMachineAnswered}, repeat(OutcomeBotFailed, m))
	if ProviderBreakerTrips(recent, m) {
		t.Error("the provider breaker tripped over a machine-answered call in the run")
	}
	if !ProviderBreakerTrips(slices.Concat(repeat(OutcomeBotFailed, m), []Outcome{OutcomeMachineAnswered}), m) {
		t.Error("m bot failures after a machine-answered call did not trip the provider breaker")
	}
	if TrunkBreakerTrips(slices.Concat(repeat(OutcomeTransient, 3), []Outcome{OutcomeMachineAnswered}, repeat(OutcomeTransient, 3)), 4) {
		t.Error("a machine-answered call is a customer outcome for the trunk breaker and must break its run")
	}
}

// A redial keeps the counters honest: a revision that turns the attempt into
// another reached outcome moves nothing.
func TestAMachineAnsweredAttemptIsCountedOnce(t *testing.T) {
	c := Counters{}.Add(OutcomeMachineAnswered)
	if got := c.Remove(OutcomeMachineAnswered).Add(OutcomeAnswered); got != c {
		t.Errorf("revised to ANSWERED: %+v, want %+v", got, c)
	}
	if got := c.Remove(OutcomeMachineAnswered); got != (Counters{}) {
		t.Errorf("removed: %+v, want nothing spent", got)
	}
}
