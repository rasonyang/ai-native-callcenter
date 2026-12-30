// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// take_message called more than once in one call (#1184), against the real
// ledger: which callback the detail lands on is the database's to decide.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and these run; without it
// they skip.

const broadbandMessage = "想咨询宽带报价，请回电话。"

type announcedCallback struct {
	callback store.Callback
	isNew    bool
}

type messageRig struct {
	st        *store.Store
	announced []announcedCallback
}

func newMessageRig(t *testing.T) *messageRig {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "takemessage"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &messageRig{st: st}
}

// session is a bot session of the call, with the caller on takeMessageCaller.
func (r *messageRig) session(callID uuid.UUID) *callActions {
	actions, _, _ := takeMessageActions("86", phonenum.FormNational)
	actions.recorder = newStartedRecorder(callID, time.Now(), nil)
	actions.orchestrator.cfg.Ledger = r.st.Ledger()
	actions.orchestrator.cfg.AnnounceCallback = func(cb store.Callback, isNew bool) {
		r.announced = append(r.announced, announcedCallback{cb, isNew})
	}
	return actions
}

func takeMessage(t *testing.T, actions *callActions, request flow.MessageRequest) {
	t.Helper()
	if result, err := actions.TakeMessage(context.Background(), request); err != nil || !result.IsOK {
		t.Fatalf("take_message = %+v, %v", result, err)
	}
}

// rows is what the callbacks page lists for the call, newest first.
func (r *messageRig) rows(t *testing.T, callID uuid.UUID, want int) []store.Callback {
	t.Helper()
	rows, _, err := r.st.Ledger().ListCallbacks(context.Background(), "", &callID, 50, 0)
	if err != nil {
		t.Fatalf("list callbacks: %v", err)
	}
	if len(rows) != want {
		t.Fatalf("the call has %d callbacks, want %d: %+v", len(rows), want, rows)
	}
	return rows
}

func (r *messageRig) agent(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := r.st.Pool.Exec(context.Background(), `
		INSERT INTO users (id, username, password_hash, display_name, role)
		VALUES ($1, 'ben', 'x', 'Ben', 'AGENT')`, id); err != nil {
		t.Fatalf("insert the agent: %v", err)
	}
	return id
}

func TestASecondMessageOfACallLandsOnItsCallback(t *testing.T) {
	const given = "13800138000"
	message := func(text string) flow.MessageRequest { return flow.MessageRequest{Message: text} }
	cases := []struct {
		name        string
		requests    []flow.MessageRequest
		wantMessage string
		wantName    string
		wantNumber  string
		wantUpdates int
	}{
		{"the name comes later", []flow.MessageRequest{
			message(broadbandMessage), {Message: broadbandMessage, CallerName: "王"},
		}, broadbandMessage, "王", takeMessageCaller, 1},
		{"a later name replaces, no name leaves it", []flow.MessageRequest{
			{Message: broadbandMessage, CallerName: "黄"}, {Message: broadbandMessage, CallerName: "王"}, message(broadbandMessage),
		}, broadbandMessage, "王", takeMessageCaller, 1},
		{"the number comes later, and a call without one leaves it", []flow.MessageRequest{
			message(broadbandMessage), {Message: broadbandMessage, CallbackNumber: given}, message(broadbandMessage),
		}, broadbandMessage, "", given, 1},
		{"a value that is no number leaves the given one", []flow.MessageRequest{
			{Message: broadbandMessage, CallbackNumber: given}, {Message: broadbandMessage, CallbackNumber: "本机号码"},
		}, broadbandMessage, "", given, 0},
		{"the same text", []flow.MessageRequest{
			message(broadbandMessage), message(broadbandMessage),
		}, broadbandMessage, "", takeMessageCaller, 0},
		{"back to the calling number", []flow.MessageRequest{
			{Message: broadbandMessage, CallbackNumber: given}, {Message: broadbandMessage, CallbackNumber: flow.CallingNumber},
		}, broadbandMessage, "", takeMessageCaller, 1},
		{"the calling number from the start", []flow.MessageRequest{
			{Message: broadbandMessage, CallbackNumber: flow.CallingNumber},
		}, broadbandMessage, "", takeMessageCaller, 0},
		{"a longer text that contains the first", []flow.MessageRequest{
			message("宽带报价"), message("想咨询宽带报价，请明天回电"),
		}, "宽带报价\n想咨询宽带报价，请明天回电", "", takeMessageCaller, 1},
		{"a shorter text contained in the first", []flow.MessageRequest{
			message("想咨询宽带报价，请明天回电"), message("宽带报价"),
		}, "想咨询宽带报价，请明天回电\n宽带报价", "", takeMessageCaller, 1},
		{"a correction contained in the first", []flow.MessageRequest{
			message("Please call about invoice 123"), message("Please call about invoice 12"),
		}, "Please call about invoice 123\nPlease call about invoice 12", "", takeMessageCaller, 1},
		{"a text of two lines, repeated", []flow.MessageRequest{
			message("宽带报价\n上门维修"), message("宽带报价\n上门维修"),
		}, "宽带报价\n上门维修", "", takeMessageCaller, 0},
		{"a name with no message", []flow.MessageRequest{
			message(broadbandMessage), {CallerName: "王"},
		}, broadbandMessage, "王", takeMessageCaller, 1},
		{"a message after a name with none", []flow.MessageRequest{
			{CallerName: "王"}, message(broadbandMessage),
		}, broadbandMessage, "王", takeMessageCaller, 1},
		{"two requests, the first one repeated", []flow.MessageRequest{
			message("想咨询宽带报价"), message("路由器坏了，请上门维修"), message("想咨询宽带报价"),
		}, "想咨询宽带报价\n路由器坏了，请上门维修", "", takeMessageCaller, 1},
	}
	rig := newMessageRig(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig.announced = nil
			callID := uuid.Must(uuid.NewV7())
			actions := rig.session(callID)
			takeMessage(t, actions, tc.requests[0])
			first := rig.rows(t, callID, 1)[0]
			for _, request := range tc.requests[1:] {
				takeMessage(t, actions, request)
			}

			got := rig.rows(t, callID, 1)[0]
			if got.Message != tc.wantMessage || got.CallerName != tc.wantName || got.PhoneNumber != tc.wantNumber {
				t.Errorf("callback = %q, name %q, number %q; want %q, %q, %q",
					got.Message, got.CallerName, got.PhoneNumber, tc.wantMessage, tc.wantName, tc.wantNumber)
			}
			if got.ID != first.ID || !got.CreatedAt.Equal(first.CreatedAt) || got.Status != store.CallbackStatusOpen {
				t.Errorf("callback = %+v, want still the first save's %+v", got, first)
			}

			if len(rig.announced) != 1+tc.wantUpdates {
				t.Fatalf("announced %+v, want the creation and %d updates", rig.announced, tc.wantUpdates)
			}
			for i, a := range rig.announced {
				if a.isNew != (i == 0) {
					t.Errorf("announcement %d: isNew = %v", i, a.isNew)
				}
			}
			if last := rig.announced[tc.wantUpdates].callback; !reflect.DeepEqual(last, got) {
				t.Errorf("last announced %+v, want the callback as listed %+v", last, got)
			}
		})
	}
}

// A caller whose own number is not shown has no number to go back to: the one
// they gave stays, because an agent needs something to dial.
func TestACallerWithNoNumberShownKeepsTheOneTheyGave(t *testing.T) {
	rig := newMessageRig(t)
	for _, shown := range []string{"", "anonymous"} {
		callID := uuid.Must(uuid.NewV7())
		actions := rig.session(callID)
		actions.facts.fromNumber = shown
		takeMessage(t, actions, flow.MessageRequest{Message: broadbandMessage, CallbackNumber: "13800138000"})
		takeMessage(t, actions, flow.MessageRequest{Message: broadbandMessage, CallbackNumber: flow.CallingNumber})
		if got := rig.rows(t, callID, 1)[0]; got.PhoneNumber != "13800138000" {
			t.Errorf("shown as %q: number = %q, want the one they gave", shown, got.PhoneNumber)
		}
	}
}

// One response can carry two take_message calls. The call runs them one after
// the other, and both reach the one callback.
func TestTwoMessagesOfOneResponseLandOnOneCallback(t *testing.T) {
	rig := newMessageRig(t)
	h := startToolPathFull(t, provider.QwenProfile(), "zh", parallelToolsFlow, "", nil, io.Discard,
		func(o *Orchestrator) { o.cfg.Ledger = rig.st.Ledger() })

	h.callTools(t,
		[2]string{flow.ToolTakeMessage, `{"message":"想咨询宽带报价"}`},
		[2]string{flow.ToolTakeMessage, `{"message":"想咨询宽带报价","callerName":"王"}`})

	if got := rig.rows(t, h.actions.recorder.callID, 1)[0]; got.CallerName != "王" {
		t.Errorf("callback = %+v, want the name on it", got)
	}
}

// A queue that overflows to a bot starts a second session of the same call.
func TestTwoBotSessionsOfACallLeaveOneCallback(t *testing.T) {
	rig := newMessageRig(t)
	callID := uuid.Must(uuid.NewV7())
	takeMessage(t, rig.session(callID), flow.MessageRequest{Message: "想咨询宽带报价"})
	takeMessage(t, rig.session(callID), flow.MessageRequest{Message: "路由器坏了", CallerName: "王"})
	if got := rig.rows(t, callID, 1)[0]; got.Message != "想咨询宽带报价\n路由器坏了" || got.CallerName != "王" {
		t.Errorf("callback = %+v, want both requests and the name", got)
	}
}

// Control: two calls of one caller are two callbacks.
func TestTwoCallsLeaveACallbackEach(t *testing.T) {
	rig := newMessageRig(t)
	for range 2 {
		callID := uuid.Must(uuid.NewV7())
		takeMessage(t, rig.session(callID), flow.MessageRequest{Message: broadbandMessage})
		rig.rows(t, callID, 1)
	}
}

// What an agent did with the callback before the second message decides where
// that message goes, also when the agent's write is not committed yet as the
// message is saved: the save waits for it and then sees it.
func TestASecondMessageRespectsWhatTheAgentDid(t *testing.T) {
	for _, tc := range []struct{ status, sql string }{
		{"CLAIMED", `UPDATE callbacks SET status = 'CLAIMED', handled_by = $2 WHERE id = $1 AND status = 'OPEN'`},
		{"DONE", `UPDATE callbacks SET status = 'DONE', handled_by = $2, handled_at = now() WHERE id = $1`},
		{"DISMISSED", `UPDATE callbacks SET status = 'DISMISSED', handled_by = $2, handled_at = now() WHERE id = $1`},
	} {
		for _, isRacing := range []bool{false, true} {
			name := tc.status
			if isRacing {
				name += " at the same moment"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				rig := newMessageRig(t)
				ben := rig.agent(t)
				callID := uuid.Must(uuid.NewV7())
				actions := rig.session(callID)
				takeMessage(t, actions, flow.MessageRequest{Message: broadbandMessage})
				first := rig.rows(t, callID, 1)[0]

				tx, err := rig.st.Pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if tag, err := tx.Exec(ctx, tc.sql, first.ID, ben); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("the agent's write: %v, %v", tag, err)
				}
				second := flow.MessageRequest{Message: "路由器坏了", CallerName: "王"}
				if isRacing {
					rig.saveWhileHeld(t, actions, second, tx)
				} else {
					if err := tx.Commit(ctx); err != nil {
						t.Fatal(err)
					}
					takeMessage(t, actions, second)
				}

				if tc.status == "CLAIMED" {
					got := rig.rows(t, callID, 1)[0]
					if got.ID != first.ID || got.Status != "CLAIMED" || got.HandledBy == nil || *got.HandledBy != ben {
						t.Errorf("callback = %+v, want still claimed by the agent", got)
					}
					if got.Message != broadbandMessage+"\n路由器坏了" || got.CallerName != "王" {
						t.Errorf("callback = %+v, want the detail on it", got)
					}
					last := rig.announced[len(rig.announced)-1]
					if last.isNew || last.callback.HandledByName != "Ben" || last.callback.Message != got.Message {
						t.Errorf("announced %+v, want an update that names the holder", last)
					}
					return
				}
				rows := rig.rows(t, callID, 2)
				filed, settled := rows[0], rows[1]
				if settled.ID != first.ID || settled.Status != tc.status ||
					settled.Message != broadbandMessage || settled.CallerName != "" {
					t.Errorf("the %s callback became %+v", tc.status, settled)
				}
				if filed.Status != store.CallbackStatusOpen || filed.Message != "路由器坏了" || filed.CallerName != "王" {
					t.Errorf("filed %+v, want an OPEN callback with the second message", filed)
				}
				if last := rig.announced[len(rig.announced)-1]; !last.isNew || last.callback.ID != filed.ID {
					t.Errorf("announced %+v, want the new callback created", last)
				}
			})
		}
	}
}

// saveWhileHeld saves the message while tx holds the callback's row, and
// commits tx once the save waits for it. A save that does not wait (the
// defect) finishes first, and the caller's assertions fail.
func (r *messageRig) saveWhileHeld(t *testing.T, actions *callActions, request flow.MessageRequest, tx pgx.Tx) {
	t.Helper()
	ctx := context.Background()
	type outcome struct {
		result flow.Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := actions.TakeMessage(ctx, request)
		done <- outcome{result, err}
	}()
	var early *outcome
	deadline := time.Now().Add(10 * time.Second)
	for early == nil && !r.isWaitingForARow(t) {
		if time.Now().After(deadline) {
			t.Fatal("the save neither finished nor waited for the agent's write")
		}
		select {
		case o := <-done:
			early = &o
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the agent's write: %v", err)
	}
	if early == nil {
		select {
		case o := <-done:
			early = &o
		case <-time.After(10 * time.Second):
			t.Fatal("the save never finished")
		}
	}
	if early.err != nil || !early.result.IsOK {
		t.Fatalf("take_message = %+v, %v", early.result, early.err)
	}
}

// isWaitingForARow reports whether a session of this test's database waits
// for another one's transaction, which is how PostgreSQL waits for a row.
func (r *messageRig) isWaitingForARow(t *testing.T) bool {
	t.Helper()
	var n int
	if err := r.st.Pool.QueryRow(context.Background(), `
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'transactionid'`).Scan(&n); err != nil {
		t.Fatalf("read pg_stat_activity: %v", err)
	}
	return n > 0
}

// saveWithFailing claims the call's callback, then saves a name while the named
// query fails. It returns the rows before and after, and what the bot was told.
func (r *messageRig) saveWithFailing(t *testing.T, query string) (before, after store.Callback, result flow.Result) {
	t.Helper()
	ctx := context.Background()
	callID := uuid.Must(uuid.NewV7())
	actions := r.session(callID)
	takeMessage(t, actions, flow.MessageRequest{Message: broadbandMessage})
	if _, err := r.st.Ledger().ClaimCallback(ctx, r.rows(t, callID, 1)[0].ID, r.agent(t)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	before = r.rows(t, callID, 1)[0]

	pool, failing := testdb.PoolWithFailingQuery(t, r.st.Pool.Config().ConnString(), query)
	actions.orchestrator.cfg.Ledger = (&store.Store{Pool: pool, Queries: queries.New(pool)}).Ledger()
	failing.Store(true)
	result, err := actions.TakeMessage(ctx, flow.MessageRequest{Message: broadbandMessage, CallerName: "王"})
	if err != nil {
		t.Fatalf("take_message: %v", err)
	}
	return before, r.rows(t, callID, 1)[0], result
}

// A second save that fails leaves the callback as it was; the bot is told and
// nothing is announced.
func TestAFailedSecondSaveLeavesTheCallback(t *testing.T) {
	rig := newMessageRig(t)
	before, after, result := rig.saveWithFailing(t, "UpdateCallbackDetail")
	if result.IsOK || result.Error != "SAVE_FAILED" {
		t.Errorf("take_message = %+v, want SAVE_FAILED", result)
	}
	if !reflect.DeepEqual(after, before) {
		t.Errorf("callback = %+v, want unchanged %+v", after, before)
	}
	if len(rig.announced) != 1 {
		t.Errorf("announced %+v, want the first save alone", rig.announced)
	}
}

// The holder's display name is no reason to lose what the caller said: a
// failing read of the user leaves the save alone.
func TestTheHoldersNameNeverCostsTheDetail(t *testing.T) {
	rig := newMessageRig(t)
	_, after, result := rig.saveWithFailing(t, "GetUserByID")
	if !result.IsOK || after.CallerName != "王" {
		t.Errorf("take_message = %+v, callback %+v; want the name saved", result, after)
	}
}
