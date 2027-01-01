// SPDX-License-Identifier: Apache-2.0

package httpapi

// Without a window the reports cover today in AICC_TIME_ZONE, not in the zone
// of the host or of the database, and the daily report names that zone (#1216).

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

func TestTheReportsDefaultToTodayInTheDeploymentsZone(t *testing.T) {
	f, zone := shanghaiReportFixture(t)
	admin := f.seedAdmin()
	// 00:30 on 31 December in Shanghai: still the 30th in UTC.
	f.srv.now = func() time.Time { return time.Date(2026, 12, 30, 16, 30, 0, 0, time.UTC) }
	queue := uuid.Must(uuid.NewV7())
	for _, at := range []time.Time{
		time.Date(2026, 12, 30, 23, 59, 59, 0, zone), // yesterday there, today in UTC
		time.Date(2026, 12, 31, 0, 0, 0, 0, zone),
		time.Date(2026, 12, 31, 8, 1, 0, 0, zone),
		time.Date(2027, 1, 1, 0, 0, 0, 0, zone), // tomorrow
	} {
		if err := f.st.Ledger().InsertCDR(context.Background(), store.CDR{
			CallID: uuid.Must(uuid.NewV7()), StartedAt: at, EndedAt: at.Add(time.Minute), QueueID: &queue,
			CallType: "INBOUND", Status: "NO_ANSWER", FromNumber: "+12015550100", ToNumber: "95099",
			HangupCause: "NORMAL_CLEARING", TotalSec: 60,
		}); err != nil {
			t.Fatalf("insert the call at %s: %v", at, err)
		}
	}

	get := func(path string, into any) {
		t.Helper()
		r := f.do(call{method: http.MethodGet, path: path, cookie: admin})
		if r.status != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, r.status, r.body)
		}
		if err := json.Unmarshal(r.body, into); err != nil {
			t.Fatalf("GET %s: %v: %s", path, err, r.body)
		}
	}
	type row struct {
		Day        string `json:"day"`
		TotalCalls int    `json:"totalCalls"`
	}
	var daily struct {
		Items    []row  `json:"items"`
		TimeZone string `json:"timeZone"`
	}
	get("/reports/daily", &daily)
	if len(daily.Items) != 1 || daily.Items[0] != (row{"2026-12-31T00:00:00Z", 2}) || daily.TimeZone != "Asia/Shanghai" {
		t.Errorf("daily = %+v, want 2 calls on 31 December in Asia/Shanghai", daily)
	}
	var overview row
	get("/reports/overview", &overview)
	if overview.TotalCalls != 2 {
		t.Errorf("overview = %d calls, want today's 2", overview.TotalCalls)
	}
	var queues struct {
		Items []row `json:"items"`
	}
	get("/reports/queues", &queues)
	if len(queues.Items) != 1 || queues.Items[0].TotalCalls != 2 {
		t.Errorf("queues = %+v, want one of 2 calls", queues.Items)
	}

	// Two local days asked for by their instants are two rows.
	get("/reports/daily?from=2026-12-29T16:00:00Z&to=2026-12-31T16:00:00Z", &daily)
	if len(daily.Items) != 2 || daily.Items[0] != (row{"2026-12-30T00:00:00Z", 1}) || daily.Items[1] != (row{"2026-12-31T00:00:00Z", 2}) {
		t.Errorf("two days = %+v, want 1 call on the 30th and 2 on the 31st", daily.Items)
	}
}
