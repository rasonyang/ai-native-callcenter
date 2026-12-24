// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// A control for #979, green before it and after: an administrator and a key
// with the :all scopes see the whole floor, on the stream and in every read,
// and an agent on a call receives their own legs of it and nobody else's.
func TestTheWholeFloorAndAnAgentsOwnLegsAreAsBefore(t *testing.T) {
	w := newFloor(t)
	_, key := w.issueKey(w.admin, "calls:read:own", "calls:read:all", "history:read:own", "history:read:all",
		"calls:monitor", "agent:manage", "quality:review")
	whole := map[string]call{"an administrator": {cookie: w.admin}, "a key with the :all scopes": {bearer: key}}

	streams := map[string]*httpStream{}
	for name, as := range whole {
		streams[name] = w.listen(as)
	}
	a1, a3 := w.person("A1"), w.person("A3")
	agentStream := w.listen(call{cookie: a1.cookie})

	w.callsBegin()

	for name, as := range whole {
		t.Run(name+", live", func(t *testing.T) {
			w := w.in(t)
			as.method = http.MethodGet
			for path, want := range map[string][]string{"/calls": everyCall, "/calls/waiting": {callAbandoned, callBotToQ2}} {
				as.path = path
				if got := w.named(w.do(as)); !slices.Equal(got, want) {
					t.Errorf("GET %s = %q, want %q", path, got, want)
				}
			}
			as.path = "/agents"
			if got := w.do(as); len(rosterNames(t, got)) != len(w.desk.people) {
				t.Errorf("the roster is %q", rosterNames(t, got))
			}
		})
	}

	w.callsEnd()
	var published []string
	for _, ev := range w.pub.sent {
		name := ""
		if ev.CallID != nil {
			name = w.callName(ev.CallID.String())
		}
		published = append(published, fmt.Sprintf("%d %s %s", ev.Seq, ev.Type, name))
	}
	if len(published) < 3*len(everyCall) {
		t.Fatalf("only %d events were published", len(published))
	}
	for name, s := range streams {
		if got := ids(w.heard(s)); !slices.Equal(got, published) {
			t.Errorf("%s received\n%s\nwant every event published:\n%s", name,
				strings.Join(got, "\n"), strings.Join(published, "\n"))
		}
	}

	// A1 is on two calls. Neither the caller's leg of the one nor A3's leg of
	// the other is theirs.
	parties := map[string]bool{}
	for _, ev := range w.heard(agentStream) {
		if ev.callName != callQ1 && ev.callName != callInternal && ev.Type != events.TypeQueueJoined &&
			ev.Type != events.TypeQueueLeft && ev.Type != events.TypeQueueCount && ev.Type != events.TypeQueueAgentOffered {
			t.Errorf("A1 received %s of %q", ev.Type, ev.callName)
		}
		if ev.PartyID != "" {
			parties[ev.PartyID] = true
			if ev.AgentID != a1.agentID.String() {
				t.Errorf("A1 received %s of a leg of %q that is not theirs (agent %q, A3 is %s)",
					ev.Type, ev.callName, ev.AgentID, a3.agentID)
			}
		}
	}
	if len(parties) != 2 {
		t.Errorf("A1 received events of %d legs, want their own two", len(parties))
	}

	for name, as := range whole {
		t.Run(name+", finished", func(t *testing.T) {
			w := w.in(t)
			as.method = http.MethodGet
			as.path = "/cdrs?limit=100"
			if got := w.named(w.do(as)); !slices.Equal(got, everyCall) {
				t.Errorf("GET /cdrs = %q, want every call", got)
			}
			for _, name := range everyCall {
				for path, want := range w.readsOf(name) {
					as.path = path
					if got := w.do(as); got.status != want {
						t.Errorf("GET %s of %q = %d (%s), want %d", path, name, got.status, got.code, want)
					}
				}
			}
		})
	}
}
