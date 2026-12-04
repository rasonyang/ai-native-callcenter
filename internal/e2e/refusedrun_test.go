// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

func TestRefusedRunScenarioCoversTheCase(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		if err := CheckScenarioCoversCases(loadScenarioFor(t, form), []Region{RefusedRunRegion}, RefusedRunCases, form); err != nil {
			t.Fatal(err)
		}
	})
	if len(RefusedRunCases) <= RefusedRunBreaker {
		t.Fatalf("the list has %d contacts, want more than the breaker's %d so some are never dialled", len(RefusedRunCases), RefusedRunBreaker)
	}
	for i, cs := range RefusedRunCases {
		want := 1
		if i < RefusedRunBreaker {
			want = 2
		}
		if len(cs.Steps) != want {
			t.Errorf("%s plays %d behaviours, want %d", cs.ID, len(cs.Steps), want)
		}
	}
}

// refusedRunFixture is a run that passes every check; each case below breaks
// one thing.
func refusedRunFixture() refusedRunObservation {
	campID := uuid.New()
	o := refusedRunObservation{Breaker: RefusedRunBreaker}
	reg := RefusedRunRegion
	for _, cs := range RefusedRunCases {
		o.Numbers = append(o.Numbers, reg.Number(cs))
		o.Keys = append(o.Keys, reg.DialKey(cs, phonenum.FormE164))
	}
	o.Campaign = api.Campaign{ID: campID}
	reason := api.CampaignPauseReasonCARRIERREFUSEDNUMBERS
	o.CampaignAtPause = api.Campaign{ID: campID, Status: api.CampaignStatusPAUSED, PauseReason: &reason}
	o.CampaignAfter = o.CampaignAtPause
	o.CampaignAtEnd = api.Campaign{ID: campID, Status: api.CampaignStatusCOMPLETED}

	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	inv, ans := api.CampaignOutcome("INVALID_NUMBER"), api.CampaignOutcome("ANSWERED")
	cause := "UNALLOCATED_NUMBER"
	next := t0.Add(time.Minute)
	for i, num := range o.Numbers {
		if i < RefusedRunBreaker {
			o.AttemptsAtPause = append(o.AttemptsAtPause, api.CampaignAttempt{
				Number: num, State: attemptFinished, Outcome: &inv, HangupCause: &cause, StartedAt: t0.Add(time.Duration(i) * time.Second)})
			o.ContactsAtPause = append(o.ContactsAtPause, api.CampaignContact{
				Number: num, Status: api.CampaignContactStatusACTIVE, LastOutcome: &inv, NextAttemptAt: &next})
			o.AttemptsAtEnd = append(o.AttemptsAtEnd, o.AttemptsAtPause[i])
			o.Dialogs = append(o.Dialogs, calleesim.DialogRecord{Number: o.Keys[i]})
		} else {
			o.ContactsAtPause = append(o.ContactsAtPause, api.CampaignContact{Number: num, Status: api.CampaignContactStatusACTIVE})
		}
		o.AttemptsAtEnd = append(o.AttemptsAtEnd, api.CampaignAttempt{
			Number: num, State: attemptFinished, Outcome: &ans, StartedAt: t0.Add(time.Hour + time.Duration(i)*time.Second)})
		o.ContactsAtEnd = append(o.ContactsAtEnd, api.CampaignContact{
			Number: num, Status: api.CampaignContactStatusDONE, Attempts: 1, LastOutcome: &ans})
		o.Dialogs = append(o.Dialogs, calleesim.DialogRecord{Number: o.Keys[i]})
		o.CDRs = append(o.CDRs, api.CDR{CampaignID: &campID})
	}
	for range RefusedRunBreaker {
		o.CDRs = append(o.CDRs, api.CDR{CampaignID: &campID})
	}
	o.DialogsAtPause, o.DialogsAfterQuiet = RefusedRunBreaker, RefusedRunBreaker
	return o
}

func TestAssessRefusedRunPassesTheExpectedRun(t *testing.T) {
	if got := assessRefusedRun(refusedRunFixture()); len(got.Failures) != 0 {
		t.Fatalf("the expected run fails: %v", got.Failures)
	}
}

func TestAssessRefusedRunRefusesEachDeviation(t *testing.T) {
	trunk := api.CampaignPauseReasonTRUNKFAILURE
	for name, tc := range map[string]struct {
		edit func(*refusedRunObservation)
		want string
	}{
		"another pause reason": {func(o *refusedRunObservation) { o.CampaignAtPause.PauseReason = &trunk }, "paused as CARRIER_REFUSED_NUMBERS"},
		"never paused":         {func(o *refusedRunObservation) { o.CampaignAtPause.Status = api.CampaignStatusRUNNING }, "paused as CARRIER_REFUSED_NUMBERS"},
		"an extra attempt before the pause": {func(o *refusedRunObservation) {
			o.AttemptsAtPause = append(o.AttemptsAtPause, o.AttemptsAtPause[0])
		}, "attempts were made before the pause"},
		"an extra INVITE after the pause": {func(o *refusedRunObservation) { o.DialogsAfterQuiet++ }, "a paused campaign dials nothing"},
		"a refused contact left INVALID_NUMBER": {func(o *refusedRunObservation) {
			o.ContactsAtPause[0].Status = api.CampaignContactStatusINVALIDNUMBER
		}, "ACTIVE again"},
		"a refused contact that spent budget": {func(o *refusedRunObservation) { o.ContactsAtPause[1].Attempts = 1 }, "ACTIVE again"},
		"a contact never dialled that was touched": {func(o *refusedRunObservation) {
			o.ContactsAtPause[RefusedRunBreaker].Attempts = 1
		}, "never dialled"},
		"a refused contact not dialled again":            {func(o *refusedRunObservation) { o.AttemptsAtEnd = o.AttemptsAtEnd[1:] }, "dialled again"},
		"the callee saw one INVITE for a refused number": {func(o *refusedRunObservation) { o.Dialogs = o.Dialogs[1:] }, "INVITEs for"},
		"an unexpected dialog":                           {func(o *refusedRunObservation) { o.UnexpectedDialogs = 1 }, "unexpected dialog"},
		"the resumed campaign paused again":              {func(o *refusedRunObservation) { o.CampaignAtEnd.Status = api.CampaignStatusPAUSED }, "COMPLETED"},
		"a contact not done": {func(o *refusedRunObservation) {
			o.ContactsAtEnd[2].Status = api.CampaignContactStatusINVALIDNUMBER
		}, "ended DONE"},
	} {
		t.Run(name, func(t *testing.T) {
			o := refusedRunFixture()
			tc.edit(&o)
			got := assessRefusedRun(o)
			if len(got.Failures) == 0 {
				t.Fatal("the deviation passed every check")
			}
			if !strings.Contains(strings.Join(got.Failures, "\n"), tc.want) {
				t.Errorf("failures %v do not mention %q", got.Failures, tc.want)
			}
		})
	}
}
