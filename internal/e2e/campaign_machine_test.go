// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

// c13Fixture is C13 as a run that went right (issue #664): a voicemail
// answers twice, each call marked VOICEMAIL and recording a NONE lead; the
// policy redials a machine, so the contact is ACTIVE after the first attempt
// and ends DONE on the last allowed one.
func c13Fixture() *steppedFixture {
	r := Regions[0]
	cs := caseByID(AllCases, "C13")
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	ptr := func(ms int) *time.Time { t := at(ms); return &t }
	did := "95000001"
	rv := RegionView{Region: r, DID: api.DID{Number: did}}
	machine := api.CampaignOutcome(outcomeMachineAnswered)
	normal := "NORMAL_CLEARING"
	none := api.CampaignLeadIntent("NONE")
	notes := cs.LeadNotes
	key := r.DialKey(cs, phonenum.FormE164)
	from := map[string]string{"from": "<sip:" + did + "@10.0.0.11>"}

	var attempts []api.CampaignAttempt
	var dialogs []calleesim.DialogRecord
	cdrs := map[string][]api.CDR{}
	for _, start := range []int{100, 70300} {
		a := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
			Outcome: &machine, HangupCause: &normal, StartedAt: at(start), FinishedAt: ptr(start + 10000),
			LeadIntent: &none, LeadNotes: &notes}
		attempts = append(attempts, a)
		userData := map[string]interface{}{ScriptSlot: cs.Script, userDataMachineKind: machineKindVoicemail}
		cdrs[a.CallID.String()] = []api.CDR{{CallID: a.CallID, HangupCause: &normal, ToNumber: key, DID: &did, CallType: "OUTBOUND",
			EndedAt: at(start + 10000), AnsweredAt: ptr(start + 2050), Legs: []api.Leg{{Kind: "BOT"}}, UserData: &userData}}
		ackAt := at(start + 2100)
		d := calleesim.DialogRecord{Number: key, InviteAt: at(start + 50), InviteHeaders: from,
			Provisionals: []calleesim.ProvisionalRecord{{Status: 180}}, Final: &calleesim.FinalRecord{Status: 200, SentAt: at(start + 2050)},
			AckAt: &ackAt, End: &calleesim.EndRecord{Method: calleesim.EndedWithBye, By: calleesim.EndedByCaller, At: at(start + 9950)},
			Downlink: calleesim.Downlink{Energy: []calleesim.EnergyBucket{{PeakRMS: 3000}}}}
		onBothClocks(&d)
		dialogs = append(dialogs, d)
	}
	af := api.CampaignContact{Number: r.Number(cs), Status: "ACTIVE", Attempts: 1, NextAttemptAt: ptr(10100 + RetryIntervalSec*1000),
		LastOutcome: &machine, LeadIntent: &none}
	final := api.CampaignContact{Number: r.Number(cs), Status: "DONE", Attempts: 2, LastOutcome: &machine, LeadIntent: &none}
	cv := ContactView{Case: cs, Number: r.Number(cs), Attempts: attempts, AfterFirst: &af, Contact: &final}
	return &steppedFixture{rv: rv, cv: cv, key: key, dialogs: dialogs, cdrs: cdrs, observedAt: at(140000)}
}

func (f *steppedFixture) cdrOf(i int) *api.CDR {
	return &f.cdrs[f.cv.Attempts[i].CallID.String()][0]
}

// A machine the policy redials is dialled again at the interval, its every
// call carries the bot's mark, and only then does it pass; each way the
// platform could get it wrong fails it.
func TestAMachineThePolicyRedialsIsAssessedAsRedialled(t *testing.T) {
	if res := c13Fixture().assess(); !res.Passed {
		t.Fatalf("a right C13 failed: %v", res.Failures)
	}
	for name, tc := range map[string]struct {
		change func(f *steppedFixture)
		want   string
	}{
		"not redialled": {func(f *steppedFixture) {
			f.cv.AfterFirst.Status, f.cv.AfterFirst.NextAttemptAt = "DONE", nil
		}, "after the first attempt: the contact is ACTIVE"},
		"not marked": {func(f *steppedFixture) {
			f.cdrOf(1).UserData = &map[string]interface{}{ScriptSlot: "C13_MACHINE_VOICEMAIL"}
		}, "attempt 2: the CDR carries the bot's machine mark"},
		"marked as another kind": {func(f *steppedFixture) {
			(*f.cdrOf(0).UserData)[userDataMachineKind] = machineKindCallAssistant
		}, "attempt 1: the CDR carries the bot's machine mark"},
		"classified ANSWERED": {func(f *steppedFixture) {
			answered := api.CampaignOutcome("ANSWERED")
			f.cv.Attempts[0].Outcome = &answered
		}, "attempt 1: the outcome is MACHINE_ANSWERED"},
		"no lead on the redial": {func(f *steppedFixture) {
			f.cv.Attempts[1].LeadIntent = nil
		}, `attempt 2: the answered attempt recorded lead intent "NONE"`},
		"dialled a third time": {func(f *steppedFixture) {
			third := f.dialogs[1]
			third.InviteAt = third.InviteAt.Add(70 * time.Second)
			f.dialogs = append(f.dialogs, third)
		}, "no INVITE reached"},
		"redialled early": {func(f *steppedFixture) {
			f.dialogs[1].InviteAt = f.dialogs[0].InviteAt.Add(30 * time.Second)
			onBothClocks(&f.dialogs[1])
		}, "the two INVITEs are at least the 60 s retry interval apart"},
	} {
		t.Run(name, func(t *testing.T) {
			f := c13Fixture()
			tc.change(f)
			res := f.assess()
			if res.Passed {
				t.Fatal("passed")
			}
			if !slices.ContainsFunc(res.Failures, func(s string) bool { return strings.Contains(s, tc.want) }) {
				t.Fatalf("no failure names %q: %v", tc.want, res.Failures)
			}
		})
	}
}

// An answered call that is not a machine's carries no mark: a mark on C04's
// answered call fails it, so a run in which the bot marked a person would
// show.
func TestAnAnsweredCallWithAMarkItsCaseDoesNotExpectFails(t *testing.T) {
	f := c04Fixture(0)
	if res := f.assess(); !res.Passed {
		t.Fatalf("a right C04 failed: %v", res.Failures)
	}
	f.cdrOf(1).UserData = &map[string]interface{}{userDataMachineKind: machineKindVoicemail}
	res := f.assess()
	if res.Passed || !slices.ContainsFunc(res.Failures, func(s string) bool { return strings.Contains(s, "attempt 2: the CDR carries no machine mark") }) {
		t.Fatalf("a mark on a person's call passed: %v", res.Failures)
	}
}

// The run-wide invariant lets a machine the policy redials be answered twice,
// and still refuses an INVITE after its last answer, and a second answer of
// any other case.
func TestNoInviteAfterAnswerAllowsAMachinesRedial(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		v := fakeRun(t, form)
		c13 := caseByID(AllCases, "C13")
		r := v.Regions[0].Region
		k13 := r.DialKey(c13, form)
		answered := func(at time.Duration) calleesim.DialogRecord {
			return calleesim.DialogRecord{Number: k13, InviteAt: v.Dialogs[0].InviteAt.Add(at),
				Provisionals: []calleesim.ProvisionalRecord{{Status: 180}}, Final: &calleesim.FinalRecord{Status: 200}}
		}
		v.Cases = append(v.Cases, c13)
		v.Regions[0].Contacts = append(v.Regions[0].Contacts, ContactView{Case: c13, Number: r.Number(c13)})
		v.Dialogs = append(v.Dialogs, answered(0), answered(70*time.Second))
		if c := run(CheckNoInviteAfterAnswer, v); c.Failed() {
			t.Fatalf("a machine's redial failed: %v", c.failures)
		}

		after := *v
		after.Dialogs = append(slices.Clone(v.Dialogs), answered(140*time.Second))
		after.Dialogs[len(after.Dialogs)-1].Final = &calleesim.FinalRecord{Status: 486}
		if c := run(CheckNoInviteAfterAnswer, &after); !c.Failed() {
			t.Error("an INVITE after a machine's last answer passed")
		}

		v = fakeRun(t, form)
		again := v.Dialogs[3]
		again.InviteAt = again.InviteAt.Add(time.Minute)
		v.Dialogs = append(v.Dialogs, again)
		if c := run(CheckNoInviteAfterAnswer, v); !c.Failed() {
			t.Error("C04 answered twice passed")
		}
	})
}
