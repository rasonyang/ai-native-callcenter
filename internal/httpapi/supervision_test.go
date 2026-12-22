// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// A supervisor covers the queues they staff and the people who staff them
// (#979): live, in the history, on the event stream, and for what they may do
// to a person.

// viewer is one subject and what it is expected to see. The calls are the same
// live and finished.
type viewer struct {
	name    string
	as      call
	calls   []string
	waiting []string
	roster  []string
	// reviews is whether the credential may write a review at all: a key never
	// may.
	reviews bool
}

// viewers is the one table of who sees what.
func (w *floor) viewers() []viewer {
	queueScopes := []string{"calls:read:own", "calls:read:queue", "history:read:own", "history:read:queue",
		"calls:monitor", "agent:manage", "quality:review"}
	_, queueKey := w.issueKey(w.admin, queueScopes...)
	_, allKey := w.issueKey(w.admin, "calls:read:own", "calls:read:all", "history:read:own", "history:read:all",
		"calls:monitor", "agent:manage", "quality:review")

	// The AI calls no agent was on and no queue had are every supervisor's. The
	// call from a phone nobody is signed in at is nobody's.
	nobodys := []string{callBot, callCampaign}
	ofQ1 := []string{callQ1, callCrossed, callOutbound, callInternal, callAbandoned, callBot, callCampaign,
		callHandedOn, callQ2ByA4}
	ofQ2 := []string{callQ2, callCrossed, callInternal, callBot, callBotToQ2, callCampaign, callHandedOn, callQ2ByA4}
	everybody := []string{"A1", "A2", "A3", "A4", "A5", "S1", "S2", "S3", "S4", "S5"}
	q1People, q2People := []string{"A1", "A2", "A4", "S1", "S3"}, []string{"A3", "A4", "S2", "S3"}
	none := []string{}

	return []viewer{
		{"S1", call{cookie: w.person("S1").cookie}, ofQ1, []string{callAbandoned}, q1People, true},
		{"S2", call{cookie: w.person("S2").cookie}, ofQ2, []string{callBotToQ2}, q2People, true},
		{"S3", call{cookie: w.person("S3").cookie}, without(everyCall, callNobodysPhone),
			[]string{callAbandoned, callBotToQ2}, []string{"A1", "A2", "A3", "A4", "S1", "S2", "S3"}, true},
		{"S4, on no queue", call{cookie: w.person("S4").cookie}, nobodys, none, []string{"S4"}, true},
		{"S5, with no agent", call{cookie: w.person("S5").cookie}, nobodys, none, none, true},
		{"an administrator", call{cookie: w.admin}, everyCall, []string{callAbandoned, callBotToQ2}, everybody, true},
		{"a key with the :all scopes", call{bearer: allKey}, everyCall,
			[]string{callAbandoned, callBotToQ2}, everybody, false},
		{"a key with the :queue scopes acting for S1", call{bearer: queueKey, actAs: w.person("S1").agentID.String()},
			ofQ1, []string{callAbandoned}, q1People, false},
		{"a key with the :queue scopes acting for nobody", call{bearer: queueKey}, nobodys, none, none, false},
	}
}

func without(names []string, out ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(out, n) })
}

func (c call) get(path string) call {
	c.method, c.path = http.MethodGet, path
	return c
}

func (c call) post(path string, body any) call {
	c.method, c.path, c.body = http.MethodPost, path, body
	return c
}

func TestASupervisorSeesTheLiveFloorOfTheirQueues(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	viewers := w.viewers()
	for _, v := range viewers {
		t.Run(v.name, func(t *testing.T) {
			w := w.in(t)
			if got := w.named(w.do(v.as.get("/calls"))); !slices.Equal(got, v.calls) {
				t.Errorf("GET /calls = %q, want %q", got, v.calls)
			}
			got := w.do(v.as.get("/calls/waiting"))
			if names := w.named(got); !slices.Equal(names, v.waiting) {
				t.Errorf("GET /calls/waiting = %q, want %q", names, v.waiting)
			}
			var lines struct {
				Queues []struct{ QueueID uuid.UUID }
			}
			if err := json.Unmarshal(got.body, &lines); err != nil {
				t.Fatal(err)
			}
			for _, q := range []struct {
				id   uuid.UUID
				call string
			}{{w.q1, callAbandoned}, {w.q2, callBotToQ2}} {
				has := slices.ContainsFunc(lines.Queues, func(l struct{ QueueID uuid.UUID }) bool { return l.QueueID == q.id })
				if want := slices.Contains(v.waiting, q.call); has != want {
					t.Errorf("GET /calls/waiting names the queue of %q: %v, want %v", q.call, has, want)
				}
			}
			if names := rosterNames(t, w.do(v.as.get("/agents"))); !slices.Equal(names, v.roster) {
				t.Errorf("GET /agents = %q, want %q", names, v.roster)
			}
			// What hangs off a call is read by the same rule while it is up.
			for _, name := range everyCall {
				want := http.StatusOK
				if !slices.Contains(v.calls, name) {
					want = http.StatusForbidden
				}
				for _, path := range []string{"/queue-events", "/recordings", "/transcript", "/reviews"} {
					if got := w.do(v.as.get("/calls/" + w.ids[name].String() + path)); got.status != want {
						t.Errorf("GET %s of the live call %q = %d (%s), want %d", path, name, got.status, got.code, want)
					}
				}
			}
		})
	}
}

func TestASupervisorSeesTheHistoryOfTheirQueues(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	w.callsEnd()
	viewers := w.viewers()

	window := url.Values{"from": {w.at.Add(-24 * time.Hour).Format(time.RFC3339)},
		"to": {w.at.Add(24 * time.Hour).Format(time.RFC3339)}}.Encode()
	type read struct {
		v          viewer
		what, call string
		c          call
		want       int
	}
	var reads []read
	unknown := uuid.NewString()
	for _, v := range viewers {
		for _, name := range everyCall {
			sees := slices.Contains(v.calls, name)
			add := func(what string, c call, want int) {
				if !sees {
					want = http.StatusForbidden
				}
				reads = append(reads, read{v, what, name, c, want})
			}
			id := w.ids[name].String()
			for path, want := range w.readsOf(name) {
				add("GET "+path, v.as.get(path), want)
			}
			add("POST a transcription", v.as.post("/calls/"+id+"/transcription", nil), http.StatusAccepted)
			if v.reviews {
				add("POST a review", v.as.post("/recordings/"+w.recordingOf(name)+"/reviews",
					map[string]any{"scores": map[string]int{"greeting": 80}, "totalScore": 80}), http.StatusCreated)
			}
		}
	}

	t.Run("lists", func(t *testing.T) {
		for _, v := range viewers {
			t.Run(v.name, func(t *testing.T) { w.in(t).historyOf(v, window) })
		}
	})
	// A refusal waits a second for a row that might still be on its way, so
	// the reads run side by side.
	t.Run("one call", func(t *testing.T) {
		w := w.in(t)
		var wg sync.WaitGroup
		slots := make(chan struct{}, 64)
		for _, r := range reads {
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				if got := w.do(r.c); got.status != r.want {
					t.Errorf("%s: %s of %q = %d (%s), want %d", r.v.name, r.what, r.call, got.status, got.code, r.want)
				}
			})
		}
		wg.Wait()
	})
	// The refusal must not tell a call of another team from no call at all.
	t.Run("one answer for another team's call and for none", func(t *testing.T) {
		w := w.in(t)
		s1, other := viewers[0].as, w.ids[callQ2].String()
		var wg sync.WaitGroup
		for _, of := range []func(id string) call{
			func(id string) call { return s1.get("/cdrs/" + id) },
			func(id string) call { return s1.get("/calls/" + id + "/queue-events") },
			func(id string) call { return s1.get("/calls/" + id + "/recordings") },
			func(id string) call { return s1.get("/calls/" + id + "/transcript") },
			func(id string) call { return s1.get("/calls/" + id + "/transcription") },
			func(id string) call { return s1.get("/calls/" + id + "/reviews") },
			func(id string) call { return s1.post("/calls/"+id+"/transcription", nil) },
		} {
			wg.Go(func() {
				theirs, none := w.do(of(other)), w.do(of(unknown))
				if theirs.status != http.StatusForbidden || theirs.status != none.status || !bytes.Equal(theirs.body, none.body) {
					t.Errorf("%s: another team's call answers %d %s, a call that does not exist %d %s",
						of("…").path, theirs.status, theirs.body, none.status, none.body)
				}
			})
		}
		wg.Wait()
	})
}

// historyOf checks the lists, their totals and the two exports for one viewer.
func (w *floor) historyOf(v viewer, window string) {
	t := w.t
	type page struct {
		Total          int `json:"total"`
		BillSecTotal   int `json:"billSecTotal"`
		RecordingCount int `json:"recordingCount"`
		Items          []struct {
			BillSec int `json:"billSec"`
		} `json:"items"`
	}
	list := func(query string, want []string) {
		t.Helper()
		got := w.do(v.as.get("/cdrs?limit=100" + query))
		if names := w.named(got); !slices.Equal(names, want) {
			t.Errorf("GET /cdrs%s = %q, want %q", query, names, want)
		}
		var p page
		if err := json.Unmarshal(got.body, &p); err != nil {
			t.Fatal(err)
		}
		billed := 0
		for _, item := range p.Items {
			billed += item.BillSec
		}
		if p.Total != len(want) || p.RecordingCount != len(want) || p.BillSecTotal != billed {
			t.Errorf("GET /cdrs%s totals %d calls, %d recordings, %d s billed; want %d, %d, %d",
				query, p.Total, p.RecordingCount, p.BillSecTotal, len(want), len(want), billed)
		}
		// One call per page: the totals are not a count of the page, and the
		// pages hold the same calls.
		short := w.do(v.as.get("/cdrs?limit=1" + query))
		if err := json.Unmarshal(short.body, &p); err != nil || p.Total != len(want) {
			t.Errorf("GET /cdrs%s with one call a page totals %d (%v), want %d", query, p.Total, err, len(want))
		}
	}
	both := func(among ...string) []string {
		return slices.DeleteFunc(slices.Clone(v.calls), func(n string) bool { return !slices.Contains(among, n) })
	}
	list("", v.calls)
	// A filter narrows within what the viewer sees. The queue filter reads the
	// call's first queue, as it always has.
	list("&agentId="+w.person("A3").agentID.String(), both(callQ2, callCrossed, callInternal, callHandedOn))
	list("&queueId="+w.q2.String(), both(callQ2, callBotToQ2, callQ2ByA4))

	got := w.do(v.as.get("/cdrs/export?" + window))
	if got.status != http.StatusOK {
		t.Fatalf("export: %d (%s)", got.status, got.code)
	}
	if names := w.inCSV(got.body); !slices.Equal(names, v.calls) {
		t.Errorf("the call export holds %q, want %q", names, v.calls)
	}
	archive := w.do(v.as.get("/cdrs/recordings/export?" + window))
	zr, err := zip.NewReader(bytes.NewReader(archive.body), int64(len(archive.body)))
	if err != nil {
		t.Fatalf("recordings export: %d (%s): %v", archive.status, archive.code, err)
	}
	audio := 0
	for _, file := range zr.File {
		if strings.HasSuffix(file.Name, ".wav") {
			audio++
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if names := w.inCSV(data); !slices.Equal(names, v.calls) {
			t.Errorf("%s of the recordings export holds %q, want %q", file.Name, names, v.calls)
		}
	}
	if audio != len(v.calls) {
		t.Errorf("the recordings export holds %d recordings, want %d", audio, len(v.calls))
	}
}

// inCSV is the calls of an export, by name, found by their id in any column.
func (w *floor) inCSV(data []byte) []string {
	w.t.Helper()
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff")))).ReadAll()
	if err != nil {
		w.t.Fatalf("read csv: %v", err)
	}
	out := []string{}
	for _, row := range rows[1:] {
		for _, cell := range row {
			if name := w.callName(cell); name != cell {
				out = append(out, name)
			}
		}
	}
	return inFloorOrder(out)
}

// Listening in on somebody and signing them out narrow with the reads, and a
// refusal reaches neither the switch nor the person.
func TestASupervisorActsOnTheAgentsOfTheirQueues(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	for _, v := range w.viewers() {
		t.Run(v.name, func(t *testing.T) {
			w := w.in(t)
			for person, on := range map[string]string{"A3": callQ2, "A4": callQ2ByA4} {
				agent := w.person(person)
				mayAct := slices.Contains(v.roster, person)

				w.sw.drain()
				got := w.do(v.as.post("/calls/"+w.ids[on].String()+"/monitor",
					map[string]any{"agentId": agent.agentID, "mode": "LISTEN"}))
				sent := w.sw.drain()
				isRefused := got.status == http.StatusForbidden
				if isRefused == mayAct {
					t.Errorf("monitoring %s = %d (%s): %s", person, got.status, got.code, got.body)
				}
				if isRefused && len(sent) != 0 {
					t.Errorf("a refused request to monitor %s sent %q to the switch", person, sent)
				}
				// Whoever may listen and has a phone to listen from does.
				if v.name == "S1" && mayAct && (got.status != http.StatusAccepted || len(sent) == 0) {
					t.Errorf("monitoring %s = %d (%s) and sent %q", person, got.status, got.code, sent)
				}

				w.desk.drainLoggedOut()
				got = w.do(v.as.post("/agents/"+agent.agentID.String()+"/force-logout", nil))
				signedOut := w.desk.drainLoggedOut()
				if mayAct && (got.status != http.StatusOK || !slices.Equal(signedOut, []uuid.UUID{agent.agentID})) {
					t.Errorf("signing %s out = %d (%s), signed out %v", person, got.status, got.code, signedOut)
				}
				if !mayAct && (got.status != http.StatusForbidden || len(signedOut) != 0) {
					t.Errorf("signing %s out = %d (%s), signed out %v; want it refused", person, got.status, got.code, signedOut)
				}
			}
		})
	}
	t.Run("an agent nobody is", func(t *testing.T) {
		w := w.in(t)
		s1 := call{cookie: w.person("S1").cookie}
		theirs := w.do(s1.post("/agents/"+w.person("A3").agentID.String()+"/force-logout", nil))
		none := w.do(s1.post("/agents/"+uuid.NewString()+"/force-logout", nil))
		if theirs.status != none.status || !bytes.Equal(theirs.body, none.body) {
			t.Errorf("another team's agent answers %d %s, one who does not exist %d %s",
				theirs.status, theirs.body, none.status, none.body)
		}
	})
}

func TestASupervisorDialsFromTheirOwnTeamsPhones(t *testing.T) {
	w := newFloor(t)
	for _, tc := range []struct {
		who, phone string
		mayDial    bool
	}{
		{"S1", w.person("S1").phone, true},
		{"S1", w.person("A2").phone, true},
		{"S1", w.person("A3").phone, false},
		{"S1", unstaffedPhone, false},
		{"S4", w.person("S4").phone, true},
		{"S4", w.person("A2").phone, false},
		{"S5", w.person("A2").phone, false},
		{"root", w.person("A3").phone, true},
		{"root", unstaffedPhone, true},
	} {
		cookie := w.admin
		if tc.who != "root" {
			cookie = w.person(tc.who).cookie
		}
		w.out.from = nil
		got := w.do(call{cookie: cookie}.post("/calls",
			map[string]any{"kind": "AGENT_OUTBOUND", "to": "13800000020", "extensionNumber": tc.phone}))
		if tc.mayDial && (got.status != http.StatusCreated || !slices.Equal(w.out.from, []string{tc.phone})) {
			t.Errorf("%s dialling from %s = %d (%s): %s; dialled from %q", tc.who, tc.phone, got.status, got.code, got.body, w.out.from)
		}
		if !tc.mayDial && (got.status != http.StatusForbidden || len(w.out.from) != 0) {
			t.Errorf("%s dialling from %s = %d (%s), dialled from %q; want it refused",
				tc.who, tc.phone, got.status, got.code, w.out.from)
		}
	}
}

// Reports and callbacks are not narrowed: a supervisor on no queue reads what
// an administrator does.
func TestReportsAndCallbacksAreTheWholeFloorsForEverySupervisor(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	w.callsEnd()
	for i, q := range []uuid.UUID{w.q1, w.q2} {
		w.exec(`INSERT INTO callbacks (id, queue_id, phone_number, message) VALUES (gen_random_uuid(), $1, $2, '请回电 Please call back')`,
			q, fmt.Sprintf("1380000003%d", i))
	}
	for _, path := range []string{"/reports/overview", "/reports/queues", "/reports/daily", "/callbacks"} {
		want := w.do(call{cookie: w.admin}.get(path))
		if want.status != http.StatusOK || len(want.body) < 50 {
			t.Fatalf("GET %s as the administrator = %d: %s", path, want.status, want.body)
		}
		for _, name := range []string{"S1", "S4", "S5"} {
			if got := w.do(call{cookie: w.person(name).cookie}.get(path)); got.status != want.status || !bytes.Equal(got.body, want.body) {
				t.Errorf("GET %s as %s = %d %s, want the administrator's %s", path, name, got.status, got.body, want.body)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// The event stream.
// ---------------------------------------------------------------------------

// span is the part of a call's events a subject receives: from the event that
// brings the call to their team, to the one that takes it to another.
type span struct{ from, until func(told) bool }

func first(told) bool { return true }

func isType(typ events.Type, queueOrAgent uuid.UUID) func(told) bool {
	return func(ev told) bool {
		return ev.Type == typ && (ev.QueueID == queueOrAgent.String() || ev.AgentID == queueOrAgent.String())
	}
}

func TestASupervisorsStreamIsTheirQueues(t *testing.T) {
	w := newFloor(t)
	_, key := w.issueKey(w.admin, "calls:read:own", "calls:read:queue")
	s1, a1 := call{cookie: w.person("S1").cookie}, call{cookie: w.person("A1").cookie}
	streams := map[string]*httpStream{
		"S1":        w.listen(s1),
		"S1's key":  w.listen(call{bearer: key, actAs: w.person("S1").agentID.String()}),
		"S2":        w.listen(call{cookie: w.person("S2").cookie}),
		"S4":        w.listen(call{cookie: w.person("S4").cookie}),
		"S5":        w.listen(call{cookie: w.person("S5").cookie}),
		"A1":        w.listen(a1),
		"the admin": w.listen(call{cookie: w.admin}),
	}
	w.settle() // an event before the first, for a client to resume from
	ctx := context.Background()
	// What the presence service publishes: addressed to the person, on no call.
	for _, p := range w.desk.people {
		if p.agentID == uuid.Nil {
			continue
		}
		for _, typ := range []events.Type{events.TypeAgentReady, events.TypeDeviceRegistered} {
			w.pub.Publish(ctx, events.Event{Type: typ, AgentID: &p.agentID}, events.Scope{AgentIDs: []uuid.UUID{p.agentID}})
		}
	}
	w.pub.Publish(ctx, events.Event{Type: events.TypeCampaignUpdated},
		events.Scope{Involved: events.Involved{IsEverySupervisor: true}})
	w.pub.Publish(ctx, events.Event{Type: events.TypeCallbackCreated}, events.Scope{IsBroadcast: true})
	w.callsBegin()
	w.callsEnd()

	joined := func(q uuid.UUID) func(told) bool { return isType(events.TypeQueueJoined, q) }
	rings := func(name string) func(told) bool { return isType(events.TypePartyRinging, w.person(name).agentID) }
	// The first event of a call to a number the bot answers comes before the
	// switch has said the number is one of those.
	answered := func(ev told) bool { return ev.Type == events.TypePartyEstablished }
	ofQ1 := map[string]span{
		callQ1: {joined(w.q1), nil}, callCrossed: {joined(w.q1), nil}, callOutbound: {first, nil},
		callInternal: {first, nil}, callAbandoned: {joined(w.q1), nil}, callBot: {answered, nil},
		callBotToQ2: {answered, joined(w.q2)}, callCampaign: {first, nil}, callHandedOn: {first, nil},
		callQ2ByA4: {rings("A4"), nil},
	}
	ofQ2 := map[string]span{
		callQ2: {joined(w.q2), nil}, callCrossed: {joined(w.q2), nil}, callInternal: {rings("A3"), nil},
		callBot: {answered, nil}, callBotToQ2: {answered, nil}, callCampaign: {first, nil},
		callHandedOn: {rings("A3"), nil}, callQ2ByA4: {joined(w.q2), nil},
	}
	ofNobody := map[string]span{callBot: {answered, nil}, callBotToQ2: {answered, joined(w.q2)}, callCampaign: {first, nil}}

	floor := w.heard(streams["the admin"])
	expect := func(spans map[string]span, queue uuid.UUID, people ...string) []told {
		var staff []string
		for _, name := range people {
			staff = append(staff, w.person(name).agentID.String())
		}
		begun, over := map[string]bool{}, map[string]bool{}
		return slices.DeleteFunc(slices.Clone(floor), func(ev told) bool {
			switch {
			case ev.Type == events.TypeCampaignUpdated || ev.Type == events.TypeCallbackCreated:
				return false
			case ev.callName == "" && ev.QueueID == "":
				return !slices.Contains(staff, ev.AgentID)
			case strings.HasPrefix(string(ev.Type), "QUEUE_"):
				// A queue's own events are its supervisors' alone, also on a
				// call that crossed over.
				if s, ok := spans[ev.callName]; ok {
					begun[ev.callName] = begun[ev.callName] || s.from(ev)
					over[ev.callName] = over[ev.callName] || s.until != nil && s.until(ev)
				}
				return ev.QueueID != queue.String()
			}
			s, ok := spans[ev.callName]
			if !ok {
				return true
			}
			begun[ev.callName] = begun[ev.callName] || s.from(ev)
			return !begun[ev.callName] || over[ev.callName]
		})
	}
	expected := map[string][]told{
		"S1":       expect(ofQ1, w.q1, "A1", "A2", "A4", "S1", "S3"),
		"S1's key": expect(ofQ1, w.q1, "A1", "A2", "A4", "S1", "S3"),
		"S2":       expect(ofQ2, w.q2, "A3", "A4", "S2", "S3"),
		"S4":       expect(ofNobody, uuid.Nil, "S4"),
		"S5":       expect(ofNobody, uuid.Nil),
	}
	for name, want := range expected {
		if got := w.heard(streams[name]); !slices.Equal(ids(got), ids(want)) {
			t.Errorf("%s received\n%s\nwant\n%s", name, strings.Join(ids(got), "\n"), strings.Join(ids(want), "\n"))
		}
	}

	// Every leg of a call the team is involved in, the caller's included; and
	// for the agent on it, their own leg only.
	legs := func(evs []told, call string) map[string]bool {
		out := map[string]bool{}
		for _, ev := range evs {
			if ev.callName == call && ev.PartyID != "" {
				out[ev.PartyID] = true
			}
		}
		return out
	}
	if n := len(legs(w.heard(streams["S1"]), callQ1)); n != 2 {
		t.Errorf("S1 follows %d legs of A1's call, want the caller's and A1's", n)
	}
	agents := w.heard(streams["A1"])
	if n := len(legs(agents, callQ1)); n != 1 {
		t.Errorf("A1 receives %d legs of their call, want their own", n)
	}
	for _, ev := range agents {
		if ev.PartyID != "" && ev.AgentID != w.person("A1").agentID.String() {
			t.Errorf("A1 received %s of a leg of %q that is not theirs", ev.Type, ev.callName)
		}
		if ev.Type == events.TypeCampaignUpdated {
			t.Error("A1 received CAMPAIGN_UPDATED")
		}
	}

	// A client that resumes is told what it would have been told.
	since := w.pub.sent[0].Seq
	for name, as := range map[string]call{"S1": s1, "A1": a1} {
		live := ids(w.heard(streams[name]))
		if replayed := ids(w.heard(w.follow(w.resume(as, since)))); !slices.Equal(replayed, live) {
			t.Errorf("%s was replayed\n%s\nand had received\n%s", name,
				strings.Join(replayed, "\n"), strings.Join(live, "\n"))
		}
	}
}

// follow makes the floor wait for a stream opened by resume.
func (w *floor) follow(s *httpStream) *httpStream {
	w.streams = append(w.streams, s)
	return s
}

// isOver reports whether a stream has ended, for one that must not have.
func (s *httpStream) isOver() bool {
	select {
	case _, ok := <-s.lines:
		return !ok
	default:
		return false
	}
}

func TestAStaffingChangeEndsTheStreamsItAffects(t *testing.T) {
	w := newFloor(t)
	_, key := w.issueKey(w.admin, "calls:read:own", "calls:read:queue")
	admin := call{cookie: w.admin}
	a1, a3, a5, s1 := w.person("A1"), w.person("A3"), w.person("A5"), w.person("S1")
	subjects := map[string]call{
		"S1": {cookie: s1.cookie}, "S1's key": {bearer: key, actAs: s1.agentID.String()},
		"S2": {cookie: w.person("S2").cookie}, "S3": {cookie: w.person("S3").cookie},
		"S4": {cookie: w.person("S4").cookie}, "A1": {cookie: a1.cookie}, "the admin": admin,
	}
	staff := func(q, agent uuid.UUID) call {
		return call{method: http.MethodPut, path: "/queues/" + q.String() + "/agents", cookie: w.admin,
			body: map[string]any{"agentId": agent}}
	}
	unstaff := func(q, agent uuid.UUID) call {
		return call{method: http.MethodDelete, path: "/queues/" + q.String() + "/agents/" + agent.String(), cookie: w.admin}
	}
	ofQ1 := []string{"S1", "S1's key", "S3"}
	for _, tc := range []struct {
		what string
		do   call
		ends []string
	}{
		{"A1 is taken off Q1", unstaff(w.q1, a1.agentID), ofQ1},
		{"A5 is put on Q1", staff(w.q1, a5.agentID), ofQ1},
		{"A3 is taken off Q2", unstaff(w.q2, a3.agentID), []string{"S2", "S3"}},
		{"S1 is taken off Q1", unstaff(w.q1, s1.agentID), ofQ1},
		{"S1 is put on Q1", staff(w.q1, s1.agentID), ofQ1},
		{"A2 is removed", call{method: http.MethodDelete, path: "/agents/" + w.person("A2").agentID.String(),
			cookie: w.admin}, ofQ1},
		{"Q2 is removed", call{method: http.MethodDelete, path: "/queues/" + w.q2.String(), cookie: w.admin},
			[]string{"S2", "S3"}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			w := w.in(t)
			w.streams = nil
			open := map[string]*httpStream{}
			for name, as := range subjects {
				open[name] = openHTTPStream(t, w.server.URL, as)
			}
			waitForSubscribers(t, w.hub, len(subjects))
			if got := w.do(tc.do); got.status/100 != 2 {
				t.Fatalf("status %d (%s): %s", got.status, got.code, got.body)
			}
			for name, s := range open {
				if slices.Contains(tc.ends, name) {
					s.waitClosed(t)
				} else {
					w.follow(s)
				}
			}
			// The others are still told what happens.
			w.settle()
			for _, s := range open {
				s.cancel()
			}
			waitForSubscribers(t, w.hub, 0)
		})
	}
}

// A change nobody here was told of, made by another process in the database,
// ends the stream at the next heartbeat.
func TestAStreamIsRecheckedAgainstTheStaffing(t *testing.T) {
	w := newFloor(t)
	w.srv.streamHeartbeat = 50 * time.Millisecond
	admin := w.listen(call{cookie: w.admin})
	s1, s2 := openHTTPStream(t, w.server.URL, call{cookie: w.person("S1").cookie}),
		w.listen(call{cookie: w.person("S2").cookie})
	waitForSubscribers(t, w.hub, 3)
	// Unchanged staffing is no reason to end anything.
	for range 3 {
		s1.waitLine(t, ":")
	}
	w.staff(w.q1, w.person("A5").agentID)
	s1.waitClosed(t)

	// A supervisor who is made an agent, and one whose agent is taken away.
	s3 := openHTTPStream(t, w.server.URL, call{cookie: w.person("S3").cookie})
	waitForSubscribers(t, w.hub, 3)
	w.exec(`UPDATE users SET role = 'AGENT' WHERE id = $1`, w.person("S3").userID)
	s3.waitClosed(t)

	w.settle()
	if admin.isOver() || s2.isOver() {
		t.Error("a stream the change does not touch ended")
	}
}

func TestLosingTheSupervisedRangeEndsTheStream(t *testing.T) {
	w := newFloor(t)
	s1 := w.person("S1")
	keyID, key := w.issueKey(w.admin, "calls:read:own", "calls:read:queue")
	keep := w.listen(call{cookie: w.person("S2").cookie})

	stream := openHTTPStream(t, w.server.URL, call{bearer: key, actAs: s1.agentID.String()})
	waitForSubscribers(t, w.hub, 2)
	if got := w.do(call{method: http.MethodPatch, path: "/api-keys/" + keyID, cookie: w.admin,
		body: map[string]any{"scopes": []string{"calls:read:own"}}}); got.status != http.StatusOK {
		t.Fatalf("edit the key: %d (%s): %s", got.status, got.code, got.body)
	}
	stream.waitClosed(t)

	stream = openHTTPStream(t, w.server.URL, call{cookie: s1.cookie})
	waitForSubscribers(t, w.hub, 2)
	if got := w.do(call{method: http.MethodPut, path: "/users/" + s1.userID.String(), cookie: w.admin,
		body: map[string]any{"username": "s1", "displayName": "王主管", "role": "AGENT", "status": "ACTIVE",
			"locale": nil}}); got.status != http.StatusOK {
		t.Fatalf("change the role: %d (%s): %s", got.status, got.code, got.body)
	}
	stream.waitClosed(t)
	w.settle()
	if keep.isOver() {
		t.Error("another supervisor's stream ended")
	}
}

// brokenStaffing is a directory whose staffing cannot be read while it is down.
type brokenStaffing struct {
	AgentDirectory
	isDown func() bool
}

func (d brokenStaffing) AgentsForQueues(r *http.Request, queueIDs []uuid.UUID) ([]uuid.UUID, error) {
	if d.isDown() {
		return nil, errors.New("connection refused")
	}
	return d.AgentDirectory.AgentsForQueues(r, queueIDs)
}

// What a supervisor covers and could not be read is not nothing: an empty
// floor would look like a quiet one.
func TestAnUnreadableSupervisedSetIsNotAnEmptyOne(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	var mu sync.Mutex
	isDown, asked := false, 0
	w.srv.agentDir = brokenStaffing{w.srv.agentDir, func() bool {
		mu.Lock()
		defer mu.Unlock()
		asked++
		return isDown
	}}
	w.srv.streamHeartbeat = 50 * time.Millisecond
	s1 := call{cookie: w.person("S1").cookie}
	stream := w.listen(s1)
	mu.Lock()
	isDown, asked = true, 0
	mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "aicc_session", Value: s1.cookie})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET /events = %d, want 503", resp.StatusCode)
	}
	for _, path := range []string{"/calls", "/calls/waiting", "/agents", "/cdrs", "/cdrs/" + w.ids[callQ1].String()} {
		if got := w.do(s1.get(path)); got.status != http.StatusServiceUnavailable || got.code != string(CodeStorageDown) {
			t.Errorf("GET %s = %d (%s), want 503 STORAGE_DOWN", path, got.status, got.code)
		}
	}
	// The stream already open is kept: a heartbeat that cannot read the
	// staffing knows of no change.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := asked
		mu.Unlock()
		if n >= 9 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the staffing was asked for %d times", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.settle()
	if stream.isOver() {
		t.Error("the stream ended because the staffing could not be read")
	}
}
