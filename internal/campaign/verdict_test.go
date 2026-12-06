// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"testing"
	"time"
)

// The owner's table (2026-11-24): what each verdict leaves of the lead the
// flow declared.
func TestAVerdictLeavesTheLeadTheOwnerDecided(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		declared LeadIntent
		verdict  LeadVerdict
		want     LeadIntent
	}{
		{LeadHigh, VerdictConfirmed, LeadHigh},
		{LeadMedium, VerdictConfirmed, LeadMedium},
		{LeadHigh, VerdictUndecided, LeadMedium},
		{LeadMedium, VerdictUndecided, LeadMedium},
		{LeadHigh, VerdictRefused, LeadNone},
		{LeadMedium, VerdictRefused, LeadNone},
		{LeadHigh, VerdictMachine, LeadNone},
		{LeadMedium, VerdictMachine, LeadNone},
		{LeadHigh, VerdictNoEvidence, LeadNone},
		{LeadMedium, VerdictNoEvidence, LeadNone},
		{LeadHigh, VerdictNotJudged, LeadHigh},
		{LeadMedium, VerdictNotJudged, LeadMedium},
		{LeadHigh, VerdictPending, LeadHigh},
		// A call that declared no HIGH or MEDIUM lead: only CONFIRMED moves it,
		// to MEDIUM, never HIGH; every other verdict leaves it as declared.
		{LeadNone, VerdictConfirmed, LeadMedium},
		{LeadLow, VerdictConfirmed, LeadMedium},
		{LeadNone, VerdictUndecided, LeadNone},
		{LeadNone, VerdictRefused, LeadNone},
		{LeadNone, VerdictMachine, LeadNone},
		{LeadNone, VerdictNoEvidence, LeadNone},
		{LeadNone, VerdictNotJudged, LeadNone},
		{LeadNone, VerdictPending, LeadNone},
		{LeadLow, VerdictUndecided, LeadLow},
		{LeadLow, VerdictRefused, LeadLow},
		{LeadLow, VerdictNotJudged, LeadLow},
		{LeadDoNotCall, VerdictConfirmed, LeadDoNotCall},
		{LeadDoNotCall, VerdictRefused, LeadDoNotCall},
	} {
		if got := LeadAfterVerdict(c.declared, c.verdict); got != c.want {
			t.Errorf("%s judged %s leaves %s, want %s", c.declared, c.verdict, got, c.want)
		}
	}
}

func TestOnlyHighAndMediumLeadsAreJudged(t *testing.T) {
	t.Parallel()
	for _, i := range AllLeadIntents() {
		if want := i == LeadHigh || i == LeadMedium; IsLeadJudgeable(i) != want {
			t.Errorf("IsLeadJudgeable(%s) = %v", i, !want)
		}
	}
	// A deployment judges the leads it lists (AICC_LEAD_JUDGE_INTENTS), and
	// never one a judge cannot read, whatever the list says.
	for _, c := range []struct {
		name    string
		intents LeadJudgeIntents
		judged  []LeadIntent
	}{
		{"HIGH, the default", LeadJudgeIntents{LeadHigh}, []LeadIntent{LeadHigh}},
		{"MEDIUM alone", LeadJudgeIntents{LeadMedium}, []LeadIntent{LeadMedium}},
		{"both, as v0.9.2 did", LeadJudgeIntents{LeadHigh, LeadMedium}, []LeadIntent{LeadHigh, LeadMedium}},
		{"both, in the other order", LeadJudgeIntents{LeadMedium, LeadHigh}, []LeadIntent{LeadHigh, LeadMedium}},
		{"none: the judge is off", nil, nil},
		{"a lead no judge reads", LeadJudgeIntents{LeadLow, LeadHigh}, []LeadIntent{LeadHigh}},
	} {
		for _, i := range AllLeadIntents() {
			want := false
			for _, j := range c.judged {
				want = want || i == j
			}
			if got := c.intents.IsJudged(i); got != want {
				t.Errorf("%s: IsJudged(%s) = %v, want %v", c.name, i, got, want)
			}
		}
	}
	if VerdictPending.IsFinal() || !VerdictNotJudged.IsFinal() || LeadVerdict("MAYBE").IsFinal() {
		t.Error("IsFinal: PENDING and unknown values are not final, every verdict is")
	}
	if LeadJudgeHold <= LeadJudgeDeadline {
		t.Errorf("the hold (%s) must outlast the deadline (%s), or a verdict in time could miss the delivery",
			LeadJudgeHold, LeadJudgeDeadline)
	}
}

// A call is owed one judgement when its declared lead is listed or it lasted
// long enough, whichever rule fits; the minimum 0 turns the duration off.
func TestACallIsOwedAJudgementByLeadOrByDuration(t *testing.T) {
	t.Parallel()
	rule := LeadJudgeRule{Intents: LeadJudgeIntents{LeadHigh}, MinDuration: 20 * time.Second}
	for _, c := range []struct {
		declared LeadIntent
		sec      int
		want     bool
	}{
		{LeadHigh, 0, true},
		{LeadHigh, 60, true},
		{LeadMedium, 19, false},
		{LeadMedium, 20, true},
		{LeadNone, 19, false},
		{LeadNone, 20, true},
		{"", 21, true},
		{"", 0, false},
		{LeadLow, 300, true},
	} {
		if got := rule.IsOwed(c.declared, c.sec); got != c.want {
			t.Errorf("IsOwed(%q, %d s) = %v, want %v", c.declared, c.sec, got, c.want)
		}
	}
	off := LeadJudgeRule{Intents: LeadJudgeIntents{LeadHigh}}
	if off.IsOwed("", 600) || off.IsOwed(LeadMedium, 600) || !off.IsOwed(LeadHigh, 1) || !off.IsOn() {
		t.Error("with the duration rule off only the listed leads are judged")
	}
	if (LeadJudgeRule{}).IsOn() || (LeadJudgeRule{}).IsOwed(LeadHigh, 600) {
		t.Error("an empty rule judges nothing")
	}
}

func TestEveryVerdictCauseIsValid(t *testing.T) {
	t.Parallel()
	for _, c := range AllLeadVerdictCauses() {
		if !c.IsValid() {
			t.Errorf("%s is not valid", c)
		}
	}
	if LeadVerdictCause("").IsValid() || LeadVerdictCause("BORED").IsValid() {
		t.Error("an empty or unknown cause is valid")
	}
}
