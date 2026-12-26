// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #1059: a call an agent placed that nobody answered leaves them as they were.
// Real routing tree, real database, real Coordinator. Needs
// AICC_TEST_DATABASE_URL.

// clickToDial is Wei dialling a customer from the page, to the call's end.
func (f *signOutFloor) clickToDial(isAnswered bool) uuid.UUID {
	f.t.Helper()
	id := uuid.Must(uuid.NewV7())
	phone, trunk := "phone-"+id.String(), "trunk-"+id.String()
	own := map[string]string{
		"variable_aicc_call_id": id.String(), "variable_aicc_call_type": "OUTBOUND", "Caller-Context": "aicc",
		"variable_dialed_user": weiExt, "variable_aicc_extension": weiExt, "Caller-Caller-ID-Number": callerNumber,
	}
	far := map[string]string{
		"variable_aicc_call_id": id.String(), "variable_aicc_call_type": "OUTBOUND", "Caller-Context": "aicc",
		"Caller-Caller-ID-Number": weiExt, "Caller-Destination-Number": callerNumber, "Other-Leg-Unique-ID": phone,
	}
	f.channel("CHANNEL_CREATE", phone, "outbound", own)
	f.channel("CHANNEL_ANSWER", phone, "outbound", own)
	f.channel("CHANNEL_CREATE", trunk, "outbound", far)
	if isAnswered {
		f.channel("CHANNEL_ANSWER", trunk, "outbound", far)
		f.channel("CHANNEL_BRIDGE", trunk, "outbound", far)
	}
	f.channel("CHANNEL_HANGUP_COMPLETE", trunk, "outbound", far)
	f.channel("CHANNEL_HANGUP_COMPLETE", phone, "outbound", own)
	return id
}

// openRecord is GET /agent/wrap-up, as the agent's page reads it.
func (f *signOutFloor) openRecord(who seeded) reply {
	f.t.Helper()
	return f.do(call{method: http.MethodGet, path: "/agent/wrap-up", cookie: who.cookie})
}

func TestAnUnansweredDialLeavesTheAgentAsTheyWere(t *testing.T) {
	t.Parallel()
	onBreak := func(f *signOutFloor) {
		f.t.Helper()
		got := f.do(call{method: http.MethodPost, path: "/agent/not-ready", cookie: f.wei.cookie, body: map[string]string{"reason": "BREAK"}})
		if got.status != http.StatusOK {
			f.t.Fatalf("POST /agent/not-ready = %d: %.200s", got.status, got.body)
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(f *signOutFloor)
		// wantRecord is the status of GET /agent/wrap-up: 204 is no record.
		wantRecord int
	}{
		{"ready", func(*signOutFloor) {}, http.StatusNoContent},
		{"on break", onBreak, http.StatusNoContent},
		{"in after-call work for the call before", func(f *signOutFloor) { f.clickToDial(true) }, http.StatusOK},
		{"on break, the record of the call before unconfirmed", func(f *signOutFloor) {
			f.clickToDial(true)
			onBreak(f)
		}, http.StatusOK},
		{"ready, the record of the call before confirmed", func(f *signOutFloor) {
			f.clickToDial(true)
			f.finishAfterCallWork(f.wei)
		}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSignOutFloor(t)
			tc.prepare(f)
			presence, record := f.presenceBody(f.wei.cookie), f.openRecord(f.wei)
			if record.status != tc.wantRecord {
				t.Fatalf("GET /agent/wrap-up before = %d %s, want %d", record.status, record.body, tc.wantRecord)
			}

			f.clickToDial(false)

			if after := f.presenceBody(f.wei.cookie); after != presence {
				t.Errorf("presence changed:\n before %s\n after  %s", presence, after)
			}
			if after := f.openRecord(f.wei); after.status != record.status || string(after.body) != string(record.body) {
				t.Errorf("the record changed:\n before %d %s\n after  %d %s",
					record.status, record.body, after.status, after.body)
			}
		})
	}
}

func TestOnlyTheAnsweredDialIsWrittenUp(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	ctx := context.Background()
	from := time.Now().Add(-time.Hour)
	for range 3 {
		f.clickToDial(false)
	}
	answered := f.clickToDial(true)

	var records int
	var recorded uuid.UUID
	if err := f.st.Pool.QueryRow(ctx, `SELECT count(*), (array_agg(call_id ORDER BY created_at DESC))[1]
		FROM wrap_ups WHERE agent_id = $1`, f.wei.agentID).Scan(&records, &recorded); err != nil {
		t.Fatalf("read wrap_ups: %v", err)
	}
	if records != 1 || recorded != answered {
		t.Errorf("wrap_ups has %d rows, the last for %s; want one, for %s", records, recorded, answered)
	}

	// Each stretch of after-call work began 40 s earlier than it did, so that
	// one of them can be told from four.
	if _, err := f.st.Pool.Exec(ctx, `UPDATE agent_state_logs SET entered_at = entered_at - interval '40 seconds'
		WHERE agent_id = $1 AND reason = 'AFTER_CALL_WORK'`, f.wei.agentID); err != nil {
		t.Fatalf("move the after-call work: %v", err)
	}
	f.finishAfterCallWork(f.wei)

	got := f.do(call{method: http.MethodGet, cookie: f.wei.cookie, path: "/reports/me?" + url.Values{
		"from": {from.Format(time.RFC3339)}, "to": {time.Now().Add(time.Minute).Format(time.RFC3339)},
	}.Encode()})
	var day store.AgentDay
	if err := json.Unmarshal(got.body, &day); err != nil || got.status != http.StatusOK {
		t.Fatalf("GET /reports/me = %d %s (%v)", got.status, got.body, err)
	}
	if day.WrapUpsOpened != 1 || day.WrapUpsConfirmed != 1 || day.WrapUpSec < 40 || day.WrapUpSec >= 80 {
		t.Errorf("GET /reports/me: %d records opened, %d confirmed, %d s of after-call work; want 1, 1 and the 40 s of one call",
			day.WrapUpsOpened, day.WrapUpsConfirmed, day.WrapUpSec)
	}
}
