// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
)

// multiTwoCampaignTimeout bounds the bulk two-campaign run: long enough for
// 2,400 contacts per campaign, their retries and the held webhook deliveries.
const multiTwoCampaignTimeout = 45 * time.Minute

// handoffAllowanceMs is how far the old call's switch/simulator teardown can
// trail the new INVITE: tens of ms of processing lag, not overlapping calls.
// The same-number overlap check and the maxConcurrent overlap trim both use
// this allowance.
const handoffAllowanceMs = 100

func (d *multiDriver) caseTwoCampaigns(ctx context.Context) error {
	recv, err := newWebhookReceiver(d.cfg.API)
	if err != nil {
		return err
	}
	defer recv.close()
	did1, err := d.createFlowAndDID(ctx, d.c1, "two-us")
	if err != nil {
		return err
	}
	did2, err := d.createFlowAndDID(ctx, d.c1, "two-cn")
	if err != nil {
		return err
	}
	camp1, err := d.createCampaign(ctx, d.c1, did1.ID, "e2e multi two US", "America/New_York", "1", 10, 5, multiRetryPolicy())
	if err != nil {
		return fmt.Errorf("create US campaign: %w", err)
	}
	camp2, err := d.createCampaign(ctx, d.c2, did2.ID, "e2e multi two CN", "Asia/Shanghai", "86", 15, 5, multiRetryPolicy())
	if err != nil {
		return fmt.Errorf("create CN campaign: %w", err)
	}
	id1, id2 := camp1.ID.String(), camp2.ID.String()
	d.writeOwners([][2]string{{id1, "sw1"}, {id2, "sw2"}})

	rows1 := multiCampaignContactRows(0)
	rows2 := multiCampaignContactRows(1)
	apiRows := func(rows []MultiContactRow) []api.CampaignContactRow {
		out := make([]api.CampaignContactRow, len(rows))
		for i, r := range rows {
			slots := map[string]string{ScriptSlot: "C01_LEAD_HIGH"}
			out[i] = api.CampaignContactRow{Number: r.Raw, Slots: &slots}
		}
		return out
	}
	imp1, err := d.importRows(ctx, d.c1, id1, apiRows(rows1))
	if err != nil {
		return fmt.Errorf("import US contacts: %w", err)
	}
	imp2, err := d.importRows(ctx, d.c2, id2, apiRows(rows2))
	if err != nil {
		return fmt.Errorf("import CN contacts: %w", err)
	}
	for i, imp := range []api.CampaignImportResult{imp1, imp2} {
		d.chk.That(len(imp.Rows) == MultiCampaignRows && imp.Imported == MultiCampaignUnique &&
			imp.Duplicates == MultiCampaignRows-MultiCampaignUnique && imp.Rejected == 0,
			"campaign %d imported its %d rows: %d imported, %d duplicates, %d rejected (want %d, %d, 0)",
			i+1, len(imp.Rows), imp.Imported, imp.Duplicates, imp.Rejected, MultiCampaignUnique, MultiCampaignRows-MultiCampaignUnique)
	}
	set := func(rows []MultiContactRow) map[string]bool {
		m := map[string]bool{}
		for _, r := range rows {
			m[r.Number] = true
		}
		return m
	}
	set1, set2 := set(rows1), set(rows2)
	shared := 0
	for n := range set1 {
		if set2[n] {
			shared++
		}
	}
	d.chk.That(len(set1) == MultiCampaignUnique && len(set2) == MultiCampaignUnique && shared > 0,
		"the two lists share %d numbers (%d and %d unique), as duplicate contacts across the two lists", shared, len(set1), len(set2))

	// Both campaigns' CDRs are delivered to one receiver inside the network.
	sub1, err := d.c1.createSubscription(ctx, "e2e-multi-two-1", recv.url, did1.Number)
	if err != nil {
		return err
	}
	sub2, err := d.c1.createSubscription(ctx, "e2e-multi-two-2", recv.url, did2.Number)
	if err != nil {
		return err
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = d.c1.do(dctx, http.MethodDelete, "/webhook-subscriptions/"+sub1.String(), nil, nil, http.StatusNoContent)
		_ = d.c1.do(dctx, http.MethodDelete, "/webhook-subscriptions/"+sub2.String(), nil, nil, http.StatusNoContent)
	}()

	mockBefore, err := d.providerStats(ctx)
	if err != nil {
		return err
	}

	if _, err := d.moveCampaign(ctx, d.c1, id1, "start"); err != nil {
		return fmt.Errorf("start US campaign: %w", err)
	}
	if _, err := d.moveCampaign(ctx, d.c2, id2, "start"); err != nil {
		return fmt.Errorf("start CN campaign: %w", err)
	}
	d.logf("started both campaigns: %d + %d imported contacts", imp1.Imported, imp2.Imported)

	// Wait for both campaigns to complete, sampling InFlight often enough to
	// catch even a 300 ms refused call above maxConcurrent, logging progress
	// so a long run can be followed.
	deadline := time.Now().Add(multiTwoCampaignTimeout)
	lastLog := time.Time{}
	maxInFlight1, maxInFlight2 := 0, 0
	for {
		c1, err1 := d.getCampaign(ctx, d.c1, id1)
		c2, err2 := d.getCampaign(ctx, d.c2, id2)
		if err1 == nil && c1.InFlight != nil && *c1.InFlight > maxInFlight1 {
			maxInFlight1 = *c1.InFlight
		}
		if err2 == nil && c2.InFlight != nil && *c2.InFlight > maxInFlight2 {
			maxInFlight2 = *c2.InFlight
		}
		if err1 == nil && err2 == nil && c1.Status == api.CampaignStatusCOMPLETED && c2.Status == api.CampaignStatusCOMPLETED {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the two campaigns did not complete within %s (US %s %s, CN %s %s)", multiTwoCampaignTimeout, c1.Status, actStr(c1.Activity), c2.Status, actStr(c2.Activity))
		}
		if time.Since(lastLog) >= 30*time.Second {
			d.logf("waiting: US %s (%s, inFlight %d, peak %d), CN %s (%s, inFlight %d, peak %d)",
				c1.Status, actStr(c1.Activity), derefInt(c1.InFlight), maxInFlight1,
				c2.Status, actStr(c2.Activity), derefInt(c2.InFlight), maxInFlight2)
			lastLog = time.Now()
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	d.logf("both campaigns COMPLETED (peak inFlight US %d, CN %d)", maxInFlight1, maxInFlight2)

	// Every answered attempt is judged; wait for the verdicts to land.
	var att1, att2 []api.CampaignAttempt
	verdictDeadline := time.Now().Add(15 * time.Minute)
	for {
		att1, err = d.allAttempts(ctx, d.c1, id1)
		if err != nil {
			return err
		}
		att2, err = d.allAttempts(ctx, d.c2, id2)
		if err != nil {
			return err
		}
		settled := true
		for _, list := range [][]api.CampaignAttempt{att1, att2} {
			for _, a := range list {
				if a.LeadVerdict != nil && *a.LeadVerdict == api.CampaignLeadVerdictPENDING {
					settled = false
				}
				if a.LeadIntent != nil && *a.LeadIntent == api.CampaignLeadIntentHIGH && a.LeadVerdict == nil {
					settled = false
				}
			}
		}
		if settled {
			break
		}
		if time.Now().After(verdictDeadline) {
			return fmt.Errorf("the lead judgements did not settle within 15m (an owed HIGH-lead attempt still has no verdict or is PENDING)")
		}
		if err := sleep(ctx, time.Second); err != nil {
			return err
		}
	}
	mockAfter, err := d.providerStats(ctx)
	if err != nil {
		return err
	}

	// Final contacts, attempts and CDRs.
	contacts1, err := d.allContacts(ctx, d.c1, id1)
	if err != nil {
		return err
	}
	contacts2, err := d.allContacts(ctx, d.c2, id2)
	if err != nil {
		return err
	}
	d.chk.That(len(contacts1) == MultiCampaignUnique && len(contacts2) == MultiCampaignUnique,
		"both campaigns hold their imported contacts (%d, %d; want %d each)", len(contacts1), len(contacts2), MultiCampaignUnique)
	active := 0
	for _, list := range [][]api.CampaignContact{contacts1, contacts2} {
		for _, ct := range list {
			if ct.Status == api.CampaignContactStatusACTIVE {
				active++
			}
		}
	}
	d.chk.That(active == 0, "no contact is left ACTIVE (%d)", active)

	cdrs1, err := d.allCDRs(ctx, d.c1, id1)
	if err != nil {
		return err
	}
	cdrs2, err := d.allCDRs(ctx, d.c1, id2)
	if err != nil {
		return err
	}
	d.checkCDRsAndAttempts(id1, att1, cdrs1)
	d.checkCDRsAndAttempts(id2, att2, cdrs2)

	// Simulator: every INVITE names a campaign's DID and the switch that
	// owns it; per number the INVITEs equal the attempts that placed a call;
	// no two dialogs of one number overlap.
	sim, err := d.simulator(ctx)
	if err != nil {
		return err
	}
	attemptIntervals := d.checkTwoCampaignDialogs(sim, did1.Number, did2.Number, att1, att2)

	// Concurrency per campaign: both the sampled campaign InFlight (the
	// dialer's own gauge) and the largest overlap of the attempts' call
	// intervals on the simulator's monotonic clock.
	d.chkMaxOverlaps("US", att1, attemptIntervals, maxInFlight1, 10)
	d.chkMaxOverlaps("CN", att2, attemptIntervals, maxInFlight2, 15)

	// Webhook deliveries: wait until every CDR has its revision-1 delivery,
	// then one more worker tick to catch a duplicate, and tally per call.
	expected := map[uuid.UUID]bool{}
	for _, list := range [][]api.CDR{cdrs1, cdrs2} {
		for _, cdr := range list {
			expected[cdr.CallID] = true
		}
	}
	deliverDeadline := time.Now().Add(35 * time.Minute)
	lastDeliveryLog := time.Time{}
	for {
		t := tallyWebhookDeliveries(recv.received())
		missing := 0
		for id := range expected {
			if t.count[id][1] == 0 {
				missing++
			}
		}
		if missing == 0 {
			break
		}
		if time.Now().After(deliverDeadline) {
			return fmt.Errorf("webhook deliveries did not arrive for %d call(s) within 35m", missing)
		}
		if time.Since(lastDeliveryLog) >= 30*time.Second {
			d.logf("waiting for webhook deliveries: %d call(s) missing of %d", missing, len(expected))
			lastDeliveryLog = time.Now()
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	if err := sleep(ctx, 6*time.Second); err != nil {
		return err
	}
	tally := tallyWebhookDeliveries(recv.received())
	dups, unknown, rev1 := 0, 0, 0
	for id := range expected {
		if tally.count[id][1] != 1 {
			dups++
		}
	}
	for id, got := range tally.count {
		if !expected[id] {
			unknown++
		}
		for _, n := range got {
			if n > 1 {
				dups++
			}
		}
		rev1 += got[1]
	}
	corrections := tally.corrections
	d.chk.That(dups == 0 && unknown == 0 && len(expected) > 0,
		"the receiver got exactly one revision-1 delivery for each of the %d CDRs (%d missing/duplicated, %d unknown call(s))",
		len(expected), dups, unknown)
	d.chk.That(rev1 == len(expected), "the receiver got %d revision-1 deliveries for %d CDRs", rev1, len(expected))
	d.chk.That(tally.invalid == 0, "every webhook body decoded (%d did not)", tally.invalid)
	d.rep.Data["webhookDeliveries"] = len(expected)
	d.rep.Data["webhookCorrections"] = corrections

	// Lead judgements: every judgement has a final verdict, every attempt
	// that recorded a HIGH lead has one, and the mock's text endpoint was
	// requested once for every judgement that reached it (NO_EVIDENCE is
	// decided without a request when the transcript has no callee words).
	answered, judged, pending, noEvidence, highDeclared, highWithVerdict := 0, 0, 0, 0, 0, 0
	for _, list := range [][]api.CampaignAttempt{att1, att2} {
		for _, a := range list {
			if a.LeadVerdict != nil {
				judged++
				if *a.LeadVerdict == api.CampaignLeadVerdictPENDING {
					pending++
				}
				if *a.LeadVerdict == api.CampaignLeadVerdictNOEVIDENCE {
					noEvidence++
				}
			}
			if (a.LeadIntent != nil && *a.LeadIntent == api.CampaignLeadIntentHIGH) ||
				(a.DeclaredLeadIntent != nil && *a.DeclaredLeadIntent == api.CampaignLeadIntentHIGH) {
				highDeclared++
				if a.LeadVerdict != nil {
					highWithVerdict++
				}
			}
			if a.Outcome != nil && *a.Outcome == api.CampaignOutcomeANSWERED {
				answered++
			}
		}
	}
	requests := mockAfter.TextRequests - mockBefore.TextRequests
	requested := judged - noEvidence
	d.chk.That(answered > 0, "the campaigns answered %d attempts", answered)
	d.chk.That(pending == 0 && judged > 0, "every owed judgement has a final verdict (%d judged, %d still PENDING)", judged, pending)
	d.chk.That(highDeclared > 0 && highWithVerdict == highDeclared,
		"every attempt that recorded a HIGH lead has a verdict (%d of %d do)", highWithVerdict, highDeclared)
	d.chk.That(requests > 0 && requested > 0 && requests == int64(requested),
		"the mock text model got %d request(s) for %d judged attempt(s) that reached it (%d judged NO_EVIDENCE without one)",
		requests, requested, noEvidence)
	d.chk.That(mockAfter.Live == 0, "no provider session is left open on the mock (%d)", mockAfter.Live)
	d.rep.Data["answeredAttempts"] = answered
	d.rep.Data["judgedAttempts"] = judged
	d.rep.Data["highLeadAttempts"] = highDeclared
	d.rep.Data["noEvidenceJudgements"] = noEvidence
	d.rep.Data["textModelRequests"] = requests
	d.rep.Data["campaigns"] = []map[string]any{
		{"id": id1, "did": did1.Number, "maxConcurrent": 10},
		{"id": id2, "did": did2.Number, "maxConcurrent": 15},
	}
	return nil
}

func (d *multiDriver) checkCDRsAndAttempts(campaignID string, attempts []api.CampaignAttempt, cdrs []api.CDR) {
	byCall := map[string]int{}
	for _, cdr := range cdrs {
		byCall[cdr.CallID.String()]++
	}
	missing, extra, wrongCampaign := 0, 0, 0
	for _, a := range attempts {
		if a.State != attemptFinished || a.FinishedAt == nil || a.Outcome == nil {
			d.chk.That(false, "attempt %s is %s (finishedAt %v, outcome %v), want FINISHED with an outcome", a.CallID, a.State, a.FinishedAt, a.Outcome)
		}
		if byCall[a.CallID.String()] != 1 {
			missing++
		}
	}
	for _, cdr := range cdrs {
		if cdr.CampaignID == nil || cdr.CampaignID.String() != campaignID {
			wrongCampaign++
		}
	}
	if len(cdrs) != len(attempts) {
		extra = len(cdrs)
	}
	d.chk.That(len(attempts) > 0 && missing == 0 && extra == 0 && wrongCampaign == 0,
		"campaign %s: each of its %d attempts has exactly one CDR carrying the campaign id (%d missing/wrong, %d CDRs, %d wrong campaign)",
		campaignID, len(attempts), missing, len(cdrs), wrongCampaign)
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

type attemptIntervalMs struct {
	start, end float64
}

func (d *multiDriver) checkTwoCampaignDialogs(sim calleesim.Report, did1, did2 string, att1, att2 []api.CampaignAttempt) map[uuid.UUID]attemptIntervalMs {
	attemptIntervals := map[uuid.UUID]attemptIntervalMs{}
	d.chk.That(sim.UnexpectedCount == 0 && !sim.Failed, "the simulator saw no unexpected dialog (%d unexpected, failed=%v)", sim.UnexpectedCount, sim.Failed)
	byDID := map[string][]calleesim.DialogRecord{}
	byNumber := map[string][]calleesim.DialogRecord{}
	unexpected := 0
	for _, dlg := range sim.Dialogs {
		if !dlg.IsExpected {
			unexpected++
		}
		from := sipUser(dlg.InviteHeaders["from"])
		byDID[from] = append(byDID[from], dlg)
		byNumber[dlg.Number] = append(byNumber[dlg.Number], dlg)
	}
	d.chk.That(unexpected == 0, "every simulator dialog was expected by the generated scenario (%d were not)", unexpected)
	d.chk.That(len(sim.Dialogs) == len(att1)+len(att2),
		"the simulator saw one INVITE per attempt: %d dialogs, %d attempts", len(sim.Dialogs), len(att1)+len(att2))
	allByDID := 0
	for _, did := range []string{did1, did2} {
		allByDID += len(byDID[did])
	}
	d.chk.That(allByDID == len(sim.Dialogs) && allByDID > 0,
		"every INVITE names one of the two campaigns' DIDs (%d of %d do)", allByDID, len(sim.Dialogs))

	wrongSwitch := 0
	for _, dlg := range byDID[did1] {
		if dialogRemoteHost(dlg) != d.cfg.Switch1IP {
			wrongSwitch++
		}
	}
	for _, dlg := range byDID[did2] {
		if dialogRemoteHost(dlg) != d.cfg.Switch2IP {
			wrongSwitch++
		}
	}
	d.chk.That(len(byDID[did1]) > 0 && len(byDID[did2]) > 0 && wrongSwitch == 0,
		"each instance dialled only its own campaign: %d INVITE(s) of campaign 1 from .11 and %d of campaign 2 from .15 (%d from the wrong switch)",
		len(byDID[did1]), len(byDID[did2]), wrongSwitch)

	// Per number: the simulator saw as many INVITEs as the two campaigns'
	// attempts for it, and the two campaigns' dialogs of one number never
	// overlap on the simulator's monotonic clock beyond the hand-off allowance.
	byAttemptNumber := map[string][]api.CampaignAttempt{}
	for _, list := range [][]api.CampaignAttempt{att1, att2} {
		for _, a := range list {
			byAttemptNumber[a.Number] = append(byAttemptNumber[a.Number], a)
		}
	}
	numberBad, overlapBad, beforeBad := 0, 0, 0
	var firstBad string
	maxNumberGap, hasNumberGap := 0.0, false
	for number, list := range byAttemptNumber {
		dialogs := byNumber[number]
		if len(dialogs) != len(list) {
			numberBad++
			if firstBad == "" {
				firstBad = fmt.Sprintf("%s: %d INVITEs vs %d attempts", number, len(dialogs), len(list))
			}
			continue
		}
		sortDialogs(dialogs)
		for i := 1; i < len(dialogs); i++ {
			end, ok := dialogEndMs(dialogs[i-1])
			if !ok {
				overlapBad++
				if firstBad == "" {
					firstBad = fmt.Sprintf("%s: dialog %d has no end", number, i)
				}
				continue
			}
			gap := end - dialogs[i].InviteAfterStartMs
			if !hasNumberGap || gap > maxNumberGap {
				maxNumberGap, hasNumberGap = gap, true
			}
			if gap > handoffAllowanceMs {
				overlapBad++
				if firstBad == "" {
					firstBad = fmt.Sprintf("%s: next INVITE %.0f ms before previous ended at %.0f ms (%.0f ms overlap)", number, gap, end, gap)
				}
			}
		}
	}
	// Pair each campaign's attempts with the dialogs whose From names its
	// DID, grouped by number and in chronological order, and place each
	// attempt on the simulator's monotonic timeline.
	for _, camp := range []struct {
		did      string
		attempts []api.CampaignAttempt
	}{{did1, att1}, {did2, att2}} {
		attemptsByNumber := map[string][]api.CampaignAttempt{}
		for _, a := range camp.attempts {
			attemptsByNumber[a.Number] = append(attemptsByNumber[a.Number], a)
		}
		dialogsByNumber := map[string][]calleesim.DialogRecord{}
		for _, dlg := range byDID[camp.did] {
			dialogsByNumber[dlg.Number] = append(dialogsByNumber[dlg.Number], dlg)
		}
		for number, list := range attemptsByNumber {
			dialogs := dialogsByNumber[number]
			if len(dialogs) != len(list) {
				beforeBad++
				if firstBad == "" {
					firstBad = fmt.Sprintf("campaign %s %s: %d dialogs vs %d attempts", camp.did, number, len(dialogs), len(list))
				}
				continue
			}
			sortDialogs(dialogs)
			sort.SliceStable(list, func(i, j int) bool { return list[i].StartedAt.Before(list[j].StartedAt) })
			for i := range dialogs {
				if dialogs[i].InviteAt.IsZero() || dialogs[i].InviteAt.Before(list[i].StartedAt.Add(-10*time.Second)) {
					beforeBad++
					if firstBad == "" {
						firstBad = fmt.Sprintf("campaign %s %s: INVITE %d at %s does not belong to attempt %d started %s", camp.did, number, i+1, dialogs[i].InviteAt, i+1, list[i].StartedAt)
					}
				}
				endMs, ok := dialogEndMs(dialogs[i])
				if !ok {
					beforeBad++
					if firstBad == "" {
						firstBad = fmt.Sprintf("campaign %s %s: dialog %d has no end", camp.did, number, i+1)
					}
					continue
				}
				// The INVITE is the call's own start on the simulator's
				// monotonic clock. started_at is the dialer pass's read
				// time, which can precede a sequential placement in that
				// pass, and finished_at is the switch's stamp; neither
				// shares a clock with the other across a long run.
				attemptIntervals[list[i].CallID] = attemptIntervalMs{
					start: dialogs[i].InviteAfterStartMs,
					end:   endMs,
				}
			}
		}
	}
	d.chk.That(len(byAttemptNumber) > 0 && numberBad == 0 && beforeBad == 0,
		"for each of the %d dialled numbers the simulator's INVITEs equal the attempts that placed a call and each belongs to one attempt (%d count mismatch, %d pairing mismatch: %s)",
		len(byAttemptNumber), numberBad, beforeBad, firstBad)
	d.chk.That(overlapBad == 0,
		"no two attempts of one number overlap on the simulator's clock beyond the %d ms hand-off allowance (%d beyond: %s; largest raw gap %.0f ms)",
		handoffAllowanceMs, overlapBad, firstBad, maxNumberGap)
	d.rep.Data["simulatorDialogs"] = len(sim.Dialogs)
	d.rep.Data["campaign1Invites"] = len(byDID[did1])
	d.rep.Data["campaign2Invites"] = len(byDID[did2])
	d.rep.Data["maxSameNumberGapMs"] = maxNumberGap
	return attemptIntervals
}

func dialogEndMs(d calleesim.DialogRecord) (float64, bool) {
	if d.End != nil {
		return d.End.AfterStartMs, true
	}
	if d.Final != nil {
		return d.Final.AfterStartMs, true
	}
	return 0, false
}

func (d *multiDriver) chkMaxOverlaps(label string, attempts []api.CampaignAttempt, intervals map[uuid.UUID]attemptIntervalMs, maxInFlight, maxConcurrent int) {
	type ev struct {
		at    float64
		delta int
	}
	peakOf := func(trimMs float64) int {
		var events []ev
		for _, a := range attempts {
			iv, ok := intervals[a.CallID]
			if !ok {
				d.chk.That(false, "%s: attempt %s has no simulator interval", label, a.CallID)
				continue
			}
			start, end := iv.start, iv.end-trimMs
			if end <= start {
				continue
			}
			events = append(events, ev{start, +1}, ev{end, -1})
		}
		sort.SliceStable(events, func(i, j int) bool {
			if events[i].at != events[j].at {
				return events[i].at < events[j].at
			}
			return events[i].delta < events[j].delta // ends before starts at the same instant
		})
		active, peak := 0, 0
		for _, e := range events {
			active += e.delta
			if active > peak {
				peak = active
			}
		}
		return peak
	}
	dialogPeak := peakOf(0)
	// The old call's switch/simulator teardown can trail the new INVITE by
	// tens of ms; trim that hand-off before comparing with maxConcurrent.
	peak := peakOf(handoffAllowanceMs)
	// What the raw API stamps would say across the switch/dialer clock
	// difference, reported beside the clock-corrected figures.
	var raw []ev
	for _, a := range attempts {
		if a.FinishedAt == nil {
			continue
		}
		raw = append(raw, ev{float64(a.StartedAt.UnixMilli()), +1}, ev{float64(a.FinishedAt.UnixMilli()), -1})
	}
	sort.SliceStable(raw, func(i, j int) bool {
		if raw[i].at != raw[j].at {
			return raw[i].at < raw[j].at
		}
		return raw[i].delta < raw[j].delta
	})
	rawActive, rawPeak := 0, 0
	for _, e := range raw {
		rawActive += e.delta
		if rawActive > rawPeak {
			rawPeak = rawActive
		}
	}
	d.chk.That(maxInFlight <= maxConcurrent,
		"%s: sampled campaign InFlight peaked at %d, within maxConcurrent %d", label, maxInFlight, maxConcurrent)
	d.chk.That(len(attempts) > 0 && peak <= maxConcurrent,
		"%s: the largest overlap of its %d attempts' call intervals on the dialer/simulator clock is %d after the %d ms hand-off allowance (raw %d, raw API stamps across the switch clock %d), within maxConcurrent %d",
		label, len(attempts), peak, handoffAllowanceMs, dialogPeak, rawPeak, maxConcurrent)
	d.rep.Data["maxInFlight"+label] = maxInFlight
	d.rep.Data["maxOverlap"+label] = peak
	d.rep.Data["maxDialogOverlap"+label] = dialogPeak
	d.rep.Data["maxRawApiOverlap"+label] = rawPeak
}

type webhookCorrection struct {
	CallID   string `json:"callId"`
	Revision int    `json:"revision"`
}

type deliveryTally struct {
	count       map[uuid.UUID]map[int]int
	corrections []webhookCorrection
	invalid     int
}

func tallyWebhookDeliveries(bodies [][]byte) deliveryTally {
	t := deliveryTally{count: map[uuid.UUID]map[int]int{}}
	seenCorrection := map[string]bool{}
	for _, raw := range bodies {
		var b struct {
			Revision int `json:"revision"`
			CDR      struct {
				CallID uuid.UUID `json:"callId"`
			} `json:"cdr"`
		}
		if err := jsonUnmarshal(raw, &b); err != nil || b.CDR.CallID == uuid.Nil {
			t.invalid++
			continue
		}
		if t.count[b.CDR.CallID] == nil {
			t.count[b.CDR.CallID] = map[int]int{}
		}
		t.count[b.CDR.CallID][b.Revision]++
		if b.Revision > 1 {
			key := b.CDR.CallID.String() + "/" + fmt.Sprint(b.Revision)
			if !seenCorrection[key] {
				seenCorrection[key] = true
				t.corrections = append(t.corrections, webhookCorrection{CallID: b.CDR.CallID.String(), Revision: b.Revision})
			}
		}
	}
	sort.Slice(t.corrections, func(i, j int) bool {
		if t.corrections[i].CallID != t.corrections[j].CallID {
			return t.corrections[i].CallID < t.corrections[j].CallID
		}
		return t.corrections[i].Revision < t.corrections[j].Revision
	})
	return t
}

// jsonUnmarshal is a small indirection so the webhook parser has one import
// point for encoding/json's error handling.
func jsonUnmarshal(raw []byte, v any) error {
	return json.Unmarshal(raw, v)
}

func (d *multiDriver) sumMetricDeltas(before1, before2, after1, after2 Metrics, name, label string) map[string]float64 {
	delta := map[string]float64{}
	keys := map[string]bool{}
	for _, m := range []Metrics{before1, before2, after1, after2} {
		for k := range m.ByLabel(name, label) {
			keys[k] = true
		}
	}
	b1, b2 := before1.ByLabel(name, label), before2.ByLabel(name, label)
	a1, a2 := after1.ByLabel(name, label), after2.ByLabel(name, label)
	for k := range keys {
		delta[k] = (a1[k] - b1[k]) + (a2[k] - b2[k])
	}
	return delta
}

func (d *multiDriver) scrapeBoth(ctx context.Context) (Metrics, Metrics, error) {
	m1, err := scrapeMetrics(ctx, newClient(), d.cfg.MetricsURL)
	if err != nil {
		return nil, nil, err
	}
	m2, err := scrapeMetrics(ctx, newClient(), d.cfg.MetricsURL2)
	if err != nil {
		return nil, nil, err
	}
	return m1, m2, nil
}

func (d *multiDriver) checkFinishedOnceMetrics(ctx context.Context, label string, before1, before2 Metrics, attempts []api.CampaignAttempt) error {
	after1, after2, err := d.scrapeBoth(ctx)
	if err != nil {
		return err
	}
	want := map[string]int{}
	for _, a := range attempts {
		if a.Outcome != nil {
			want[string(*a.Outcome)]++
		}
	}
	delta := d.sumMetricDeltas(before1, before2, after1, after2, MetricCampaignAttempts, "outcome")
	bad := 0
	for k := range delta {
		if int(delta[k]) != want[k] {
			bad++
		}
	}
	for k := range want {
		if int(delta[k]) != want[k] {
			bad++
		}
	}
	d.chk.That(len(attempts) > 0 && bad == 0,
		"%s: the finished-attempt counter moved once per final outcome (%v, final attempts %v)",
		label, delta, want)
	return nil
}

// ---- Move ----

func (d *multiDriver) caseMove(ctx context.Context) error {
	if err := d.login(ctx, 2); err != nil {
		return err
	}
	mBefore1, mBefore2, err := d.scrapeBoth(ctx)
	if err != nil {
		return err
	}
	did, err := d.createFlowAndDID(ctx, d.c1, "move")
	if err != nil {
		return err
	}
	camp, err := d.createCampaign(ctx, d.c1, did.ID, "e2e multi move", "America/New_York", "1", 2, 30, multiRetryPolicy())
	if err != nil {
		return err
	}
	id := camp.ID.String()
	d.writeOwners([][2]string{{id, "sw2"}})
	hold20, _, _ := multiCampaignDedicated()
	numbers := append([]string(nil), hold20[:4]...)
	rows := make([]api.CampaignContactRow, len(numbers))
	for i, n := range numbers {
		rows[i] = api.CampaignContactRow{Number: n}
	}
	if imp, err := d.importRows(ctx, d.c1, id, rows); err != nil {
		return err
	} else if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
		return fmt.Errorf("move import: %d imported, %d duplicated, %d rejected of %d", imp.Imported, imp.Duplicates, imp.Rejected, len(rows))
	}
	if _, err := d.moveCampaign(ctx, d.c1, id, "start"); err != nil {
		return err
	}
	// Wait for two answered calls up.
	var oldCalls []api.CampaignAttempt
	err = d.poll(ctx, "the move campaign's two answered calls", 2*time.Minute, func(ctx context.Context) (bool, error) {
		att, err := d.allAttempts(ctx, d.c1, id)
		if err != nil {
			return false, err
		}
		live := 0
		for _, a := range att {
			if a.State == api.CampaignAttemptStateDIALING {
				live++
			}
		}
		if live != 2 {
			return false, nil
		}
		sim, err := d.simulator(ctx)
		if err != nil {
			return false, err
		}
		answered := 0
		for _, dlg := range sim.Dialogs {
			if numberIn(dlg.Number, numbers) && dlg.Final != nil && dlg.Final.Status == 200 && dlg.End == nil {
				answered++
			}
		}
		return answered == 2, nil
	})
	if err != nil {
		return err
	}
	oldCalls, err = d.allAttempts(ctx, d.c1, id)
	if err != nil {
		return err
	}
	var oldIDs []string
	for _, a := range oldCalls {
		if a.State == api.CampaignAttemptStateDIALING {
			oldIDs = append(oldIDs, a.CallID.String())
		}
	}
	if len(oldIDs) != 2 {
		return fmt.Errorf("move precondition: %d DIALING attempts, want 2", len(oldIDs))
	}
	if _, err := d.moveCampaign(ctx, d.c1, id, "pause"); err != nil {
		return fmt.Errorf("pause through instance 1: %w", err)
	}
	if cam, err := d.waitCampaign(ctx, d.c1, id, 30*time.Second, func(c api.Campaign) bool { return c.Status == api.CampaignStatusPAUSED }); err != nil {
		return err
	} else {
		d.chk.That(cam.Status == api.CampaignStatusPAUSED, "the campaign is PAUSED after Pause through instance 1 (%s)", cam.Status)
	}
	simBefore, err := d.simulator(ctx)
	if err != nil {
		return err
	}
	beforeDialogs := map[string]bool{}
	baseline := 0
	for _, dlg := range simBefore.Dialogs {
		if numberIn(dlg.Number, numbers) {
			beforeDialogs[dlg.CallID] = true
			baseline++
		}
	}
	if baseline != 2 {
		return fmt.Errorf("move precondition: %d dialogs for the campaign before Resume, want 2", baseline)
	}
	if _, err := d.moveCampaign(ctx, d.c2, id, "resume"); err != nil {
		return fmt.Errorf("resume through instance 2: %w", err)
	}
	if cam, err := d.waitCampaign(ctx, d.c1, id, 3*time.Minute, func(c api.Campaign) bool { return c.Status == api.CampaignStatusCOMPLETED }); err != nil {
		return err
	} else {
		d.chk.That(cam.Status == api.CampaignStatusCOMPLETED, "the moved campaign COMPLETED after Resume through instance 2 (%s)", cam.Status)
	}
	att, err := d.allAttempts(ctx, d.c1, id)
	if err != nil {
		return err
	}
	cdrs, err := d.allCDRs(ctx, d.c1, id)
	if err != nil {
		return err
	}
	d.checkCDRsAndAttempts(id, att, cdrs)
	simAfter, err := d.simulator(ctx)
	if err != nil {
		return err
	}
	var before, after []calleesim.DialogRecord
	for _, dlg := range simAfter.Dialogs {
		if !numberIn(dlg.Number, numbers) {
			continue
		}
		if beforeDialogs[dlg.CallID] {
			before = append(before, dlg)
		} else {
			after = append(after, dlg)
		}
	}
	if len(before) != baseline {
		return fmt.Errorf("move: %d pre-Resume dialogs in the final report, want %d", len(before), baseline)
	}
	wrongBefore, wrongAfter := 0, 0
	for _, dlg := range before {
		if dialogRemoteHost(dlg) != d.cfg.Switch1IP {
			wrongBefore++
		}
	}
	for _, dlg := range after {
		if dialogRemoteHost(dlg) != d.cfg.Switch2IP {
			wrongAfter++
		}
	}
	d.chk.That(wrongBefore == 0 && len(after) > 0 && wrongAfter == 0,
		"before the Resume %d INVITE(s) came from .11; after it, %d INVITE(s) came from .15 and none from .11 (%d/%d wrong switch)",
		len(before), len(after), wrongBefore, wrongAfter)
	d.rep.Data["invitesBeforeResume"] = len(before)
	d.rep.Data["invitesAfterResume"] = len(after)

	// The old owner's calls ended with their CDRs: answered, finished once,
	// never UNKNOWN and never revised.
	oldSet := map[string]bool{}
	for _, id := range oldIDs {
		oldSet[id] = true
	}
	oldFinished, oldUnknown := 0, 0
	for _, a := range att {
		if !oldSet[a.CallID.String()] {
			continue
		}
		if a.State == attemptFinished {
			oldFinished++
		}
		if a.Outcome != nil && *a.Outcome == api.CampaignOutcomeUNKNOWN {
			oldUnknown++
		}
		d.chk.That(a.Outcome != nil && *a.Outcome == api.CampaignOutcomeANSWERED,
			"old owner's attempt %s ended %v, want ANSWERED", a.CallID, deref(a.Outcome))
		cdrCount := 0
		for _, cdr := range cdrs {
			if cdr.CallID == a.CallID {
				cdrCount++
			}
		}
		d.chk.That(cdrCount == 1, "old owner's attempt %s has %d CDR(s), want 1", a.CallID, cdrCount)
	}
	d.chk.That(oldFinished == 2 && oldUnknown == 0, "both old-owner attempts finished (%d) with no UNKNOWN (%d)", oldFinished, oldUnknown)
	if err := d.checkFinishedOnceMetrics(ctx, "move", mBefore1, mBefore2, att); err != nil {
		return err
	}
	return nil
}

func numberIn(n string, set []string) bool {
	for _, x := range set {
		if x == n {
			return true
		}
	}
	return false
}

// ---- Crash, restarted ----

func (d *multiDriver) caseCrashRestarted(ctx context.Context) error {
	did1, err := d.createFlowAndDID(ctx, d.c1, "crash1")
	if err != nil {
		return err
	}
	did2, err := d.createFlowAndDID(ctx, d.c1, "crash2")
	if err != nil {
		return err
	}
	camp1, err := d.createCampaign(ctx, d.c1, did1.ID, "e2e multi crash-restarted 1", "America/New_York", "1", 20, 5, multiRetryPolicy())
	if err != nil {
		return err
	}
	camp2, err := d.createCampaign(ctx, d.c2, did2.ID, "e2e multi crash-restarted 2", "Asia/Shanghai", "86", 20, 5, multiRetryPolicy())
	if err != nil {
		return err
	}
	hold20, _, _ := multiCampaignDedicated()
	nums1 := append([]string(nil), hold20[:20]...)
	nums2 := append([]string(nil), hold20[20:40]...)
	for _, spec := range []struct {
		c    *httpc
		id   string
		nums []string
	}{{d.c1, camp1.ID.String(), nums1}, {d.c2, camp2.ID.String(), nums2}} {
		rows := make([]api.CampaignContactRow, len(spec.nums))
		for i, n := range spec.nums {
			rows[i] = api.CampaignContactRow{Number: n}
		}
		if imp, err := d.importRows(ctx, spec.c, spec.id, rows); err != nil {
			return err
		} else if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
			return fmt.Errorf("crash-restarted import: %d imported, %d duplicated, %d rejected", imp.Imported, imp.Duplicates, imp.Rejected)
		}
		if _, err := d.moveCampaign(ctx, spec.c, spec.id, "start"); err != nil {
			return err
		}
	}
	// Both campaigns have 20 answered calls up before instance 1 is killed.
	err = d.poll(ctx, "40 answered calls up", 2*time.Minute, func(ctx context.Context) (bool, error) {
		sim, err := d.simulator(ctx)
		if err != nil {
			return false, err
		}
		a, b := 0, 0
		for _, dlg := range sim.Dialogs {
			if dlg.Final != nil && dlg.Final.Status == 200 && dlg.End == nil {
				if numberIn(dlg.Number, nums1) {
					a++
				}
				if numberIn(dlg.Number, nums2) {
					b++
				}
			}
		}
		return a == 20 && b == 20, nil
	})
	if err != nil {
		return err
	}
	before2, err := d.allAttempts(ctx, d.c2, camp2.ID.String())
	if err != nil {
		return err
	}
	before2JSON := mustJSONString(before2)
	for _, a := range before2 {
		if a.State != api.CampaignAttemptStateDIALING {
			return fmt.Errorf("crash-restarted precondition: instance 2 attempt %s is %s, want DIALING", a.CallID, a.State)
		}
	}
	d.writeFile("expected-own-attempts", "20")
	if err := d.ask(ctx, "kill-restart-aicc"); err != nil {
		return err
	}
	after2, err := d.allAttempts(ctx, d.c1, camp2.ID.String())
	if err != nil {
		return err
	}
	d.chk.That(mustJSONString(after2) == before2JSON,
		"instance 2's %d attempt rows are unchanged across instance 1's kill and restart", len(before2))
	if err := d.login(ctx, 1); err != nil {
		return err
	}
	// Instance 1's 20 attempts each finish once, after the restart.
	deadline := time.Now().Add(3 * time.Minute)
	var att1 []api.CampaignAttempt
	for {
		att1, err = d.allAttempts(ctx, d.c1, camp1.ID.String())
		if err != nil {
			return err
		}
		done := len(att1) == 20
		for _, a := range att1 {
			if a.State != attemptFinished || a.FinishedAt == nil || a.Outcome == nil {
				done = false
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("instance 1's 20 attempts did not finish within 3m after restart")
		}
		if err := sleep(ctx, time.Second); err != nil {
			return err
		}
	}
	seen := map[string]int{}
	for _, a := range att1 {
		seen[a.CallID.String()]++
	}
	dups := 0
	for _, n := range seen {
		if n != 1 {
			dups++
		}
	}
	d.chk.That(len(att1) == 20 && dups == 0, "instance 1's 20 attempts each finished once (%d rows, %d duplicate call ids)", len(att1), dups)
	// Instance 1 was restarted mid-case: its attempt counter started from
	// zero and must have counted each of its 20 attempts once, with the
	// final outcome (a revision would leave the first outcome counted).
	afterM1, err := scrapeMetrics(ctx, newClient(), d.cfg.MetricsURL)
	if err != nil {
		return err
	}
	want := map[string]int{}
	for _, a := range att1 {
		if a.Outcome != nil {
			want[string(*a.Outcome)]++
		}
	}
	got := afterM1.ByLabel(MetricCampaignAttempts, "outcome")
	bad := 0
	keys := map[string]bool{}
	for k := range got {
		keys[k] = true
	}
	for k := range want {
		keys[k] = true
	}
	for k := range keys {
		if int(got[k]) != want[k] {
			bad++
		}
	}
	d.chk.That(bad == 0, "instance 1 counted each of its 20 attempts once with its final outcome (%v, attempts %v)", got, want)
	// Wait for instance 2's calls to settle before the next case, then leave
	// both campaigns cancelled if they have not completed.
	_ = d.poll(ctx, "instance 2 campaign settlement", 90*time.Second, func(ctx context.Context) (bool, error) {
		c, err := d.getCampaign(ctx, d.c2, camp2.ID.String())
		if err != nil {
			return false, err
		}
		return c.Status == api.CampaignStatusCOMPLETED, nil
	})
	for _, spec := range []struct {
		c  *httpc
		id string
	}{{d.c1, camp1.ID.String()}, {d.c2, camp2.ID.String()}} {
		cam, err := d.getCampaign(ctx, spec.c, spec.id)
		if err == nil && cam.Status == api.CampaignStatusRUNNING {
			_, _ = d.moveCampaign(ctx, spec.c, spec.id, "cancel")
		}
	}
	d.rep.Data["ownAttempts"] = 20
	return nil
}

func mustJSONString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ---- Crash, not restarted ----

func (d *multiDriver) caseCrashNotRestarted(ctx context.Context) error {
	did, err := d.createFlowAndDID(ctx, d.c1, "crashnr")
	if err != nil {
		return err
	}
	camp, err := d.createCampaign(ctx, d.c1, did.ID, "e2e multi crash-not-restarted", "America/New_York", "1", 20, 5, multiRetryPolicy())
	if err != nil {
		return err
	}
	id := camp.ID.String()
	d.writeFile("campaign_id", id)
	_, ringThenAnswer, _ := multiCampaignDedicated()
	nums := append([]string(nil), ringThenAnswer[:20]...)
	rows := make([]api.CampaignContactRow, len(nums))
	for i, n := range nums {
		rows[i] = api.CampaignContactRow{Number: n}
	}
	if imp, err := d.importRows(ctx, d.c1, id, rows); err != nil {
		return err
	} else if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
		return fmt.Errorf("crash-not-restarted import: %d imported, %d duplicated, %d rejected", imp.Imported, imp.Duplicates, imp.Rejected)
	}
	if _, err := d.moveCampaign(ctx, d.c1, id, "start"); err != nil {
		return err
	}
	// Wait for 20 ringing attempts up, then kill instance 1 without restarting.
	err = d.poll(ctx, "20 ringing attempts up", 2*time.Minute, func(ctx context.Context) (bool, error) {
		att, err := d.allAttempts(ctx, d.c1, id)
		if err != nil {
			return false, err
		}
		dialing := 0
		for _, a := range att {
			if a.State == api.CampaignAttemptStateDIALING {
				dialing++
			}
		}
		if dialing != 20 {
			return false, nil
		}
		sim, err := d.simulator(ctx)
		if err != nil {
			return false, err
		}
		ring := 0
		for _, dlg := range sim.Dialogs {
			if numberIn(dlg.Number, nums) && dlg.Final == nil {
				ring++
			}
		}
		return ring == 20, nil
	})
	if err != nil {
		return err
	}
	if err := d.ask(ctx, "kill-aicc"); err != nil {
		return err
	}
	// Pause and Resume its campaign through the surviving instance.
	if _, err := d.moveCampaign(ctx, d.c2, id, "pause"); err != nil {
		return fmt.Errorf("pause through instance 2 after the kill: %w", err)
	}
	if cam, err := d.waitCampaign(ctx, d.c2, id, 30*time.Second, func(c api.Campaign) bool { return c.Status == api.CampaignStatusPAUSED }); err != nil {
		return err
	} else if cam.Status != api.CampaignStatusPAUSED {
		return fmt.Errorf("campaign status after Pause %s", cam.Status)
	}
	if _, err := d.moveCampaign(ctx, d.c2, id, "resume"); err != nil {
		return fmt.Errorf("resume through instance 2 after the kill: %w", err)
	}
	d.writeOwners([][2]string{{id, "sw2"}})

	// Wait for the sweep to settle all 20 lost attempts within the sweep
	// bound plus one SafetyScan; measure from each attempt's startedAt.
	const ringSec = 5
	// dialer.MaxCallDuration = AICC_BOT_MAX_CALL_DURATION + MaxCallDurationGrace
	// = 60s + 60s; the bound is ring + MaxCallDuration + BackstopMargin (30s).
	const bound = time.Duration(ringSec)*time.Second + 120*time.Second + 30*time.Second
	allowed := bound + d.cfg.SafetyScan + 10*time.Second
	settleDeadline := time.Now().Add(allowed + 2*time.Minute)
	var lost []api.CampaignAttempt
	var settleTimes []float64
	for {
		att, err := d.allAttempts(ctx, d.c2, id)
		if err != nil {
			return err
		}
		unknown := 0
		for _, a := range att {
			if a.State == attemptFinished && a.Outcome != nil && *a.Outcome == api.CampaignOutcomeUNKNOWN {
				unknown++
			}
		}
		if unknown >= 20 {
			lost = att
			break
		}
		if time.Now().After(settleDeadline) {
			return fmt.Errorf("only %d of 20 lost attempts settled UNKNOWN within %s", unknown, allowed)
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	unknownCount := 0
	worst := time.Duration(0)
	var earliest time.Time
	for _, a := range lost {
		if a.Outcome == nil || *a.Outcome != api.CampaignOutcomeUNKNOWN {
			continue
		}
		unknownCount++
		if a.FinishedAt == nil {
			return fmt.Errorf("settled UNKNOWN attempt %s has no finishedAt", a.CallID)
		}
		took := a.FinishedAt.Sub(a.StartedAt)
		if took > worst {
			worst = took
		}
		if earliest.IsZero() || a.StartedAt.Before(earliest) {
			earliest = a.StartedAt
		}
		settleTimes = append(settleTimes, took.Seconds())
	}
	sort.Float64s(settleTimes)
	d.chk.That(unknownCount == 20, "the sweep settled all 20 lost attempts as UNKNOWN (%d)", unknownCount)
	d.chk.That(worst <= allowed,
		"each lost attempt settled within ring + MaxCallDuration + BackstopMargin + one SafetyScan (%s + %s = %s): worst measured %s from started_at",
		bound, d.cfg.SafetyScan, allowed, worst)
	d.rep.Data["lostAttemptSettleSec"] = map[string]any{
		"min": settleTimes[0], "median": settleTimes[len(settleTimes)/2], "max": settleTimes[len(settleTimes)-1],
		"boundSec": bound.Seconds(), "boundPlusScanSec": allowed.Seconds(),
	}
	d.logf("lost attempts settled: min %.1fs median %.1fs max %.1fs (bound %.0fs + one scan %.0fs = %.0fs)",
		settleTimes[0], settleTimes[len(settleTimes)/2], settleTimes[len(settleTimes)-1],
		bound.Seconds(), d.cfg.SafetyScan.Seconds(), allowed.Seconds())

	// Wait for the retry, then the campaign's completion.
	var completed api.Campaign
	completeDeadline := time.Now().Add(5 * time.Minute)
	for {
		cam, err := d.getCampaign(ctx, d.c2, id)
		if err != nil {
			return err
		}
		if cam.Status == api.CampaignStatusCOMPLETED {
			completed = cam
			break
		}
		if time.Now().After(completeDeadline) {
			return fmt.Errorf("the retried campaign did not complete within 5m (status %s, activity %s)", cam.Status, actStr(cam.Activity))
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	d.chk.That(completed.Status == api.CampaignStatusCOMPLETED, "the campaign reached COMPLETED after the lost attempts were retried")
	final, err := d.allAttempts(ctx, d.c2, id)
	if err != nil {
		return err
	}
	retried := 0
	retryEarly := 0
	for _, a := range final {
		if a.Outcome != nil && *a.Outcome == api.CampaignOutcomeANSWERED {
			retried++
		}
	}
	contacts, err := d.allContacts(ctx, d.c2, id)
	if err != nil {
		return err
	}
	for _, ct := range contacts {
		if ct.Attempts != 2 || ct.Status != api.CampaignContactStatusDONE {
			d.chk.That(false, "contact %s after UNKNOWN retry: attempts %d status %s, want 2 DONE", ct.Number, ct.Attempts, ct.Status)
		}
		if ct.NextAttemptAt != nil {
			retryEarly++
		}
	}
	d.chk.That(retried == 20, "the 20 UNKNOWN-contacted numbers were retried and answered (%d answered attempts)", retried)
	d.chk.That(len(contacts) == 20 && retryEarly == 0, "all 20 contacts ended DONE with 2 attempts and no retry time (%d contacts, %d still scheduled)", len(contacts), retryEarly)
	// UNKNOWN counts toward maxAttempts (2), and the successful retry waited
	// out the 60 s interval: check the second attempt is not before the
	// first attempt's finish plus the interval (on the API's timestamps).
	retryIntervals := 0
	byContact := map[string][]api.CampaignAttempt{}
	for _, a := range final {
		byContact[a.ContactID.String()] = append(byContact[a.ContactID.String()], a)
	}
	for _, list := range byContact {
		if len(list) != 2 {
			continue
		}
		sortAttempts(list)
		if list[0].Outcome != nil && *list[0].Outcome == api.CampaignOutcomeUNKNOWN &&
			list[0].FinishedAt != nil && list[1].StartedAt.Before(list[0].FinishedAt.Add(60*time.Second-5*time.Second)) {
			retryIntervals++
		}
	}
	d.chk.That(retryIntervals == 0, "no UNKNOWN retry started before the 60 s interval had passed (%d did)", retryIntervals)
	return nil
}

// ---- Breaker ----

func (d *multiDriver) caseBreaker(ctx context.Context) error {
	composeJSON, err := os.ReadFile(d.cfg.ComposeConfig)
	if err != nil {
		return err
	}
	rawBreaker, err := appSetting(composeJSON, "AICC_CARRIER_REFUSAL_BREAKER_COUNT")
	if err != nil {
		return err
	}
	if rawBreaker != "3" {
		return fmt.Errorf("the breaker case needs AICC_CARRIER_REFUSAL_BREAKER_COUNT=3, got %q", rawBreaker)
	}
	did, err := d.createFlowAndDID(ctx, d.c1, "breaker")
	if err != nil {
		return err
	}
	camp, err := d.createCampaign(ctx, d.c1, did.ID, "e2e multi breaker", "Asia/Shanghai", "86", 1, 5, multiRetryPolicy())
	if err != nil {
		return err
	}
	id := camp.ID.String()
	d.writeOwners([][2]string{{id, "sw2"}})
	var numbers []string
	for i := 20; i < 30; i++ {
		numbers = append(numbers, fmt.Sprintf("+86139000000%02d", i))
	}
	rows := make([]api.CampaignContactRow, len(numbers))
	for i, n := range numbers {
		rows[i] = api.CampaignContactRow{Number: n}
	}
	if imp, err := d.importRows(ctx, d.c1, id, rows); err != nil {
		return err
	} else if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
		return fmt.Errorf("breaker import: %d imported, %d duplicated, %d rejected", imp.Imported, imp.Duplicates, imp.Rejected)
	}
	if _, err := d.moveCampaign(ctx, d.c1, id, "start"); err != nil {
		return err
	}
	if _, err := d.waitCampaign(ctx, d.c1, id, 2*time.Minute, func(c api.Campaign) bool {
		return c.Status == api.CampaignStatusPAUSED
	}); err != nil {
		return err
	}
	paused, err := d.getCampaign(ctx, d.c1, id)
	if err != nil {
		return err
	}
	d.chk.That(paused.Status == api.CampaignStatusPAUSED && deref(campaignPauseReason(paused)) == "CARRIER_REFUSED_NUMBERS",
		"the carrier-refusal breaker paused the campaign as CARRIER_REFUSED_NUMBERS (%s, %s)", paused.Status, deref(campaignPauseReason(paused)))
	preAttempts, err := d.allAttempts(ctx, d.c1, id)
	if err != nil {
		return err
	}
	preSim, err := d.simulator(ctx)
	if err != nil {
		return err
	}
	baseline := 0
	baselineIDs := map[string]bool{}
	for _, dlg := range preSim.Dialogs {
		if numberIn(dlg.Number, numbers) {
			baselineIDs[dlg.CallID] = true
			baseline++
		}
	}
	preRefused := 0
	for _, a := range preAttempts {
		if a.Outcome != nil && *a.Outcome == api.CampaignOutcomeINVALIDNUMBER {
			preRefused++
		}
	}
	d.chk.That(preRefused == 3 && baseline == 3,
		"the first 3 numbers were refused before the pause (%d INVALID_NUMBER attempts, %d simulator dialogs)", preRefused, baseline)

	if _, err := d.moveCampaign(ctx, d.c2, id, "resume"); err != nil {
		return fmt.Errorf("resume through instance 2: %w", err)
	}
	resumedAt := time.Now()
	if _, err := d.waitCampaign(ctx, d.c2, id, 2*time.Minute, func(c api.Campaign) bool {
		return c.Status == api.CampaignStatusCOMPLETED
	}); err != nil {
		return err
	}
	// Watch for at least two SafetyScan periods: instance 2 dials, instance 1
	// sends no INVITE for the campaign.
	watch := 2*d.cfg.SafetyScan + 5*time.Second
	var newFrom1, newFrom2 int
	for time.Since(resumedAt) < watch {
		sim, err := d.simulator(ctx)
		if err != nil {
			return err
		}
		from1, from2 := 0, 0
		for _, dlg := range sim.Dialogs {
			if !numberIn(dlg.Number, numbers) || baselineIDs[dlg.CallID] {
				continue
			}
			if dialogRemoteHost(dlg) == d.cfg.Switch1IP {
				from1++
			} else if dialogRemoteHost(dlg) == d.cfg.Switch2IP {
				from2++
			}
		}
		newFrom1, newFrom2 = from1, from2
		if from1 > 0 {
			break
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	d.chk.That(newFrom2 > 0, "instance 2 dialled the resumed campaign: %d INVITE(s) from .15", newFrom2)
	d.chk.That(newFrom1 == 0, "over at least two SafetyScan periods (%s) instance 1 sent no INVITE for the campaign (%d from .11)", watch, newFrom1)
	final, err := d.allAttempts(ctx, d.c2, id)
	if err != nil {
		return err
	}
	answered := 0
	for _, a := range final {
		if a.Outcome != nil && *a.Outcome == api.CampaignOutcomeANSWERED {
			answered++
		}
	}
	d.chk.That(answered == 10, "the resumed campaign answered its 10 contacts (%d ANSWERED attempts)", answered)
	d.rep.Data["resumedInvitesSwitch2"] = newFrom2
	d.rep.Data["resumedInvitesSwitch1"] = newFrom1
	d.rep.Data["watchedSec"] = watch.Seconds()
	return nil
}

func campaignPauseReason(c api.Campaign) *api.CampaignPauseReason { return c.PauseReason }

// ---- Turning ids on ----

func (d *multiDriver) caseTurningIDsOn(ctx context.Context) error {
	did, err := d.createFlowAndDID(ctx, d.c1, "turning")
	if err != nil {
		return err
	}
	camp, err := d.createCampaign(ctx, d.c1, did.ID, "e2e multi turning ids", "America/New_York", "1", 1, 5, multiRetryPolicy())
	if err != nil {
		return err
	}
	id := camp.ID.String()
	d.writeFile("campaign_id", id)
	_, _, ringOut := multiCampaignDedicated()
	numbers := append([]string(nil), ringOut[:3]...)
	rows := make([]api.CampaignContactRow, len(numbers))
	for i, n := range numbers {
		rows[i] = api.CampaignContactRow{Number: n}
	}
	if imp, err := d.importRows(ctx, d.c1, id, rows); err != nil {
		return err
	} else if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
		return fmt.Errorf("turning-ids import: %d imported, %d duplicated, %d rejected", imp.Imported, imp.Duplicates, imp.Rejected)
	}
	if _, err := d.moveCampaign(ctx, d.c1, id, "start"); err != nil {
		return err
	}
	// Wait until the no-id instance wrote the campaign row as RUNNING; then
	// let e2e.sh verify it has no owner, stop it and start both with ids.
	if _, err := d.waitCampaign(ctx, d.c1, id, 30*time.Second, func(c api.Campaign) bool { return c.Status == api.CampaignStatusRUNNING }); err != nil {
		return err
	}
	if err := d.ask(ctx, "stop-aicc-start-both"); err != nil {
		return err
	}
	if err := d.login(ctx, 2); err != nil {
		return err
	}
	if err := d.login(ctx, 1); err != nil {
		return err
	}
	// At least two SafetyScan periods with both ids running: no INVITE for the
	// campaign may arrive from either instance.
	baseSim, err := d.simulator(ctx)
	if err != nil {
		return err
	}
	baseline := 0
	baselineIDs := map[string]bool{}
	for _, dlg := range baseSim.Dialogs {
		if numberIn(dlg.Number, numbers) {
			baselineIDs[dlg.CallID] = true
			baseline++
		}
	}
	watch := 2*d.cfg.SafetyScan + 5*time.Second
	startWatch := time.Now()
	sawInvite := 0
	for time.Since(startWatch) < watch {
		sim, err := d.simulator(ctx)
		if err != nil {
			return err
		}
		count := 0
		for _, dlg := range sim.Dialogs {
			if numberIn(dlg.Number, numbers) {
				count++
			}
		}
		if count > baseline {
			sawInvite = count - baseline
			break
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	d.chk.That(sawInvite == 0, "with both instances running with ids, neither sent an INVITE for the ownerless campaign over %s (%d arrived)", watch, sawInvite)
	if _, err := d.moveCampaign(ctx, d.c1, id, "pause"); err != nil {
		return fmt.Errorf("pause through instance 1: %w", err)
	}
	if _, err := d.waitCampaign(ctx, d.c1, id, 30*time.Second, func(c api.Campaign) bool { return c.Status == api.CampaignStatusPAUSED }); err != nil {
		return err
	}
	if _, err := d.moveCampaign(ctx, d.c1, id, "resume"); err != nil {
		return fmt.Errorf("resume through instance 1: %w", err)
	}
	// Wait for a new INVITE for the campaign, from instance 1's switch.
	deadline := time.Now().Add(2 * time.Minute)
	var after []calleesim.DialogRecord
	for {
		sim, err := d.simulator(ctx)
		if err != nil {
			return err
		}
		after = after[:0]
		for _, dlg := range sim.Dialogs {
			if numberIn(dlg.Number, numbers) && !baselineIDs[dlg.CallID] {
				after = append(after, dlg)
			}
		}
		if len(after) > 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no INVITE for the campaign after Pause and Resume through instance 1 within 2m")
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	newDialogs := after
	from1, from2 := 0, 0
	for _, dlg := range newDialogs {
		switch dialogRemoteHost(dlg) {
		case d.cfg.Switch1IP:
			from1++
		case d.cfg.Switch2IP:
			from2++
		}
	}
	d.chk.That(len(newDialogs) > 0 && from1 == len(newDialogs) && from2 == 0,
		"after Pause and Resume through instance 1 the campaign's %d new INVITE(s) came from .11 and none from .15 (%d from .11, %d from .15)",
		len(newDialogs), from1, from2)
	d.writeOwners([][2]string{{id, "sw1"}})
	d.rep.Data["ownerlessInvites"] = sawInvite
	d.rep.Data["resumedInvitesSwitch1"] = from1
	d.rep.Data["watchedSec"] = watch.Seconds()
	// Stop the campaign cleanly; the last ringing attempt may remain DIALING
	// on its switch until its ring timeout, which does not touch the owner.
	_, _ = d.moveCampaign(ctx, d.c1, id, "cancel")
	return nil
}
