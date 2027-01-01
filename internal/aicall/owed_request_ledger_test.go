// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// A campaign call whose customer agrees and then asks not to be called again,
// while PostgreSQL does not take the write (#1248): a real UAS and runCall, with
// the real attempt store and ledger.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and these run; without it
// they skip.

// dbCall is such a call, its HIGH lead stored.
type dbCall struct {
	*bookedCall
	st      *store.Store
	dsn     string
	attempt campaign.Attempt
}

// newDBCall runs it on a scratch database of its own; name tells the parallel
// ones apart, whose clocks may read the same.
func newDBCall(t *testing.T, name string) *dbCall {
	t.Helper()
	ctx := t.Context()
	dsn := testdb.ScratchDSN(t, "owed_"+name)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	flowID, err := st.Flows().Create(ctx, "closing-request", "Closing request", []byte(closingRequestFlow))
	must(err)
	must(st.Flows().Publish(ctx, flowID, "test"))
	did, err := st.Catalog().CreateDID(ctx, catalog.DID{ID: uuid.Must(uuid.NewV7()), Number: "95099",
		Language: "en", FlowID: &flowID, IsEnabled: true, AllowOutbound: true})
	must(err)
	queueID := uuid.Must(uuid.NewV7())
	_, err = st.Pool.Exec(ctx, `INSERT INTO queues (id, name, ext_number) VALUES ($1, 'follow-up', '7001')`, queueID)
	must(err)
	c, err := st.Campaigns().Create(ctx, campaign.Campaign{ID: uuid.Must(uuid.NewV7()), Name: "Renewals",
		DIDID: did.ID, TimeZone: "Asia/Shanghai", FollowUpQueueID: &queueID, MaxConcurrent: 1, RingTimeoutSec: 30,
		RetryPolicy: campaign.DefaultRetryPolicy(), CallingWindow: campaign.CallingWindow{
			Days:   []string{"MON", "TUE", "WED", "THU", "FRI", "SAT", "SUN"},
			Ranges: []campaign.TimeRange{{Start: "09:00", End: "18:00"}}}})
	must(err)
	const number = "+8613800138000"
	_, err = st.Campaigns().ImportContacts(ctx, c.ID, []campaign.NewContact{{ID: uuid.Must(uuid.NewV7()), Number: number, NumberRaw: number}})
	must(err)
	_, err = st.Campaigns().Start(ctx, c.ID)
	must(err)
	contacts, _, err := st.Campaigns().ListContacts(ctx, c.ID, campaign.ContactFilter{Limit: 1})
	must(err)
	attempt, err := st.Attempts().Begin(ctx, contacts[0].ID, time.Now())
	must(err)

	spec, err := flow.Load([]byte(closingRequestFlow))
	must(err)
	d := &dbCall{st: st, dsn: dsn, attempt: attempt}
	d.bookedCall = newBookedCall(t, OrchestratorConfig{Catalog: &fakeCatalog{dids: []catalog.DID{did}},
		Flows: claimsFlows{spec}, Ledger: st.Ledger(), Leads: st.Attempts()}, attempt.CallID, did.Number, number)
	d.request(1, flow.ToolRecordLead, `{"intent":"HIGH","notes":"Wants it."}`)
	if got := d.lead(); got != campaign.LeadHigh {
		t.Fatalf("the lead is %q, want HIGH", got)
	}
	return d
}

func (d *dbCall) lead() campaign.LeadIntent {
	d.t.Helper()
	a, err := d.st.Attempts().Get(context.Background(), d.id)
	if err != nil {
		d.t.Fatal(err)
	}
	return a.LeadIntent
}

// assertListed checks what the call left, once its record is written: the
// number on the do-not-call list once, by this call, the contact DNC, and no
// callback for the HIGH before the request.
func (d *dbCall) assertListed() store.CDR {
	d.t.Helper()
	ctx := context.Background()
	var cdr store.CDR
	waitLong(d.t, "the call's record", func() bool {
		var err error
		cdr, err = d.st.Ledger().GetCDR(ctx, d.id)
		return err == nil
	})
	if got := d.lead(); got != campaign.LeadDoNotCall {
		d.t.Errorf("the attempt's lead is %q, want DO_NOT_CALL", got)
	}
	listed, _, err := d.st.DNC().List(ctx, store.DNCFilter{})
	if err != nil || len(listed) != 1 || listed[0].Source != store.DNCSourceConversation ||
		listed[0].CallID == nil || *listed[0].CallID != d.id {
		d.t.Errorf("the do-not-call list = %+v, %v; want this call's number", listed, err)
	}
	contacts, _, err := d.st.Campaigns().ListContacts(ctx, d.attempt.CampaignID, campaign.ContactFilter{Limit: 2})
	if err != nil || len(contacts) != 1 || contacts[0].Status != campaign.ContactDoNotCall {
		d.t.Errorf("contacts = %+v, %v; want one that is DNC", contacts, err)
	}
	var callbacks int
	if err := d.st.Pool.QueryRow(ctx, `SELECT count(*) FROM callbacks`).Scan(&callbacks); err != nil || callbacks != 0 {
		d.t.Errorf("%d callbacks, %v; want none", callbacks, err)
	}
	return cdr
}

// awaitLog waits for a line of the call's log.
func (d *dbCall) awaitLog(part string) {
	d.t.Helper()
	waitLong(d.t, part, func() bool { return d.logs.count(part) == 1 })
}

// lockAttempt holds the attempt's row, as another transaction would, until the
// returned function lets it go.
func (d *dbCall) lockAttempt() (release func()) {
	d.t.Helper()
	db, err := sql.Open("pgx", d.dsn)
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { db.Close() })
	tx, err := db.Begin()
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT id FROM campaign_attempts WHERE call_id = $1 FOR UPDATE`, d.id); err != nil {
		d.t.Fatal(err)
	}
	return func() {
		if err := tx.Rollback(); err != nil {
			d.t.Error(err)
		}
	}
}

// cutDatabase ends every connection to the scratch database and lets none in
// until the returned function does.
func (d *dbCall) cutDatabase() (restore func()) {
	d.t.Helper()
	db, err := sql.Open("pgx", os.Getenv("AICC_TEST_DATABASE_URL"))
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { db.Close() })
	name := d.st.Pool.Config().ConnConfig.Database
	if !strings.HasPrefix(name, "aicc_owed_") {
		d.t.Fatalf("%s is not this test's own database", name)
	}
	allow := func(is string) {
		if _, err := db.Exec(`ALTER DATABASE ` + name + ` WITH ALLOW_CONNECTIONS ` + is); err != nil {
			d.t.Fatal(err)
		}
	}
	allow("false")
	if _, err := db.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1`, name); err != nil {
		d.t.Fatal(err)
	}
	return func() { allow("true") }
}

func TestARequestTheDatabaseDoesNotTakeIsListedAllTheSame(t *testing.T) {
	stop := [2]string{"classify", `{"value":"stop"}`}
	t.Run("nothing is in the way", func(t *testing.T) { // control
		t.Parallel()
		d := newDBCall(t, "control")
		d.request(2, stop[0], stop[1])
		d.peer.bye()
		d.assertListed()
		if n := d.logs.count(owedLog); n != 0 {
			t.Errorf("%d lines say the request was owed", n)
		}
	})
	t.Run("the connection is cut and comes back", func(t *testing.T) {
		t.Parallel()
		d := newDBCall(t, "cut")
		restore := d.cutDatabase()
		d.request(2, stop[0], stop[1])
		d.awaitLog(owedLog)
		restore()
		d.awaitLog(storedLaterLog)
		if got := d.lead(); got != campaign.LeadDoNotCall {
			t.Errorf("the lead during the call is %q, want DO_NOT_CALL", got)
		}
		d.peer.bye()
		d.assertListed()
	})
	t.Run("the attempt's row is locked and let go", func(t *testing.T) {
		t.Parallel()
		d := newDBCall(t, "locked")
		release := d.lockAttempt()
		d.request(2, stop[0], stop[1])
		d.awaitLog(owedLog)
		release()
		d.awaitLog(storedLaterLog)
		d.peer.bye()
		d.assertListed()
	})
	t.Run("the attempt's row is let go after the hangup", func(t *testing.T) {
		t.Parallel()
		d := newDBCall(t, "hangup")
		release := d.lockAttempt()
		d.request(2, stop[0], stop[1])
		d.awaitLog(owedLog)
		d.peer.bye()
		left := time.Now()
		time.Sleep(3 * time.Second)
		release()
		cdr := d.assertListed()
		if late := cdr.EndedAt.Sub(left); late > 1500*time.Millisecond {
			t.Errorf("the record ends %v after the hangup: it counts the wait for the store", late)
		}
	})
}
