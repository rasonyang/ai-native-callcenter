// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// rawAttempt writes a finished attempt as if the dialer had placed it then.
func rawAttempt(t *testing.T, st *Store, c campaign.Campaign, ct campaign.Contact, outcome campaign.Outcome, at time.Time) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(),
		`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id,
		     state, outcome, is_touched, started_at, finished_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'FINISHED', $7, $8, $9, $9)`,
		uuid.Must(uuid.NewV7()), c.ID, ct.ID, ct.Number, uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()),
		string(outcome), campaign.IsTouched(outcome), at); err != nil {
		t.Fatal(err)
	}
}

func adHocCDR(t *testing.T, st *Store, to, callType string, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if err := st.Ledger().InsertCDR(context.Background(), CDR{
		CallID: id, StartedAt: at, EndedAt: at.Add(time.Minute), CallType: callType,
		FromNumber: "95099", ToNumber: to, DID: "95099", Status: CDRStatusNoAnswer,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// The count reads a campaign's attempts in flight or that spent a budget, from
// every campaign, and the ad-hoc outbound calls whose canonical callee is the
// number; it starts at the day start, and a listed number has no dials.
func TestDialsTodayCountsWhatTheCapCounts(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	st := e.st
	st.DefaultCountryCode = "86"
	a, actts := e.campaign(t, "A", "71", 4, nil)
	b, bcts := e.campaign(t, "B", "71", 4, nil)
	_ = a
	now := ny(t, "2026-06-01 15:00")
	dayStart := ny(t, "2026-06-01 00:00")

	// Contact 0: every kind of attempt that counts, one that does not, and one
	// from before the day. Written for both campaigns' contacts of one number.
	n0 := actts[0].Number
	rawAttempt(t, st, a, actts[0], campaign.OutcomeNoAnswer, ny(t, "2026-06-01 08:00"))
	rawAttempt(t, st, b, bcts[0], campaign.OutcomeTransient, ny(t, "2026-06-01 09:00"))
	rawAttempt(t, st, b, bcts[0], campaign.OutcomeOriginateFailed, ny(t, "2026-06-01 10:00"))
	rawAttempt(t, st, b, bcts[0], campaign.OutcomeDNCSkipped, ny(t, "2026-06-01 11:00"))
	rawAttempt(t, st, b, bcts[0], campaign.OutcomeInvalidNumber, ny(t, "2026-06-01 12:00"))
	rawAttempt(t, st, b, bcts[0], campaign.OutcomeNoAnswer, ny(t, "2026-05-31 23:59"))
	// An attempt in flight counts.
	n1 := actts[1].Number
	if _, err := e.attempts.Begin(ctx, actts[1].ID, ny(t, "2026-06-01 14:00")); err != nil {
		t.Fatal(err)
	}
	// An ad-hoc outbound call in the national form counts; an inbound call, a
	// call of yesterday and a call to a number that does not canonicalise do not.
	n2 := actts[2].Number // +86 13 71 0000002 -> national "13710000002"
	adHocCDR(t, st, n2[3:], "OUTBOUND", ny(t, "2026-06-01 09:30"))
	adHocCDR(t, st, n2, "OUTBOUND", ny(t, "2026-06-01 09:40"))
	adHocCDR(t, st, n2, "INBOUND", ny(t, "2026-06-01 09:50"))
	adHocCDR(t, st, n2, "OUTBOUND", ny(t, "2026-05-31 09:50"))
	adHocCDR(t, st, "95001", "OUTBOUND", ny(t, "2026-06-01 09:50"))
	// A campaign call's CDR is the attempt, not a second dial.
	n3 := actts[3].Number
	call, err := e.attempts.Begin(ctx, bcts[3].ID, ny(t, "2026-06-01 13:00"))
	if err != nil {
		t.Fatal(err)
	}
	callCDR := cdrOf(call.CallID, "NO_ANSWER", CDRStatusNoAnswer, false, ny(t, "2026-06-01 13:00"), ny(t, "2026-06-01 13:01"))
	callCDR.ToNumber = n3[3:]
	if err := e.ledger.InsertCDR(ctx, callCDR); err != nil {
		t.Fatal(err)
	}
	// A listed number is not counted at all.
	if _, _, err := st.TestNumbers().Add(ctx, n0, "", nil); err != nil {
		t.Fatal(err)
	}

	got, err := st.Dialer().DialsToday(ctx,
		[]string{n0, n1, n2, n3, "+8613999999999"},
		[]time.Time{dayStart, dayStart, dayStart, dayStart, dayStart}, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{0, 1, 2, 1, 0}; !equalInts(got, want) {
		t.Errorf("dials today = %v, want %v (listed, in flight, ad-hoc x2, a campaign call once, none)", got, want)
	}

	// Taken off the list the number's attempts count: the two campaigns' touches
	// and the system failures, but not the skip, the bad number or yesterday.
	if err := st.TestNumbers().Remove(ctx, n0); err != nil {
		t.Fatal(err)
	}
	got, err = st.Dialer().DialsToday(ctx, []string{n0}, []time.Time{dayStart}, now)
	if err != nil || len(got) != 1 || got[0] != 3 {
		t.Errorf("dials today after removal = %v (%v), want 3", got, err)
	}
	// The day start decides: from 08:30 only the later attempts count.
	got, _ = st.Dialer().DialsToday(ctx, []string{n0}, []time.Time{ny(t, "2026-06-01 08:30")}, now)
	if len(got) != 1 || got[0] != 2 {
		t.Errorf("dials since 08:30 = %v, want 2", got)
	}
	// ... and the clock bounds it above.
	got, _ = st.Dialer().DialsToday(ctx, []string{n0}, []time.Time{dayStart}, ny(t, "2026-06-01 08:30"))
	if len(got) != 1 || got[0] != 1 {
		t.Errorf("dials by 08:30 = %v, want 1", got)
	}
}

// A line's refusal never reached a phone, so it is no dial of the number for
// the cap; a TRANSIENT, which may have, still is. The rest of the rule is the
// test above.
func TestALineRefusalTodayIsNoDialForTheCap(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	st := e.st
	a, cts := e.campaign(t, "line", "72", 2, nil)
	now := ny(t, "2026-06-01 15:00")
	dayStart := ny(t, "2026-06-01 00:00")

	refused, transient := cts[0].Number, cts[1].Number
	for _, at := range []string{"2026-06-01 09:00", "2026-06-01 09:05", "2026-06-01 09:20"} {
		rawAttempt(t, st, a, cts[0], campaign.OutcomeLineRejected, ny(t, at))
	}
	rawAttempt(t, st, a, cts[1], campaign.OutcomeTransient, ny(t, "2026-06-01 09:00"))
	rawAttempt(t, st, a, cts[1], campaign.OutcomeLineRejected, ny(t, "2026-06-01 09:05"))

	got, err := st.Dialer().DialsToday(ctx, []string{refused, transient}, []time.Time{dayStart, dayStart}, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{0, 1}; !equalInts(got, want) {
		t.Errorf("dials today = %v, want %v (three line refusals; a TRANSIENT and a line refusal)", got, want)
	}

	// An attempt in flight counts whatever it comes to.
	if _, err := st.Pool.Exec(ctx, `UPDATE campaign_contacts SET status = 'ACTIVE', next_attempt_at = NULL WHERE id = $1`, cts[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.attempts.Begin(ctx, cts[0].ID, ny(t, "2026-06-01 14:00")); err != nil {
		t.Fatal(err)
	}
	got, err = st.Dialer().DialsToday(ctx, []string{refused}, []time.Time{dayStart}, now)
	if err != nil || len(got) != 1 || got[0] != 1 {
		t.Errorf("dials today with one in flight = %v (%v), want 1", got, err)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Each write of a due time leaves exactly one mark or none.
func TestEachDeferralLeavesOneMarkAndClearsTheOther(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, cts := e.campaign(t, "A", "72", 1, nil)
	d := e.st.Dialer()
	id := cts[0].ID
	marks := func() (capHeld, freqHeld bool) {
		t.Helper()
		if err := e.st.Pool.QueryRow(ctx, `SELECT is_daily_cap_held, is_frequency_held FROM campaign_contacts WHERE id = $1`, id).Scan(&capHeld, &freqHeld); err != nil {
			t.Fatal(err)
		}
		return
	}
	at := time.Now().Add(time.Hour)
	steps := []struct {
		hold     campaign.HoldKind
		wantCap  bool
		wantFreq bool
	}{
		{campaign.HoldDailyCap, true, false},
		{campaign.HoldFrequency, false, true},
		{campaign.HoldDailyCap, true, false},
		{campaign.HoldNone, false, false},
		{campaign.HoldFrequency, false, true},
		{campaign.HoldNone, false, false},
	}
	for i, s := range steps {
		at = at.Add(time.Hour)
		if err := d.Defer(ctx, []uuid.UUID{id}, []time.Time{at}, s.hold); err != nil {
			t.Fatal(err)
		}
		if capHeld, freqHeld := marks(); capHeld != s.wantCap || freqHeld != s.wantFreq {
			t.Errorf("step %d (%q): marks cap=%v frequency=%v, want %v/%v", i, s.hold, capHeld, freqHeld, s.wantCap, s.wantFreq)
		}
	}
	// A contact carries at most one mark.
	if _, err := e.st.Pool.Exec(ctx, `UPDATE campaign_contacts SET is_daily_cap_held = true, is_frequency_held = true WHERE id = $1`, id); err == nil {
		t.Error("the table accepted a contact with both marks")
	}

	// The claim clears the cap's mark, and so does the settle.
	if err := d.Defer(ctx, []uuid.UUID{id}, []time.Time{at.Add(time.Hour)}, campaign.HoldDailyCap); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Pool.Exec(ctx, `UPDATE campaign_contacts SET next_attempt_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	att, err := e.attempts.Begin(ctx, id, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if capHeld, _ := marks(); capHeld {
		t.Error("the claim left the cap's mark")
	}
	if _, err := e.st.Pool.Exec(ctx, `UPDATE campaign_contacts SET is_daily_cap_held = true WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.attempts.Finish(ctx, att.CallID, campaign.Ending{
		Outcome: campaign.OutcomeNoAnswer, HangupCause: "NO_ANSWER", EndedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if capHeld, _ := marks(); capHeld {
		t.Error("the settle left the cap's mark")
	}
	_ = c
}

// liftHeldAt lifts every contact HeldOnTestNumbers lists at now to the due time
// at, as the dialer does for the contacts its schedule and retry times put
// there, and returns how many it lifted.
func liftHeldAt(t *testing.T, d *DialerStore, now, at time.Time) int {
	t.Helper()
	held, err := d.HeldOnTestNumbers(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	ats := make([]time.Time, len(held))
	for i := range ats {
		ats[i] = at
	}
	n, err := d.RearmHeld(context.Background(), held, ats)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The re-arm for a number that joined the list of test numbers lists the
// contacts carrying either mark on a listed number of a RUNNING campaign, due
// later than now, whose number nobody is dialling, and nothing else. It writes
// each judged due time and clears the mark only where the row is still what
// was judged and the guards still hold; the retry time is never written
// (#846).
func TestHeldOnTestNumbersAndRearmHeldLiftEitherMarkOnAListedNumberOnly(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	a, cts := e.campaign(t, "A", "73", 6, nil)
	d := e.st.Dialer()
	now := time.Now().Truncate(time.Microsecond)
	later := now.Add(6 * time.Hour)
	retry := now.Add(time.Hour)
	past := now.Add(-time.Minute)
	set := func(id uuid.UUID, next, retry *time.Time, capHeld, freqHeld bool) {
		t.Helper()
		if _, err := e.st.Pool.Exec(ctx,
			`UPDATE campaign_contacts SET next_attempt_at = $2, retry_at = $3, is_daily_cap_held = $4, is_frequency_held = $5 WHERE id = $1`,
			id, next, retry, capHeld, freqHeld); err != nil {
			t.Fatal(err)
		}
	}
	capHeld, freqHeld, unmarked, notListed, pastDue, dialledElsewhere := cts[0], cts[1], cts[2], cts[3], cts[4], cts[5]
	set(capHeld.ID, &later, &retry, true, false)
	set(freqHeld.ID, &later, nil, false, true)
	set(unmarked.ID, &later, &retry, false, false)
	set(notListed.ID, &later, &retry, true, false)
	set(pastDue.ID, &past, &retry, true, false)
	set(dialledElsewhere.ID, &later, &retry, true, false)
	// Campaign B dials the last number now.
	_, others := e.campaign(t, "B", "73", 6, nil)
	if _, err := e.attempts.Begin(ctx, others[5].ID, now); err != nil {
		t.Fatal(err)
	}
	// A paused campaign's held contact on a listed number.
	p, pcts := e.campaign(t, "P", "77", 1, nil)
	set(pcts[0].ID, &later, &retry, true, false)
	if _, err := e.cs.Pause(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, ct := range []campaign.Contact{capHeld, freqHeld, unmarked, pastDue, dialledElsewhere, pcts[0]} {
		if _, _, err := e.st.TestNumbers().Add(ctx, ct.Number, "", nil); err != nil {
			t.Fatal(err)
		}
	}

	held, err := d.HeldOnTestNumbers(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 2 || held[0].ContactID != capHeld.ID || held[1].ContactID != freqHeld.ID {
		t.Fatalf("listed %+v, want the cap-held and the frequency-held contacts, in id order", held)
	}
	if w := held[0]; w.CampaignID != a.ID || !w.NextAttemptAt.Equal(later) || !sameTime(w.RetryAt, retry) {
		t.Errorf("cap-held: %+v, want campaign %s, due %v, retry %v", w, a.ID, later, retry)
	}
	if w := held[1]; w.CampaignID != a.ID || !w.NextAttemptAt.Equal(later) || w.RetryAt != nil {
		t.Errorf("frequency-held: %+v, want due %v and no retry time", w, later)
	}

	// The two listed are lifted; the others, judged as if they had been, are not.
	judgedAs := func(ct campaign.Contact) campaign.Waiting {
		return campaign.Waiting{ContactID: ct.ID, CampaignID: ct.CampaignID, NextAttemptAt: later, RetryAt: &retry}
	}
	judged := append(append([]campaign.Waiting{}, held...), judgedAs(notListed), judgedAs(dialledElsewhere), judgedAs(pcts[0]))
	ats := []time.Time{retry, now, now, now, now}
	lifted, err := d.RearmHeld(ctx, judged, ats)
	if err != nil {
		t.Fatal(err)
	}
	if lifted != 2 {
		t.Errorf("lifted %d, want 2", lifted)
	}
	if got := readContactTimes(t, e.st, capHeld.ID); !sameTime(got.next, retry) || !sameTime(got.retry, retry) || got.capHeld || got.freqHeld {
		t.Errorf("cap-held: %+v, want due at its retry time, unmarked, the retry time kept", got)
	}
	if got := readContactTimes(t, e.st, freqHeld.ID); !sameTime(got.next, now) || got.retry != nil || got.capHeld || got.freqHeld {
		t.Errorf("frequency-held: %+v, want due now, unmarked, still no retry time", got)
	}
	for name, ct := range map[string]campaign.Contact{
		"not listed": notListed, "dialled elsewhere": dialledElsewhere, "paused campaign": pcts[0],
	} {
		if got := readContactTimes(t, e.st, ct.ID); !sameTime(got.next, later) || !got.capHeld {
			t.Errorf("%s: %+v, want it kept held until %v", name, got, later)
		}
	}
	if got := readContactTimes(t, e.st, unmarked.ID); !sameTime(got.next, later) || got.capHeld || got.freqHeld {
		t.Errorf("unmarked: %+v, want %v kept", got, later)
	}
	if got := readContactTimes(t, e.st, pastDue.ID); !sameTime(got.next, past) || !got.capHeld {
		t.Errorf("already due: %+v, want it left as it was", got)
	}

	// A judgement the rows have moved on from lands nowhere.
	if lifted, err := d.RearmHeld(ctx, held, []time.Time{now, now}); err != nil || lifted != 0 {
		t.Errorf("a stale judgement lifted %d (%v), want 0", lifted, err)
	}
	if got := readContactTimes(t, e.st, capHeld.ID); !sameTime(got.next, retry) {
		t.Errorf("cap-held after a stale judgement: due %v, want %v kept", got.next, retry)
	}
	if _, err := d.RearmHeld(ctx, held, nil); err == nil {
		t.Error("RearmHeld took lists of different lengths")
	}
}

// The ledger writes the canonical callee of an outbound call, and a revised
// row rewrites it.
func TestTheLedgerWritesTheCanonicalCalleeOfAnOutboundCall(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	e.st.DefaultCountryCode = "86"
	l := e.st.Ledger()
	read := func(id uuid.UUID) *string {
		t.Helper()
		var v *string
		if err := e.st.Pool.QueryRow(ctx, `SELECT to_number_e164 FROM cdrs WHERE call_id = $1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	national := adHocCDR(t, e.st, "13800138000", "OUTBOUND", ny(t, "2026-06-01 09:00"))
	if v := read(national); v == nil || *v != "+8613800138000" {
		t.Errorf("national callee: %v, want +8613800138000", v)
	}
	if v := read(adHocCDR(t, e.st, "+442071838750", "OUTBOUND", ny(t, "2026-06-01 09:00"))); v == nil || *v != "+442071838750" {
		t.Errorf("E.164 callee: %v", v)
	}
	if v := read(adHocCDR(t, e.st, "95001", "OUTBOUND", ny(t, "2026-06-01 09:00"))); v != nil {
		t.Errorf("an extension-like callee got %q, want NULL", *v)
	}
	if v := read(adHocCDR(t, e.st, "13800138000", "INBOUND", ny(t, "2026-06-01 09:00"))); v != nil {
		t.Errorf("an inbound call got %q, want NULL", *v)
	}

	// A later ending of the same call replaces the row, and its callee with it.
	revised := CDR{
		CallID: national, StartedAt: ny(t, "2026-06-01 09:00"), EndedAt: ny(t, "2026-06-01 09:10"), CallType: "OUTBOUND",
		FromNumber: "95099", ToNumber: "13900139000", DID: "95099", Status: CDRStatusAnswered,
	}
	if err := l.InsertCDR(ctx, revised); err != nil {
		t.Fatal(err)
	}
	if v := read(national); v == nil || *v != "+8613900139000" {
		t.Errorf("revised callee: %v, want +8613900139000", v)
	}
}
