// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"errors"
	"slices"

	"github.com/google/uuid"
)

// TrunkBreakerTrips reports whether the campaign's most recent n finished
// attempts all ended with a system outcome, TRANSIENT, LINE_REJECTED or
// ORIGINATE_FAILED (design 10 section 7.4): a trunk outage, or a line that
// refuses every call, otherwise spends the whole list's system retries in
// minutes.
// recent is newest first; fewer than n attempts never trip it, nor does one
// that breaks the run. n is AICC_TRUNK_BREAKER_COUNT.
func TrunkBreakerTrips(recent []Outcome, n int) bool {
	if n < 1 || len(recent) < n {
		return false
	}
	for _, o := range recent[:n] {
		if ClassOf(o) != ClassSystem {
			return false
		}
	}
	return true
}

// ProviderBreakerTrips reports whether the last m answered calls all ended
// BOT_FAILED: an answered number is not redialled, so a provider outage burns
// a lead per answered call. recent is newest first. m is
// AICC_PROVIDER_BREAKER_COUNT.
//
// Only answered calls are evidence about the provider. A call nobody answered
// says nothing and is skipped; so is OVERFLOW, which is a shortage of bot
// slots, not a failing provider. An ANSWERED call ends the run: a bot did its
// job. So does a MACHINE_ANSWERED one: the bot heard a machine's words and
// judged them, which takes a working provider.
func ProviderBreakerTrips(recent []Outcome, m int) bool {
	if m < 1 {
		return false
	}
	failed := 0
	for _, o := range recent {
		switch o {
		case OutcomeBotFailed:
			failed++
			if failed == m {
				return true
			}
		case OutcomeAnswered, OutcomeMachineAnswered:
			return false
		}
	}
	return false
}

// DialErrorKinds names the synchronous errors of the call placer that mean
// something to an attempt. They are values the caller hands in, so that this
// package does not import the telephony layer. A nil kind never matches.
type DialErrorKinds struct {
	NumberOnDNC error
	BadNumber   error
	// LineLimit: the DID's outbound line limit is reached (design 10 section
	// 6.6); the placer cannot return it before that slice exists.
	LineLimit error
	// Unconfirmed: the originate reached the switch and its reply did not come
	// back, in time or before the link closed, so the call may still be placed
	// (#221, #302).
	Unconfirmed error
}

// DialVerdict is what a synchronous DialAI error does to the attempt.
type DialVerdict struct {
	// IsVoid: the attempt is deleted, nothing is counted, the contact is due
	// again at once.
	IsVoid bool
	// IsPending: the outcome is not known yet. The attempt stays in flight and
	// is finished by its CDR, or by the ring-timeout backstop, from what the
	// switch actually did.
	IsPending bool
	// Outcome is how the attempt finishes; empty when IsVoid or IsPending.
	Outcome Outcome
}

// ClassifyDialError maps the error DialAI returned before any channel existed
// (design 10 section 5.3):
//
//	number on DNC      -> DNC_SKIPPED
//	bad number         -> INVALID_NUMBER
//	DID line limit     -> void
//	unconfirmed        -> pending
//	anything else      -> ORIGINATE_FAILED
//
// An unconfirmed placement is not a failure: the switch may run the originate
// late, and counting it ORIGINATE_FAILED while the customer's phone rings would
// both lie and schedule a second call to them.
func ClassifyDialError(err error, k DialErrorKinds) DialVerdict {
	is := func(target error) bool { return target != nil && errors.Is(err, target) }
	switch {
	case is(k.Unconfirmed):
		return DialVerdict{IsPending: true}
	case is(k.NumberOnDNC):
		return DialVerdict{Outcome: OutcomeDNCSkipped}
	case is(k.BadNumber):
		return DialVerdict{Outcome: OutcomeInvalidNumber}
	case is(k.LineLimit):
		return DialVerdict{IsVoid: true}
	}
	return DialVerdict{Outcome: OutcomeOriginateFailed}
}

// IsCarrierRefusal reports whether a finished attempt is the carrier refusing
// the number: an INVALID_NUMBER outcome whose hangup cause is one the cause
// table maps to INVALID_NUMBER (UNALLOCATED_NUMBER, INVALID_NUMBER_FORMAT,
// NUMBER_CHANGED), with or without a SIP status. The platform's own
// INVALID_NUMBER, a number it refused to dial (hangup cause INVALID_NUMBER,
// outbound.ErrBadNumber), is not the carrier's and is not one.
func IsCarrierRefusal(o Outcome, hangupCause string) bool {
	return o == OutcomeInvalidNumber && causeOutcomes[hangupCause] == OutcomeInvalidNumber
}

// CarrierRefusalCauses are the hangup causes IsCarrierRefusal accepts, derived
// from the cause table, sorted. The store filters on them.
func CarrierRefusalCauses() []string {
	var out []string
	for cause, o := range causeOutcomes {
		if o == OutcomeInvalidNumber {
			out = append(out, cause)
		}
	}
	slices.Sort(out)
	return out
}

// RecentAttempt is what the carrier-refusal breaker reads of one finished
// attempt (#804).
type RecentAttempt struct {
	AttemptID   uuid.UUID
	ContactID   uuid.UUID
	Outcome     Outcome
	HangupCause string
	// HadEarlierRefusal: an earlier attempt of the same contact, in this
	// campaign, was a carrier refusal too. Such a contact is one the breaker
	// put back; its second refusal settles it for good.
	HadEarlierRefusal bool
	// IsLatest: the attempt is still its contact's latest one
	// (campaign_contacts.last_attempt_id). A refusal that is not was followed by
	// another dial: the contact was put back, and what it says now is what the
	// later attempt said.
	IsLatest bool
}

// CarrierRefusalBreakerTrips reads the campaign's recent finished attempts,
// newest first, since its last start or resume, and reports whether the run of
// carrier refusals at their head is n or longer, with the attempts that run
// counted (design 10 section 7.4). A carrier that refuses every INVITE because
// the call goes out in the wrong form, or with a wrong prefix, looks call by
// call like a list of unallocated numbers; the run says which it is.
//
//   - A carrier refusal counts.
//   - Skipped, neither counting nor breaking the run: a system outcome
//     (TRANSIENT, LINE_REJECTED, ORIGINATE_FAILED), DNC_SKIPPED, the
//     platform's own INVALID_NUMBER, and a carrier refusal of a contact that
//     already had one: a contact the breaker put back settles INVALID_NUMBER
//     for good at its second refusal, which must not pause the campaign again
//     on every resume. So is a carrier refusal that is no longer its
//     contact's latest attempt: after a restart the run reaches back past a
//     resume, and the first refusals of the run that paused the campaign must
//     not trip it again.
//   - Any other outcome breaks the run.
//
// n is AICC_CARRIER_REFUSAL_BREAKER_COUNT. The returned attempt ids are the
// counted ones, empty unless it trips.
func CarrierRefusalBreakerTrips(recent []RecentAttempt, n int) (bool, []uuid.UUID) {
	if n < 1 {
		return false, nil
	}
	var counted []uuid.UUID
scan:
	for _, a := range recent {
		switch {
		case IsCarrierRefusal(a.Outcome, a.HangupCause):
			if !a.HadEarlierRefusal && a.IsLatest {
				counted = append(counted, a.AttemptID)
			}
		case ClassOf(a.Outcome) == ClassSystem, a.Outcome == OutcomeDNCSkipped, a.Outcome == OutcomeInvalidNumber:
		default:
			break scan
		}
	}
	if len(counted) < n {
		return false, nil
	}
	return true, counted
}
