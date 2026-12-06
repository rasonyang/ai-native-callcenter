// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// The verdict vocabulary the store writes and the contract's
// CampaignLeadVerdict enum stay in step, both ways.
func TestEveryLeadVerdictIsOneTheContractNames(t *testing.T) {
	t.Parallel()
	known := map[string]bool{}
	for _, v := range campaign.AllLeadVerdicts() {
		known[string(v)] = true
		if !api.CampaignLeadVerdict(v).Valid() {
			t.Errorf("the store can record %s, which the contract's CampaignLeadVerdict does not name", v)
		}
	}
	for _, promised := range []api.CampaignLeadVerdict{
		api.CampaignLeadVerdictPENDING, api.CampaignLeadVerdictCONFIRMED, api.CampaignLeadVerdictUNDECIDED,
		api.CampaignLeadVerdictREFUSED, api.CampaignLeadVerdictMACHINE, api.CampaignLeadVerdictNOEVIDENCE,
		api.CampaignLeadVerdictNOTJUDGED,
	} {
		if !known[string(promised)] {
			t.Errorf("the contract names %s but nothing can record it", promised)
		}
	}
}

// The cause vocabulary the store writes and the contract's
// CampaignLeadVerdictCause enum stay in step, both ways.
func TestEveryLeadVerdictCauseIsOneTheContractNames(t *testing.T) {
	t.Parallel()
	known := map[string]bool{}
	for _, c := range campaign.AllLeadVerdictCauses() {
		known[string(c)] = true
		if !api.CampaignLeadVerdictCause(c).Valid() {
			t.Errorf("the store can record %s, which the contract's CampaignLeadVerdictCause does not name", c)
		}
	}
	for _, promised := range []api.CampaignLeadVerdictCause{
		api.CampaignLeadVerdictCauseRATELIMITED, api.CampaignLeadVerdictCauseTIMEDOUT,
		api.CampaignLeadVerdictCauseMODELERROR, api.CampaignLeadVerdictCauseDEADLINEPASSED,
	} {
		if !known[string(promised)] {
			t.Errorf("the contract names %s but nothing can record it", promised)
		}
	}
}

// An attempt's judgement reaches the API as the contract says: the three
// fields only on a judged attempt, the reason only when there is one.
func TestAnAttemptCarriesItsVerdictOnlyWhenJudged(t *testing.T) {
	t.Parallel()
	base := campaign.Attempt{ID: uuid.Must(uuid.NewV7()), State: campaign.AttemptFinished,
		Outcome: campaign.OutcomeAnswered, LeadIntent: campaign.LeadHigh}
	if out := campaignAttemptOut(base); out.LeadVerdict != nil || out.DeclaredLeadIntent != nil || out.LeadVerdictReason != nil {
		t.Errorf("an unjudged attempt carries %v %v %v", out.LeadVerdict, out.DeclaredLeadIntent, out.LeadVerdictReason)
	}
	judged := base
	judged.LeadIntent, judged.DeclaredLeadIntent = campaign.LeadMedium, campaign.LeadHigh
	judged.LeadVerdict, judged.LeadVerdictReason = campaign.VerdictUndecided, "The callee asked a question and did not decide."
	out := campaignAttemptOut(judged)
	if out.LeadIntent == nil || *out.LeadIntent != api.CampaignLeadIntentMEDIUM ||
		out.DeclaredLeadIntent == nil || *out.DeclaredLeadIntent != api.CampaignLeadIntentHIGH ||
		out.LeadVerdict == nil || *out.LeadVerdict != api.CampaignLeadVerdictUNDECIDED ||
		out.LeadVerdictReason == nil || *out.LeadVerdictReason != judged.LeadVerdictReason {
		t.Errorf("judged attempt = %+v", out)
	}
	// A call that declared none and was confirmed: the judge's MEDIUM lead,
	// told from a flow's by the declared NONE.
	created := base
	created.LeadIntent, created.DeclaredLeadIntent, created.LeadVerdict = campaign.LeadMedium, campaign.LeadNone, campaign.VerdictConfirmed
	if out := campaignAttemptOut(created); out.LeadIntent == nil || *out.LeadIntent != api.CampaignLeadIntentMEDIUM ||
		out.DeclaredLeadIntent == nil || *out.DeclaredLeadIntent != api.CampaignLeadIntentNONE || out.LeadVerdictCause != nil {
		t.Errorf("created lead = %+v", out)
	}
	// A call that declared none and was not judged holds no lead and says why.
	notJudged := base
	notJudged.LeadIntent, notJudged.DeclaredLeadIntent = "", campaign.LeadNone
	notJudged.LeadVerdict, notJudged.LeadVerdictCause = campaign.VerdictNotJudged, campaign.CauseTimedOut
	if out := campaignAttemptOut(notJudged); out.LeadIntent != nil || out.LeadVerdictCause == nil ||
		*out.LeadVerdictCause != api.CampaignLeadVerdictCauseTIMEDOUT {
		t.Errorf("not judged = %+v", out)
	}
	pending := base
	pending.DeclaredLeadIntent, pending.LeadVerdict = campaign.LeadHigh, campaign.VerdictPending
	if out := campaignAttemptOut(pending); out.LeadVerdict == nil || *out.LeadVerdict != api.CampaignLeadVerdictPENDING ||
		out.LeadVerdictReason != nil {
		t.Errorf("pending attempt = %+v", out)
	}
}

// The outcome vocabulary the store writes and the contract's CampaignOutcome
// enum stay in step, in the same order (the outcome summary lists them in the
// enum's order), and every outcome the default policy retries is one the
// contract lets a policy name.
func TestEveryOutcomeIsOneTheContractNamesInItsOrder(t *testing.T) {
	t.Parallel()
	contract := []api.CampaignOutcome{
		api.CampaignOutcomeANSWERED, api.CampaignOutcomeBOTFAILED, api.CampaignOutcomeOVERFLOW,
		api.CampaignOutcomeNOANSWER, api.CampaignOutcomeBUSY, api.CampaignOutcomeREJECTED,
		api.CampaignOutcomeUNKNOWN, api.CampaignOutcomeTRANSIENT, api.CampaignOutcomeLINEREJECTED,
		api.CampaignOutcomeORIGINATEFAILED, api.CampaignOutcomeINVALIDNUMBER, api.CampaignOutcomeDNCSKIPPED,
		api.CampaignOutcomeMACHINEANSWERED,
	}
	all := campaign.AllOutcomes()
	if len(all) != len(contract) {
		t.Fatalf("the store has %d outcomes and the contract %d", len(all), len(contract))
	}
	for i, o := range all {
		if api.CampaignOutcome(o) != contract[i] || !contract[i].Valid() {
			t.Errorf("outcome %d is %s here and %s in the contract", i, o, contract[i])
		}
	}
	// The order is the contract's own, read from it, not only from the code
	// generated from it. A new outcome is appended: the twelve of the release
	// before MACHINE_ANSWERED keep their positions, so a consumer that reads
	// the outcome summary by position reads the same rows as before (#664).
	var spec struct {
		Components struct {
			Schemas struct {
				CampaignOutcome struct {
					Enum []string `json:"enum"`
				} `json:"CampaignOutcome"`
				CampaignRetryOutcome struct {
					Enum []string `json:"enum"`
				} `json:"CampaignRetryOutcome"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	declared := spec.Components.Schemas.CampaignOutcome.Enum
	for i, o := range all {
		if i >= len(declared) || declared[i] != string(o) {
			t.Errorf("outcome %d is %s here and the contract declares %v", i, o, declared)
			break
		}
	}
	before := []string{
		"ANSWERED", "BOT_FAILED", "OVERFLOW", "NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN",
		"TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED", "INVALID_NUMBER", "DNC_SKIPPED",
	}
	if len(declared) != len(before)+1 || !slices.Equal(declared[:len(before)], before) ||
		declared[len(before)] != string(campaign.OutcomeMachineAnswered) {
		t.Errorf("CampaignOutcome is %v, want the twelve earlier outcomes in their places and MACHINE_ANSWERED last", declared)
	}
	if retry := spec.Components.Schemas.CampaignRetryOutcome.Enum; len(retry) == 0 ||
		retry[len(retry)-1] != string(campaign.OutcomeMachineAnswered) {
		t.Errorf("CampaignRetryOutcome is %v, want MACHINE_ANSWERED last", retry)
	}
	for _, o := range campaign.DefaultRetryPolicy().RetryOutcomes {
		if !api.CampaignRetryOutcome(o).Valid() {
			t.Errorf("the default policy retries %s, which CampaignRetryOutcome does not name", o)
		}
	}
	if !api.CampaignRetryOutcomeLINEREJECTED.Valid() {
		t.Error("CampaignRetryOutcome does not name LINE_REJECTED")
	}
	// A campaign may ask for a machine's redial, and name its interval; the
	// default policy does not ask for it.
	if !api.CampaignRetryOutcomeMACHINEANSWERED.Valid() {
		t.Error("CampaignRetryOutcome does not name MACHINE_ANSWERED")
	}
	if slices.Contains(campaign.DefaultRetryPolicy().RetryOutcomes, campaign.OutcomeMachineAnswered) {
		t.Error("the default policy redials a machine")
	}
	for o := range campaign.DefaultRetryPolicy().IntervalSec {
		if !api.CampaignRetryOutcome(o).Valid() {
			t.Errorf("the default policy has an interval for %s, which CampaignRetryOutcome does not name", o)
		}
	}
}

// An attempt carries the far end's SIP status only when the switch reported
// one.
func TestAnAttemptCarriesItsSIPStatusOnlyWhenThereIsOne(t *testing.T) {
	t.Parallel()
	refused := campaign.Attempt{ID: uuid.Must(uuid.NewV7()), State: campaign.AttemptFinished,
		Outcome: campaign.OutcomeLineRejected, HangupCause: "CALL_REJECTED", SIPStatus: 402}
	out := campaignAttemptOut(refused)
	if out.Outcome == nil || *out.Outcome != api.CampaignOutcomeLINEREJECTED || out.SIPStatus == nil || *out.SIPStatus != 402 {
		t.Errorf("a line refusal = %+v", out)
	}
	none := refused
	none.Outcome, none.SIPStatus = campaign.OutcomeRejected, 0
	if out := campaignAttemptOut(none); out.SIPStatus != nil {
		t.Errorf("an attempt with no status carries %d", *out.SIPStatus)
	}
}
