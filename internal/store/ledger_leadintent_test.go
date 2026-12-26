// SPDX-License-Identifier: Apache-2.0

package store

// The lead-intent filter on the call ledger (ListCDRs, CountCDRs and
// ExportCDRs): the field it reads is campaign_attempts.lead_intent, the same
// effective lead CDR.LeadIntent and the CSV export's leadIntent column carry.
// A call with no lead intent matches only when the filter is absent, and a
// lead the judge withdrew after recognising a machine no longer matches the
// intent the flow declared.
//
// The fixture is a few thousand synthetic calls across three campaigns, plus
// inbound and internal calls that never carry a lead, calls whose effective
// lead differs from the declared one, and rows at both edges of the December
// window. Every filter case checks the paged listing, the count and the export
// select the same rows in the same order, alone and combined with campaignId,
// status and billSecMin.
//
// Needs a real server (AICC_TEST_DATABASE_URL).

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

type leadIntentRow struct {
	callID     uuid.UUID
	startedAt  time.Time
	campaignID *uuid.UUID
	leadIntent string // effective lead, "" when none
	declared   string
	verdict    string
	status     string
	billSec    int32
	callType   string
}

func TestTheCDRLeadIntentFilterAgreesAcrossListingCountAndExport(t *testing.T) {
	ctx := context.Background()
	st, _ := openCampaigns(t)
	didID, _ := seedDID(t, st, "95099", false)
	pool := st.Pool
	ledger := st.Ledger()

	from := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	window := CDRFilter{From: from, To: to}

	campaignIDs := []uuid.UUID{
		uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()),
	}
	for i, id := range campaignIDs {
		if _, err := pool.Exec(ctx, `
			INSERT INTO campaigns (id, name, did_id, time_zone, calling_window, max_concurrent,
			                       ring_timeout_sec, retry_policy)
			VALUES ($1, $2, $3, 'UTC', '{}', 1, 30, '{}')`,
			id, fmt.Sprintf("Lead filter %d", i+1), didID); err != nil {
			t.Fatalf("insert campaign %d: %v", i, err)
		}
	}

	// Campaign calls: a few hundred of every effective lead and none per
	// campaign, with judged calls whose effective lead differs from the one
	// the flow declared (a machine recognised after HIGH or MEDIUM, a refusal
	// after HIGH, and a MEDIUM the judge created from no declared lead).
	const perCampaign = 1000
	var campaignRows []leadIntentRow
	var contactIDs, attemptIDs, legIDs, rowCampaigns []uuid.UUID
	var numbers []string
	for ci, campaignID := range campaignIDs {
		for n := range perCampaign {
			started := from.Add(time.Duration(n)*2400*time.Second + time.Duration(ci)*7*time.Second)
			lead, declared, verdict := "", "", ""
			switch n % 23 {
			case 0:
				// no lead intent recorded
			case 1, 2, 3, 4:
				lead = string(campaign.LeadHigh)
			case 5, 6, 7, 8:
				lead = string(campaign.LeadMedium)
			case 9, 10, 11:
				lead = string(campaign.LeadLow)
			case 12, 13, 14, 15:
				lead = string(campaign.LeadNone)
			case 16, 17, 18:
				lead = string(campaign.LeadDoNotCall)
			case 19, 20:
				// A lead withdrawn after a machine was recognised.
				lead = string(campaign.LeadNone)
				if n%2 == 0 {
					declared = string(campaign.LeadHigh)
				} else {
					declared = string(campaign.LeadMedium)
				}
				verdict = "MACHINE"
			case 21:
				// The judge created a MEDIUM from a call that declared no lead.
				lead = string(campaign.LeadMedium)
				declared = string(campaign.LeadNone)
				verdict = "CONFIRMED"
			case 22:
				// A declared HIGH refused after the call: withdrawn to NONE.
				lead = string(campaign.LeadNone)
				declared = string(campaign.LeadHigh)
				verdict = "REFUSED"
			}
			status := []string{CDRStatusAnswered, CDRStatusNoAnswer, CDRStatusBusy, CDRStatusFailed}[n%4]
			var billSec int32
			if status == CDRStatusAnswered && n%5 != 0 {
				billSec = int32(10 + n%180)
			}
			campaignRows = append(campaignRows, leadIntentRow{
				callID: uuid.Must(uuid.NewV7()), startedAt: started,
				campaignID: &campaignID, leadIntent: lead, declared: declared, verdict: verdict,
				status: status, billSec: billSec, callType: "OUTBOUND",
			})
			contactIDs = append(contactIDs, uuid.Must(uuid.NewV7()))
			attemptIDs = append(attemptIDs, uuid.Must(uuid.NewV7()))
			legIDs = append(legIDs, uuid.Must(uuid.NewV7()))
			rowCampaigns = append(rowCampaigns, campaignID)
			numbers = append(numbers, fmt.Sprintf("+8613%02d%07d", ci, n))
		}
	}

	// Edge calls: one campaign call on each side of both window bounds, with
	// an actual lead so a lead filter alone would show an off-by-one.
	for _, edge := range []struct {
		at   time.Time
		lead string
		camp int
	}{
		{from.Add(-time.Microsecond), string(campaign.LeadHigh), 0},
		{from, string(campaign.LeadHigh), 0},
		{to.Add(-time.Microsecond), string(campaign.LeadMedium), 1},
		{to, string(campaign.LeadMedium), 1},
	} {
		campaignID := campaignIDs[edge.camp]
		campaignRows = append(campaignRows, leadIntentRow{
			callID: uuid.Must(uuid.NewV7()), startedAt: edge.at,
			campaignID: &campaignID, leadIntent: edge.lead, status: CDRStatusAnswered,
			billSec: 60, callType: "OUTBOUND",
		})
		contactIDs = append(contactIDs, uuid.Must(uuid.NewV7()))
		attemptIDs = append(attemptIDs, uuid.Must(uuid.NewV7()))
		legIDs = append(legIDs, uuid.Must(uuid.NewV7()))
		rowCampaigns = append(rowCampaigns, campaignID)
		numbers = append(numbers, fmt.Sprintf("+8614%08d", len(campaignRows)))
	}

	// Inbound and internal calls never carry a lead: no campaign attempt and
	// no campaign_id. Two sit on the window edges as well.
	var plainRows []leadIntentRow
	for i := range 300 {
		callType := "INBOUND"
		if i >= 200 {
			callType = "INTERNAL"
		}
		started := from.Add(time.Duration(i)*2900*time.Second + 123*time.Second)
		status := []string{CDRStatusAnswered, CDRStatusNoAnswer, CDRStatusBusy, CDRStatusFailed}[i%4]
		var billSec int32
		if status == CDRStatusAnswered && i%3 != 0 {
			billSec = int32(10 + i%180)
		}
		plainRows = append(plainRows, leadIntentRow{
			callID: uuid.Must(uuid.NewV7()), startedAt: started,
			status: status, billSec: billSec, callType: callType,
		})
	}
	for _, at := range []time.Time{from, to} {
		plainRows = append(plainRows, leadIntentRow{
			callID: uuid.Must(uuid.NewV7()), startedAt: at,
			status: CDRStatusAnswered, billSec: 60, callType: "INBOUND",
		})
	}

	allRows := append(slices.Clone(campaignRows), plainRows...)

	// Write the fixture in batches. The call's attempt carries the declared
	// intent, verdict and effective lead exactly as the production writer
	// leaves them.
	var (
		leadCols, declaredCols, verdictCols []string
		startedCols                         []time.Time
		statusCols                          []string
		billCols                            []int32
		callCols                            []uuid.UUID
	)
	for _, row := range campaignRows {
		callCols = append(callCols, row.callID)
		startedCols = append(startedCols, row.startedAt)
		statusCols = append(statusCols, row.status)
		billCols = append(billCols, row.billSec)
		leadCols = append(leadCols, row.leadIntent)
		declaredCols = append(declaredCols, row.declared)
		verdictCols = append(verdictCols, row.verdict)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw, status, attempts, last_outcome)
		SELECT x.id, x.campaign_id, x.number, x.number, 'DONE', 1, 'ANSWERED'
		FROM unnest($1::uuid[], $2::uuid[], $3::text[]) WITH ORDINALITY AS x(id, campaign_id, number, n)`,
		contactIDs, rowCampaigns, numbers); err != nil {
		t.Fatalf("insert contacts: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id,
		                               state, outcome, started_at, finished_at, talk_sec,
		                               lead_intent, declared_lead_intent, lead_verdict, lead_verdict_reason,
		                               lead_judge_deadline_at)
		SELECT x.id, x.campaign_id, x.contact_id, x.number, x.call_id, x.leg_id,
		       'FINISHED', 'ANSWERED', x.started_at, x.started_at + interval '30 seconds', 0,
		       NULLIF(x.lead, ''), NULLIF(x.declared, ''), NULLIF(x.verdict, ''),
		       CASE WHEN x.declared = '' THEN NULL ELSE 'synthetic verdict' END,
		       CASE WHEN x.declared = '' THEN NULL ELSE x.started_at + interval '30 seconds' END
		FROM unnest($1::uuid[], $2::uuid[], $3::uuid[], $4::text[], $5::uuid[], $6::uuid[],
		            $7::timestamptz[], $8::text[], $9::text[], $10::text[])
		     WITH ORDINALITY AS x(id, campaign_id, contact_id, number, call_id, leg_id,
		                          started_at, lead, declared, verdict, n)`,
		attemptIDs, rowCampaigns, contactIDs, numbers, callCols, legIDs,
		startedCols, leadCols, declaredCols, verdictCols); err != nil {
		t.Fatalf("insert attempts: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO cdrs (call_id, started_at, answered_at, ended_at, call_type, from_number, to_number, did,
		                  status, hangup_cause, ring_sec, bot_sec, queue_wait_sec, talk_sec, bill_sec, total_sec,
		                  is_contained, has_recording, user_data, tech, legs, unbacked_claims, campaign_id)
		SELECT x.call_id, x.started_at,
		       CASE WHEN x.status = 'ANSWERED' THEN x.started_at + interval '5 seconds' ELSE NULL END,
		       x.started_at + interval '30 seconds' + x.bill_sec * interval '1 second',
		       'OUTBOUND', '95099', x.to_number, '95099', x.status, 'NORMAL_CLEARING',
		       0, 0, 0, x.bill_sec, x.bill_sec, x.bill_sec + 25,
		       false, false, '{}', '{}', '[]', '{}', x.campaign_id
		FROM unnest($1::uuid[], $2::timestamptz[], $3::text[], $4::int[], $5::text[], $6::uuid[])
		     WITH ORDINALITY AS x(call_id, started_at, status, bill_sec, to_number, campaign_id, n)`,
		callCols, startedCols, statusCols, billCols, numbers, rowCampaigns); err != nil {
		t.Fatalf("insert campaign CDRs: %v", err)
	}

	var (
		plainCallCols []uuid.UUID
		plainStarted  []time.Time
		plainStatus   []string
		plainType     []string
		plainBill     []int32
		plainNumbers  []string
	)
	for i, row := range plainRows {
		plainCallCols = append(plainCallCols, row.callID)
		plainStarted = append(plainStarted, row.startedAt)
		plainStatus = append(plainStatus, row.status)
		plainType = append(plainType, row.callType)
		plainBill = append(plainBill, row.billSec)
		plainNumbers = append(plainNumbers, fmt.Sprintf("+8615%08d", i))
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO cdrs (call_id, started_at, answered_at, ended_at, call_type, from_number, to_number, did,
		                  status, hangup_cause, ring_sec, bot_sec, queue_wait_sec, talk_sec, bill_sec, total_sec,
		                  is_contained, has_recording, user_data, tech, legs, unbacked_claims)
		SELECT x.call_id, x.started_at,
		       CASE WHEN x.status = 'ANSWERED' THEN x.started_at + interval '5 seconds' ELSE NULL END,
		       x.started_at + interval '30 seconds' + x.bill_sec * interval '1 second',
		       x.call_type, '1001', x.to_number, '95001', x.status, 'NORMAL_CLEARING',
		       0, 0, 0, x.bill_sec, x.bill_sec, x.bill_sec + 25,
		       false, false, '{}', '{}', '[]', '{}'
		FROM unnest($1::uuid[], $2::timestamptz[], $3::text[], $4::text[], $5::int[], $6::text[])
		     WITH ORDINALITY AS x(call_id, started_at, status, call_type, bill_sec, to_number, n)`,
		plainCallCols, plainStarted, plainStatus, plainType, plainBill, plainNumbers); err != nil {
		t.Fatalf("insert plain CDRs: %v", err)
	}

	// Confirm the fixture really holds the cases this test is about: calls
	// with no lead and calls whose machine verdict withdrew a declared lead.
	var withdrawn, noLead int
	for _, row := range campaignRows {
		if row.verdict == "MACHINE" && row.leadIntent == string(campaign.LeadNone) {
			withdrawn++
		}
		if row.leadIntent == "" {
			noLead++
		}
	}
	if withdrawn == 0 || noLead == 0 {
		t.Fatalf("fixture lacks a withdrawn NONE (%d) or a no-lead call (%d)", withdrawn, noLead)
	}

	byID := make(map[uuid.UUID]leadIntentRow, len(allRows))
	for _, row := range allRows {
		byID[row.callID] = row
	}

	expected := func(filter CDRFilter) ([]uuid.UUID, int64) {
		var matched []leadIntentRow
		var billTotal int64
		for _, row := range allRows {
			if !filter.From.IsZero() && row.startedAt.Before(filter.From) {
				continue
			}
			if !filter.To.IsZero() && !row.startedAt.Before(filter.To) {
				continue
			}
			if filter.CampaignID != nil && (row.campaignID == nil || *row.campaignID != *filter.CampaignID) {
				continue
			}
			if len(filter.LeadIntents) > 0 {
				if row.leadIntent == "" {
					continue
				}
				matchedIntent := false
				for _, intent := range filter.LeadIntents {
					if string(intent) == row.leadIntent {
						matchedIntent = true
						break
					}
				}
				if !matchedIntent {
					continue
				}
			}
			if filter.Status != "" && row.status != filter.Status {
				continue
			}
			if filter.BillSecMin != nil && int(row.billSec) < *filter.BillSecMin {
				continue
			}
			if filter.BillSecMax != nil && int(row.billSec) > *filter.BillSecMax {
				continue
			}
			matched = append(matched, row)
			billTotal += int64(row.billSec)
		}
		sort.Slice(matched, func(i, j int) bool {
			if !matched[i].startedAt.Equal(matched[j].startedAt) {
				return matched[i].startedAt.After(matched[j].startedAt)
			}
			return bytes.Compare(matched[i].callID[:], matched[j].callID[:]) > 0
		})
		ids := make([]uuid.UUID, len(matched))
		for i, row := range matched {
			ids[i] = row.callID
		}
		return ids, billTotal
	}

	billSec := func(n int) *int { return &n }
	leads := func(values ...campaign.LeadIntent) []campaign.LeadIntent { return values }
	within := func(f CDRFilter) CDRFilter {
		f.From, f.To = from, to
		return f
	}
	cases := []struct {
		name   string
		filter CDRFilter
	}{
		{"no filter at all", CDRFilter{}},
		{"the December window and its edges", window},
		{"HIGH alone", within(CDRFilter{LeadIntents: leads(campaign.LeadHigh)})},
		{"MEDIUM alone", within(CDRFilter{LeadIntents: leads(campaign.LeadMedium)})},
		{"LOW alone", within(CDRFilter{LeadIntents: leads(campaign.LeadLow)})},
		{"NONE alone", within(CDRFilter{LeadIntents: leads(campaign.LeadNone)})},
		{"DO_NOT_CALL alone", within(CDRFilter{LeadIntents: leads(campaign.LeadDoNotCall)})},
		{"HIGH or MEDIUM", within(CDRFilter{LeadIntents: leads(campaign.LeadHigh, campaign.LeadMedium)})},
		{"all five values", within(CDRFilter{LeadIntents: leads(
			campaign.LeadHigh, campaign.LeadMedium, campaign.LeadLow, campaign.LeadNone, campaign.LeadDoNotCall,
		)})},
		{"HIGH in campaign 1", within(CDRFilter{CampaignID: &campaignIDs[0], LeadIntents: leads(campaign.LeadHigh)})},
		{"MEDIUM in campaign 2", within(CDRFilter{CampaignID: &campaignIDs[1], LeadIntents: leads(campaign.LeadMedium)})},
		{"HIGH with status ANSWERED", within(CDRFilter{Status: CDRStatusAnswered, LeadIntents: leads(campaign.LeadHigh)})},
		{"NONE with status BUSY", within(CDRFilter{Status: CDRStatusBusy, LeadIntents: leads(campaign.LeadNone)})},
		{"HIGH with billSecMin 60", within(CDRFilter{BillSecMin: billSec(60), LeadIntents: leads(campaign.LeadHigh)})},
		{"MEDIUM with billSecMin 60 and billSecMax 90", within(CDRFilter{
			BillSecMin: billSec(60), BillSecMax: billSec(90), LeadIntents: leads(campaign.LeadMedium),
		})},
		{"HIGH or MEDIUM in campaign 3, ANSWERED, billSecMin 60", within(CDRFilter{
			CampaignID: &campaignIDs[2], Status: CDRStatusAnswered, BillSecMin: billSec(60),
			LeadIntents: leads(campaign.LeadHigh, campaign.LeadMedium),
		})},
		{"NONE in campaign 2, ANSWERED, billSecMin 60", within(CDRFilter{
			CampaignID: &campaignIDs[1], Status: CDRStatusAnswered, BillSecMin: billSec(60),
			LeadIntents: leads(campaign.LeadNone),
		})},
		{"empty leadIntents slice is no filter", within(CDRFilter{LeadIntents: []campaign.LeadIntent{}})},
	}

	// One page and one export batch read the whole fixture: this test checks
	// that both select the same rows, not batch boundaries (covered by
	// TestTheExportReadsTheListingsOrderAcrossBatchesAndTies).
	const pageSize = 5000
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantIDs, wantBill := expected(tc.filter)
			if len(wantIDs) == 0 {
				t.Fatalf("the fixture selects no rows for %q", tc.name)
			}

			var paged []uuid.UUID
			for offset := 0; ; offset += pageSize {
				filter := tc.filter
				filter.Limit, filter.Offset = pageSize, offset
				page, err := ledger.ListCDRs(ctx, filter)
				if err != nil {
					t.Fatalf("ListCDRs(offset %d): %v", offset, err)
				}
				if page.Total != int64(len(wantIDs)) || page.BillSecTotal != wantBill {
					t.Fatalf("page total = %d, billSecTotal = %d; want %d, %d",
						page.Total, page.BillSecTotal, len(wantIDs), wantBill)
				}
				if page.RecordingCount != 0 || page.RecordingBytes != 0 {
					t.Fatalf("recording totals = %d/%d, want 0/0", page.RecordingCount, page.RecordingBytes)
				}
				for _, item := range page.Items {
					want := byID[item.CallID]
					if string(item.LeadIntent) != want.leadIntent {
						t.Errorf("call %s leadIntent = %q, want the effective lead %q",
							item.CallID, item.LeadIntent, want.leadIntent)
					}
					paged = append(paged, item.CallID)
				}
				if len(page.Items) < pageSize {
					break
				}
			}
			if !slices.Equal(paged, wantIDs) {
				t.Fatalf("paged listing returned %d rows, want %d (or a different order)",
					len(paged), len(wantIDs))
			}

			totals, err := ledger.CountCDRs(ctx, tc.filter)
			if err != nil {
				t.Fatalf("CountCDRs: %v", err)
			}
			if totals.Total != int64(len(wantIDs)) || totals.BillSecTotal != wantBill ||
				totals.RecordingCount != 0 || totals.RecordingBytes != 0 {
				t.Errorf("CountCDRs = %+v; want total %d, billSec %d, no recordings",
					totals, len(wantIDs), wantBill)
			}

			exported := exportAll(t, ledger, tc.filter, pageSize)
			exportIDs := make([]uuid.UUID, len(exported))
			for i, item := range exported {
				exportIDs[i] = item.CallID
				if string(item.LeadIntent) != byID[item.CallID].leadIntent {
					t.Errorf("exported call %s leadIntent = %q, want %q",
						item.CallID, item.LeadIntent, byID[item.CallID].leadIntent)
				}
			}
			if !slices.Equal(exportIDs, wantIDs) {
				t.Errorf("export returned %d rows, want the listing's %d in the same order",
					len(exportIDs), len(wantIDs))
			}
		})
	}
}
