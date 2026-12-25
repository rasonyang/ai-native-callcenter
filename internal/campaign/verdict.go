// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"slices"
	"time"
)

// LeadVerdict is what a text model reading the finished call said about the
// lead the flow declared (design 10 section 11.1). It is set only on an
// attempt whose lead was judged; the values are byte-identical to the
// contract's CampaignLeadVerdict and to campaign_attempts.lead_verdict.
type LeadVerdict string

const (
	// VerdictPending: the judgement is owed and its deadline has not passed.
	VerdictPending LeadVerdict = "PENDING"
	// VerdictConfirmed: a callee line states acceptance in plain words, or asks
	// for a person to call back about the offer.
	VerdictConfirmed LeadVerdict = "CONFIRMED"
	// VerdictUndecided: a live person talked about the offer and neither
	// accepted nor refused it, or accepted in words that have to be inferred.
	VerdictUndecided LeadVerdict = "UNDECIDED"
	// VerdictRefused: the callee declined, deferred without asking for a person
	// to call back, or took an acceptance back.
	VerdictRefused LeadVerdict = "REFUSED"
	// VerdictMachine: a voicemail prompt, call assistant (also one that plays
	// the customer), IVR or carrier announcement answered.
	VerdictMachine LeadVerdict = "MACHINE"
	// VerdictNoEvidence: no callee words bear on the offer.
	VerdictNoEvidence LeadVerdict = "NO_EVIDENCE"
	// VerdictNotJudged: no verdict was reached before the deadline (the model
	// failed, timed out or answered something unusable); the declared lead
	// stands.
	VerdictNotJudged LeadVerdict = "NOT_JUDGED"
)

// LeadVerdictCause says why a verdict is NOT_JUDGED. The values are
// byte-identical to the contract's CampaignLeadVerdictCause and to
// campaign_attempts.lead_verdict_cause; it is empty on every other verdict.
type LeadVerdictCause string

const (
	// CauseRateLimited: the text model answered that its rate limit was
	// reached, and the deadline left no room to try again.
	CauseRateLimited LeadVerdictCause = "RATE_LIMITED"
	// CauseTimedOut: the text model did not answer in time.
	CauseTimedOut LeadVerdictCause = "TIMED_OUT"
	// CauseModelError: the text model failed or answered something unusable.
	CauseModelError LeadVerdictCause = "MODEL_ERROR"
	// CauseDeadlinePassed: the deadline passed before a verdict was reached,
	// for instance while the judgement waited for a free request.
	CauseDeadlinePassed LeadVerdictCause = "DEADLINE_PASSED"
)

// AllLeadVerdictCauses is every cause, in declaration order.
func AllLeadVerdictCauses() []LeadVerdictCause {
	return []LeadVerdictCause{CauseRateLimited, CauseTimedOut, CauseModelError, CauseDeadlinePassed}
}

// IsValid reports whether c is one of the causes.
func (c LeadVerdictCause) IsValid() bool { return slices.Contains(AllLeadVerdictCauses(), c) }

// AllLeadVerdicts is every verdict, PENDING included, in declaration order.
func AllLeadVerdicts() []LeadVerdict {
	return []LeadVerdict{VerdictPending, VerdictConfirmed, VerdictUndecided, VerdictRefused,
		VerdictMachine, VerdictNoEvidence, VerdictNotJudged}
}

// IsValid reports whether v is one of the verdicts.
func (v LeadVerdict) IsValid() bool { return slices.Contains(AllLeadVerdicts(), v) }

// IsFinal reports whether v ends a judgement: every verdict but PENDING.
func (v LeadVerdict) IsFinal() bool { return v != VerdictPending && v.IsValid() }

// The bounds of one judgement, from the moment the CDR is written. The
// verdict must land before LeadJudgeDeadline; the call's webhook delivery is
// held LeadJudgeHold, so a verdict that lands in time always replaces the held
// payload before it can go out, and one that never lands lets the held
// payload (which already says NOT_JUDGED) go out by itself.
const (
	LeadJudgeDeadline = 30 * time.Second
	LeadJudgeHold     = 35 * time.Second
)

// IsLeadJudgeable reports whether a declared lead is one a text model can read
// at all: HIGH and MEDIUM, the two that record the customer's interest. Which
// of them a deployment reads is its LeadJudgeIntents.
func IsLeadJudgeable(i LeadIntent) bool { return i == LeadHigh || i == LeadMedium }

// LeadJudgeIntents are the declared leads a deployment's text model reads
// (AICC_LEAD_JUDGE_INTENTS, design 10 section 11.1): HIGH, MEDIUM or both. A
// call that declared a lead left out of them is finished as if the judge were
// off. Empty, nothing is judged: the judge is off.
type LeadJudgeIntents []LeadIntent

// IsJudged reports whether a call that declared the lead i is judged.
func (s LeadJudgeIntents) IsJudged(i LeadIntent) bool {
	return IsLeadJudgeable(i) && slices.Contains(s, i)
}

// LeadJudgeRule is when a finished campaign call the bot handled alone is
// owed a judgement: its declared lead is one of Intents, or it lasted at least
// MinDuration. The two are triggers of one judgement, never two passes.
type LeadJudgeRule struct {
	// Intents are the declared leads that are judged whatever the duration
	// (AICC_LEAD_JUDGE_INTENTS).
	Intents LeadJudgeIntents
	// MinDuration (AICC_LEAD_JUDGE_MIN_DURATION) is the billed duration, answer
	// to end, from which a call is judged whatever it declared, including
	// none. Zero turns the rule off.
	MinDuration time.Duration
}

// IsOn reports whether any call is judged.
func (r LeadJudgeRule) IsOn() bool { return len(r.Intents) > 0 || r.MinDuration > 0 }

// IsOwed reports whether a call that declared the lead (empty or NONE when the
// flow recorded none) and was billed billSec seconds is owed a judgement.
func (r LeadJudgeRule) IsOwed(declared LeadIntent, billSec int) bool {
	if r.Intents.IsJudged(declared) {
		return true
	}
	return r.MinDuration > 0 && time.Duration(billSec)*time.Second >= r.MinDuration
}

// LeadAfterVerdict is the effective lead a verdict leaves of the one the flow
// declared (owner decision, 2026-11-24). For a declared HIGH or MEDIUM:
// CONFIRMED keeps it; UNDECIDED lowers HIGH to MEDIUM; REFUSED, MACHINE and
// NO_EVIDENCE leave the call with no lead (NONE); NOT_JUDGED, and a judgement
// still PENDING, keep it. For any other declared lead (NONE, LOW) CONFIRMED
// makes it MEDIUM (the judge never creates HIGH, which files a callback) and
// every other verdict leaves it as declared; DO_NOT_CALL is never changed.
func LeadAfterVerdict(declared LeadIntent, v LeadVerdict) LeadIntent {
	if !IsLeadJudgeable(declared) {
		if v == VerdictConfirmed && declared != LeadDoNotCall {
			return LeadMedium
		}
		return declared
	}
	switch v {
	case VerdictUndecided:
		if declared == LeadHigh {
			return LeadMedium
		}
		return declared
	case VerdictRefused, VerdictMachine, VerdictNoEvidence:
		return LeadNone
	default:
		return declared
	}
}
