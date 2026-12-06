// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

// refusal is a carrier refusal of a fresh contact; the helpers below build the
// other kinds of finished attempt.
func refusal() RecentAttempt {
	return RecentAttempt{AttemptID: uuid.Must(uuid.NewV7()), ContactID: uuid.Must(uuid.NewV7()), IsLatest: true, Outcome: OutcomeInvalidNumber, HangupCause: "UNALLOCATED_NUMBER"}
}

func other(o Outcome) RecentAttempt {
	return RecentAttempt{AttemptID: uuid.Must(uuid.NewV7()), ContactID: uuid.Must(uuid.NewV7()), IsLatest: true, Outcome: o, HangupCause: "NORMAL_CLEARING"}
}

// platformInvalid is the number the platform refused to dial itself
// (outbound.ErrBadNumber): INVALID_NUMBER with its own cause.
func platformInvalid() RecentAttempt {
	return RecentAttempt{AttemptID: uuid.Must(uuid.NewV7()), ContactID: uuid.Must(uuid.NewV7()), IsLatest: true, Outcome: OutcomeInvalidNumber, HangupCause: "INVALID_NUMBER"}
}

// again is a refusal of a contact the breaker had put back.
func again() RecentAttempt {
	a := refusal()
	a.HadEarlierRefusal = true
	return a
}

// superseded is a first refusal of a contact the breaker put back and that was
// dialled again since: it is no longer the contact's latest attempt.
func superseded() RecentAttempt {
	a := refusal()
	a.IsLatest = false
	return a
}

func many(f func() RecentAttempt, n int) []RecentAttempt {
	out := make([]RecentAttempt, n)
	for i := range out {
		out[i] = f()
	}
	return out
}

func TestTheCarrierRefusalBreaker(t *testing.T) {
	const n = 5
	run := many(refusal, n)
	tests := []struct {
		name   string
		recent []RecentAttempt // newest first
		want   bool
	}{
		{"no history", nil, false},
		{"fewer than n", many(refusal, n-1), false},
		{"n in a row", run, true},
		{"n-1 then a no answer", slices.Concat(many(refusal, n-1), []RecentAttempt{other(OutcomeNoAnswer)}, many(refusal, 3)), false},
		{"n-1 then an answered call", slices.Concat(many(refusal, n-1), []RecentAttempt{other(OutcomeAnswered)}, many(refusal, 3)), false},
		{"scattered among no answers", slices.Concat(
			[]RecentAttempt{refusal(), other(OutcomeNoAnswer), refusal(), other(OutcomeNoAnswer), refusal(), other(OutcomeNoAnswer),
				refusal(), other(OutcomeNoAnswer), refusal(), other(OutcomeNoAnswer)}), false},
		{"older refusals do not count past a break", slices.Concat(many(refusal, 2), []RecentAttempt{other(OutcomeBusy)}, many(refusal, n)), false},
		{"the platform's own invalid number is not counted", many(platformInvalid, n), false},
		{"the platform's own invalid number is skipped", slices.Concat(many(refusal, 2), many(platformInvalid, 4), many(refusal, n-2)), true},
		{"system outcomes are skipped", slices.Concat(
			[]RecentAttempt{refusal(), other(OutcomeTransient), refusal(), other(OutcomeLineRejected), refusal(),
				other(OutcomeOriginateFailed), refusal(), other(OutcomeTransient), refusal()}), true},
		{"do not call skips are skipped", slices.Concat(many(refusal, 2), []RecentAttempt{other(OutcomeDNCSkipped)}, many(refusal, n-2)), true},
		{"a second refusal of a contact is skipped", slices.Concat(many(again, 10), many(refusal, n)), true},
		{"a second refusal is not counted", slices.Concat(many(again, 2), many(refusal, n-1)), false},
		{"a superseded first refusal is skipped", slices.Concat(many(superseded, 10), many(refusal, n)), true},
		{"a superseded first refusal is not counted", slices.Concat(many(again, 3), many(superseded, 10), many(refusal, n-1)), false},
		{"a superseded refusal does not break the run", slices.Concat(many(refusal, 2), many(superseded, 3), many(refusal, n-2)), true},
		{"more than n", many(refusal, n+3), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, attempts := CarrierRefusalBreakerTrips(tt.recent, n)
			if got != tt.want {
				t.Fatalf("trips = %v, want %v", got, tt.want)
			}
			if !got {
				if len(attempts) != 0 {
					t.Errorf("returned %d attempts without a trip", len(attempts))
				}
				return
			}
			// The attempts returned are exactly the counted ones, in order.
			var want []uuid.UUID
			for _, a := range tt.recent {
				if IsCarrierRefusal(a.Outcome, a.HangupCause) && !a.HadEarlierRefusal && a.IsLatest {
					want = append(want, a.AttemptID)
				}
			}
			if !slices.Equal(attempts, want) {
				t.Errorf("attempts = %v, want the counted refusals %v", attempts, want)
			}
		})
	}
}

// Every outcome but the skipped ones breaks the run, however long the
// refusals before it are.
func TestEveryOtherOutcomeBreaksTheRefusalRun(t *testing.T) {
	skipped := map[Outcome]bool{
		OutcomeTransient: true, OutcomeLineRejected: true, OutcomeOriginateFailed: true,
		OutcomeDNCSkipped: true, OutcomeInvalidNumber: true,
	}
	for _, o := range []Outcome{
		OutcomeNoAnswer, OutcomeBusy, OutcomeRejected, OutcomeUnknown, OutcomeAnswered,
		OutcomeMachineAnswered, OutcomeBotFailed, OutcomeOverflow,
	} {
		if skipped[o] {
			t.Fatalf("%s is both breaking and skipped in the test", o)
		}
		recent := slices.Concat(many(refusal, 4), []RecentAttempt{other(o)}, many(refusal, 10))
		if trips, _ := CarrierRefusalBreakerTrips(recent, 5); trips {
			t.Errorf("a %s did not break the run", o)
		}
	}
	// And the test names every outcome there is.
	for _, o := range []Outcome{
		OutcomeAnswered, OutcomeBotFailed, OutcomeOverflow, OutcomeNoAnswer, OutcomeBusy, OutcomeRejected,
		OutcomeUnknown, OutcomeMachineAnswered, OutcomeTransient, OutcomeLineRejected, OutcomeOriginateFailed,
		OutcomeInvalidNumber, OutcomeDNCSkipped,
	} {
		if !o.IsValid() {
			t.Errorf("%s is not an outcome", o)
		}
	}
}

// The predicate is the cause table's, not a second list: every cause the table
// maps to INVALID_NUMBER is a carrier refusal, with or without a SIP status
// (the predicate reads neither), and nothing else is.
func TestCarrierRefusalIsDerivedFromTheCauseTable(t *testing.T) {
	var fromTable []string
	for cause, o := range CauseTable() {
		isRefusal := IsCarrierRefusal(OutcomeInvalidNumber, cause)
		if want := o == OutcomeInvalidNumber; isRefusal != want {
			t.Errorf("cause %s: IsCarrierRefusal = %v, want %v", cause, isRefusal, want)
		}
		if o == OutcomeInvalidNumber {
			fromTable = append(fromTable, cause)
		}
		// A refusal is an INVALID_NUMBER outcome; the cause alone is not enough.
		if IsCarrierRefusal(OutcomeNoAnswer, cause) {
			t.Errorf("cause %s counts under a NO_ANSWER outcome", cause)
		}
	}
	slices.Sort(fromTable)
	if got := CarrierRefusalCauses(); !slices.Equal(got, fromTable) {
		t.Errorf("CarrierRefusalCauses = %v, want %v", got, fromTable)
	}
	for _, cause := range []string{"UNALLOCATED_NUMBER", "INVALID_NUMBER_FORMAT", "NUMBER_CHANGED"} {
		if !IsCarrierRefusal(OutcomeInvalidNumber, cause) {
			t.Errorf("%s is not a carrier refusal", cause)
		}
	}
	for _, cause := range []string{"INVALID_NUMBER", "", "NO_ROUTE_DESTINATION"} {
		if IsCarrierRefusal(OutcomeInvalidNumber, cause) {
			t.Errorf("%q is a carrier refusal", cause)
		}
	}
}

// The trunk breaker is unchanged: a carrier refusal still breaks its run.
func TestACarrierRefusalStillBreaksTheTrunkBreakersRun(t *testing.T) {
	recent := slices.Concat(repeat(OutcomeTransient, 2), []Outcome{OutcomeInvalidNumber}, repeat(OutcomeTransient, 5))
	if TrunkBreakerTrips(recent, 3) {
		t.Error("an INVALID_NUMBER no longer breaks the trunk breaker's run")
	}
}
