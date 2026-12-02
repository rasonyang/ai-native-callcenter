// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The totals of a filter count the recordings still stored of the calls it
// selects: a call with two counts two, a call whose recording retention deleted
// counts none although cdrs.has_recording is still true, and the count is the
// whole filter's whatever page is asked for.
//
// Needs a real server (AICC_TEST_DATABASE_URL).
func TestTheCDRTotalsCountTheStoredRecordingsOfTheFilter(t *testing.T) {
	ledger, _, _ := workspaceStore(t)
	ctx := context.Background()
	ids, shanghai := seedExportCalls(t, ledger)

	book := func(no int, key string, size int64) Recording {
		t.Helper()
		rec, err := ledger.InsertRecording(ctx, Recording{CallID: ids[no], Backend: "S3", Bucket: "aicc",
			ObjectKey: key, SizeBytes: size, DurationSec: 10})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	book(2, "a.wav", 1000)
	book(7, "b.wav", 2000)
	book(7, "c.wav", 4000)
	gone := book(6, "d.wav", 8000)
	book(8, "after.wav", 16000) // outside December
	for _, no := range []int{2, 6, 7, 8} {
		if err := ledger.MarkRecorded(ctx, ids[no]); err != nil {
			t.Fatal(err)
		}
	}
	if err := ledger.MarkRecordingDeleted(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}

	december := CDRFilter{From: time.Date(2026, 12, 1, 0, 0, 0, 0, shanghai), To: time.Date(2027, 1, 1, 0, 0, 0, 0, shanghai)}
	totals, err := ledger.CountCDRs(ctx, december)
	if err != nil {
		t.Fatal(err)
	}
	if totals.Total != 6 || totals.RecordingCount != 3 || totals.RecordingBytes != 7000 {
		t.Errorf("totals = %+v, want 6 calls, 3 recordings, 7000 bytes", totals)
	}
	page, err := ledger.ListCDRs(ctx, CDRFilter{From: december.From, To: december.To, Limit: 1, Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.CDRTotals != totals {
		t.Errorf("a page of one: %d items, totals %+v, want the whole filter's %+v", len(page.Items), page.CDRTotals, totals)
	}
	answered := december
	answered.Status = CDRStatusAnswered
	if got, _ := ledger.CountCDRs(ctx, answered); got.RecordingCount != 3 {
		t.Errorf("answered: %+v", got)
	}
	minBill := 100
	answered.BillSecMin = &minBill
	if got, _ := ledger.CountCDRs(ctx, answered); got.RecordingCount != 2 || got.RecordingBytes != 6000 {
		t.Errorf("answered and billSecMin 100: %+v, want the two recordings of call 7", got)
	}
	recs, err := ledger.LiveRecordingsOf(ctx, []uuid.UUID{ids[7], ids[6], ids[2]})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("LiveRecordingsOf returned %d recordings, want 3 (the deleted one is not live)", len(recs))
	}
	for i := 1; i < len(recs); i++ {
		if recs[i].CallID == ids[7] && recs[i-1].CallID == ids[7] && recs[i-1].ObjectKey != "b.wav" {
			t.Errorf("a call's recordings are not oldest first: %v", recs)
		}
	}
}
