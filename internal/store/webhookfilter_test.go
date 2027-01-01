// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// The filter decides which finished calls a customer is told about, so getting
// it wrong is not a visible failure: the deliveries simply never happen and the
// first anyone knows is a customer reconciling a month and finding a gap.
func TestAFilterAsksForWhatItNamesAndNothingMore(t *testing.T) {
	t.Parallel()
	support := uuid.Must(uuid.NewV7())
	sales := uuid.Must(uuid.NewV7())

	internal := CDR{CallID: uuid.Must(uuid.NewV7()), CallType: "INTERNAL", Status: "ANSWERED"}
	answered := CDR{
		CallID: uuid.Must(uuid.NewV7()), CallType: "OUTBOUND", DID: "95001",
		Status: "ANSWERED", QueueID: &support, IsContained: false,
	}

	spring := uuid.Must(uuid.NewV7())
	leads := func(l ...campaign.LeadIntent) WebhookFilter { return WebhookFilter{LeadIntent: l} }
	withLead := func(l campaign.LeadIntent) CDR { return CDR{CallType: "OUTBOUND", CampaignID: &spring, LeadIntent: l} }

	for _, tc := range []struct {
		name   string
		filter WebhookFilter
		cdr    CDR
		want   bool
	}{
		{"the empty filter is every call", WebhookFilter{}, answered, true},
		{"a matching call type", WebhookFilter{CallType: []string{"OUTBOUND"}}, answered, true},
		{"a call type it did not ask for", WebhookFilter{CallType: []string{"INBOUND"}}, answered, false},
		{"one of several call types", WebhookFilter{CallType: []string{"INBOUND", "OUTBOUND"}}, answered, true},
		{"a matching number", WebhookFilter{DID: []string{"95001"}}, answered, true},
		{"another number", WebhookFilter{DID: []string{"95002"}}, answered, false},
		{"a matching status", WebhookFilter{Status: []string{"ANSWERED"}}, answered, true},
		{"a status it did not ask for", WebhookFilter{Status: []string{"NO_ANSWER"}}, answered, false},
		{"a matching queue", WebhookFilter{QueueID: []uuid.UUID{support}}, answered, true},
		{"another queue", WebhookFilter{QueueID: []uuid.UUID{sales}}, answered, false},
		{"isContained false, and it is", WebhookFilter{IsContained: []bool{false}}, answered, true},
		{"isContained true, and it is not", WebhookFilter{IsContained: []bool{true}}, answered, false},

		// Keys are ANDed: a subscription that names two things wants calls
		// that are both, not calls that are either.
		{"both keys match", WebhookFilter{
			CallType: []string{"OUTBOUND"}, Status: []string{"ANSWERED"}}, answered, true},
		{"one key matches and the other does not", WebhookFilter{
			CallType: []string{"OUTBOUND"}, Status: []string{"NO_ANSWER"}}, answered, false},

		// QueueID is a pointer and an internal call leaves it nil: it matches
		// no queue filter, without panicking, and every filter silent on queues.
		{"a call never queued, a queue filter", WebhookFilter{QueueID: []uuid.UUID{sales}}, internal, false},
		{"a call never queued, no queue filter", WebhookFilter{CallType: []string{"INTERNAL"}}, internal, true},

		// A lead is matched as the call holds it, and a call with none (an
		// ordinary call, or a campaign's that recorded none) matches no lead.
		{"HIGH asked for and held", leads(campaign.LeadHigh), withLead(campaign.LeadHigh), true},
		{"MEDIUM asked for and held", leads(campaign.LeadMedium), withLead(campaign.LeadMedium), true},
		{"LOW asked for and held", leads(campaign.LeadLow), withLead(campaign.LeadLow), true},
		{"NONE asked for and held", leads(campaign.LeadNone), withLead(campaign.LeadNone), true},
		{"DO_NOT_CALL asked for and held", leads(campaign.LeadDoNotCall), withLead(campaign.LeadDoNotCall), true},
		{"HIGH asked for, MEDIUM held", leads(campaign.LeadHigh), withLead(campaign.LeadMedium), false},
		{"one of two leads", leads(campaign.LeadHigh, campaign.LeadMedium), withLead(campaign.LeadMedium), true},
		{"neither of two leads", leads(campaign.LeadHigh, campaign.LeadMedium), withLead(campaign.LeadLow), false},
		{"no lead held, NONE asked for", leads(campaign.LeadNone), withLead(""), false},
		{"an inbound call", leads(campaign.LeadHigh), CDR{CallType: "INBOUND"}, false},
		{"an empty list of leads does not constrain", WebhookFilter{LeadIntent: []campaign.LeadIntent{}}, withLead(""), true},
		{"the lead and its campaign", WebhookFilter{CampaignID: []uuid.UUID{spring},
			LeadIntent: []campaign.LeadIntent{campaign.LeadHigh}}, withLead(campaign.LeadHigh), true},
		{"the lead of another campaign", WebhookFilter{CampaignID: []uuid.UUID{sales},
			LeadIntent: []campaign.LeadIntent{campaign.LeadHigh}}, withLead(campaign.LeadHigh), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.filter.Matches(tc.cdr); got != tc.want {
				t.Errorf("Matches = %v, want %v", got, tc.want)
			}
		})
	}
}
