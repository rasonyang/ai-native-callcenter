// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"slices"
	"time"
)

// Counters are a contact's two budgets, spent.
type Counters struct {
	// Attempts are the attempts that reached the customer.
	Attempts int
	// SystemFailures are the attempts that never did.
	SystemFailures int
}

// Add spends what an outcome costs.
func (c Counters) Add(o Outcome) Counters {
	switch ClassOf(o) {
	case ClassReached:
		c.Attempts++
	case ClassSystem:
		c.SystemFailures++
	}
	return c
}

// Remove gives back what an outcome cost: the inverse of Add, never below
// zero. It is how a later, fuller CDR replaces the outcome of an attempt
// without counting the attempt twice.
func (c Counters) Remove(o Outcome) Counters {
	switch ClassOf(o) {
	case ClassReached:
		c.Attempts = max(0, c.Attempts-1)
	case ClassSystem:
		c.SystemFailures = max(0, c.SystemFailures-1)
	}
	return c
}

// SettleReason says which rule of Settle decided a contact's fate. It is for
// the log only: it never reaches the API, the database or the event stream.
type SettleReason string

const (
	// SettleLeadDoNotCall: the call recorded a DO_NOT_CALL lead.
	SettleLeadDoNotCall SettleReason = "LEAD_DO_NOT_CALL"
	// SettleLeadRecorded: the call recorded any other lead, so the customer
	// talked to the bot, whatever the outcome says.
	SettleLeadRecorded SettleReason = "LEAD_RECORDED"
	// SettleInvalidNumber: the number cannot be dialled.
	SettleInvalidNumber SettleReason = "INVALID_NUMBER"
	// SettleDNCSkipped: the number is on the do-not-call list.
	SettleDNCSkipped SettleReason = "DNC_SKIPPED"
	// SettleContactOnDNC: the contact was already on the list.
	SettleContactOnDNC SettleReason = "CONTACT_ON_DNC"
	// SettleAnswered: the outcome says the customer was reached.
	SettleAnswered SettleReason = "ANSWERED"
	// SettleNotRetried: the policy does not retry this outcome.
	SettleNotRetried SettleReason = "NOT_RETRIED"
	// SettleBudgetSpent: the attempts or system failures budget is used up.
	SettleBudgetSpent SettleReason = "BUDGET_SPENT"
	// SettleRetry: the contact is dialled again at NextAttemptAt.
	SettleRetry SettleReason = "RETRY"
)

// Settlement is what an ended attempt does to its contact.
type Settlement struct {
	Status ContactStatus
	// Reason is the rule that decided Status; it is for the log.
	Reason SettleReason
	// NextAttemptAt is when the contact may be dialled again; nil unless the
	// contact is ACTIVE.
	NextAttemptAt *time.Time
	// RetryAt is the time the retry policy gave: the call's end plus the
	// outcome's interval, before the schedule moved it. NextAttemptAt is never
	// earlier. Nil unless the contact is ACTIVE. Kept apart so that a calling
	// window changed later can judge the contact again from its policy, never
	// shortening its interval (design 10 section 8.1).
	RetryAt *time.Time
}

// Settle decides a contact's fate after an attempt ended with outcome.
// counters already include that attempt. lead is the intent the call recorded
// ("" for none). finishedAt is when the call ended; the retry is measured from
// it. s is the contact's schedule: a retry that falls outside it moves to the
// next window's start and is never dropped.
//
// The rules, in order:
//
//   - a lead of DO_NOT_CALL ends the contact as DNC, whatever the outcome;
//   - MACHINE_ANSWERED with a LOW or NONE lead, or none, is settled as a call
//     that reached a phone and not a person (#664): when the policy lists it
//     in RetryOutcomes and attempts are below maxAttempts it stays ACTIVE, due
//     at finishedAt plus its own interval and moved into the schedule as any
//     retry; otherwise it ends as DONE (the lead-recorded reason with a lead,
//     the answered one without) when the policy does not list it, and, when it
//     does and the budget is spent, as DONE with a lead and EXHAUSTED without.
//     A HIGH or MEDIUM lead is a customer's interest and takes the next rule;
//     the finish routine has already made such an attempt ANSWERED;
//   - any other recorded lead (HIGH, MEDIUM, LOW, NONE) ends it as DONE and
//     never has a next attempt, whatever the outcome: a recorded lead proves
//     the customer talked to the bot, even when the call's own outcome is
//     lost (an UNKNOWN left by a restart) (#264);
//   - INVALID_NUMBER and DNC_SKIPPED end it as INVALID_NUMBER and DNC;
//   - an answered outcome (ANSWERED, BOT_FAILED, OVERFLOW) ends it as DONE and
//     never has a next attempt, however the call went;
//   - an outcome the policy does not retry ends it as EXHAUSTED: nothing more
//     will be tried, and last_outcome says why;
//   - a budget spent (attempts at maxAttempts for a reached outcome,
//     system_failures at maxSystemRetries for a system one) ends it as
//     EXHAUSTED;
//   - otherwise it stays ACTIVE, due at finishedAt plus the outcome's
//     interval (the transient backoff for TRANSIENT, LINE_REJECTED and
//     ORIGINATE_FAILED, counted by system_failures) and moved into the
//     schedule. RetryAt keeps the time before the move.
func Settle(p RetryPolicy, c Counters, o Outcome, lead LeadIntent, finishedAt time.Time, s Schedule) Settlement {
	switch {
	case lead == LeadDoNotCall:
		return Settlement{Status: ContactDoNotCall, Reason: SettleLeadDoNotCall}
	case o == OutcomeMachineAnswered && lead != LeadHigh && lead != LeadMedium:
		return settleMachine(p, c, lead, finishedAt, s)
	case lead != "":
		return Settlement{Status: ContactDone, Reason: SettleLeadRecorded}
	case o == OutcomeInvalidNumber:
		return Settlement{Status: ContactInvalidNumber, Reason: SettleInvalidNumber}
	case o == OutcomeDNCSkipped:
		return Settlement{Status: ContactDoNotCall, Reason: SettleDNCSkipped}
	case IsAnsweredOutcome(o):
		return Settlement{Status: ContactDone, Reason: SettleAnswered}
	case !slices.Contains(p.RetryOutcomes, o):
		return Settlement{Status: ContactExhausted, Reason: SettleNotRetried}
	}

	var wait time.Duration
	switch ClassOf(o) {
	case ClassReached:
		if c.Attempts >= p.MaxAttempts {
			return Settlement{Status: ContactExhausted, Reason: SettleBudgetSpent}
		}
		wait = p.interval(o)
	case ClassSystem:
		if c.SystemFailures >= p.MaxSystemRetries {
			return Settlement{Status: ContactExhausted, Reason: SettleBudgetSpent}
		}
		wait = p.TransientBackoff.Wait(c.SystemFailures)
	default:
		return Settlement{Status: ContactExhausted, Reason: SettleNotRetried}
	}
	return retryAfter(wait, finishedAt, s)
}

// settleMachine settles a MACHINE_ANSWERED attempt whose lead, if any, is LOW
// or NONE: what answered was a machine, so the lead does not end the contact
// when the campaign redials such calls, and the redial is paid for as any call
// that reached a phone.
func settleMachine(p RetryPolicy, c Counters, lead LeadIntent, finishedAt time.Time, s Schedule) Settlement {
	isRedialled := slices.Contains(p.RetryOutcomes, OutcomeMachineAnswered)
	switch {
	case isRedialled && c.Attempts < p.MaxAttempts:
		return retryAfter(p.interval(OutcomeMachineAnswered), finishedAt, s)
	case lead != "":
		return Settlement{Status: ContactDone, Reason: SettleLeadRecorded}
	case !isRedialled:
		return Settlement{Status: ContactDone, Reason: SettleAnswered}
	}
	return Settlement{Status: ContactExhausted, Reason: SettleBudgetSpent}
}

// interval is the wait after a reached outcome: the policy's, or the default
// table's for a policy stored before the outcome had one.
func (p RetryPolicy) interval(o Outcome) time.Duration {
	sec, ok := p.IntervalSec[o]
	if !ok {
		sec = DefaultRetryPolicy().IntervalSec[o]
	}
	return time.Duration(sec) * time.Second
}

// retryAfter keeps the contact ACTIVE, due wait after finishedAt, moved into
// the schedule; RetryAt keeps the time before the move.
func retryAfter(wait time.Duration, finishedAt time.Time, s Schedule) Settlement {
	retry := finishedAt.Add(wait)
	due := retry
	if open, ok := s.NextOpen(due); ok {
		due = open
	}
	return Settlement{Status: ContactActive, Reason: SettleRetry, NextAttemptAt: &due, RetryAt: &retry}
}

// Wait is the delay before retry number n (1 for the first): BaseSec times
// Factor to the power n-1, never more than CapSec.
func (b Backoff) Wait(n int) time.Duration {
	capped := time.Duration(b.CapSec) * time.Second
	wait := time.Duration(b.BaseSec) * time.Second
	for i := 1; i < n; i++ {
		if wait >= capped || b.Factor <= 1 {
			break
		}
		wait *= time.Duration(b.Factor)
	}
	return min(wait, capped)
}
