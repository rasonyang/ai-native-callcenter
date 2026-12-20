// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// A callback carries the caller's name in GET /callbacks and in the
// CALLBACK_CREATED and CALLBACK_UPDATED payloads, and has no callerName key at
// all when the caller gave none (#135).
func TestCallbacksCarryTheCallersNameOnlyWhenOneWasGiven(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	admin := f.seedAdmin()
	_, key := f.issueKey(admin, "calls:read:own")

	named, err := f.st.Ledger().InsertCallback(ctx, nil, nil, "+8619900000001", "宽带报修", "张伟")
	if err != nil {
		t.Fatalf("insert named callback: %v", err)
	}
	unnamed, err := f.st.Ledger().InsertCallback(ctx, nil, nil, "+8619900000002", "请回电", "")
	if err != nil {
		t.Fatalf("insert unnamed callback: %v", err)
	}

	r := f.do(call{method: http.MethodGet, path: "/callbacks?limit=50", cookie: admin})
	if r.status != http.StatusOK {
		t.Fatalf("GET /callbacks: %d %s", r.status, r.body)
	}
	var page struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(r.body, &page); err != nil {
		t.Fatalf("GET /callbacks is not JSON: %v\n%s", err, r.body)
	}
	rows := map[string]map[string]json.RawMessage{}
	for _, item := range page.Items {
		var id string
		if err := json.Unmarshal(item["id"], &id); err != nil {
			t.Fatalf("a callback has no id: %v", err)
		}
		rows[id] = item
	}
	check := func(stage string, item map[string]json.RawMessage, wantCallerName string) {
		t.Helper()
		if item == nil {
			t.Fatalf("%s: the callback is missing", stage)
		}
		raw, ok := item["callerName"]
		if wantCallerName == "" {
			if ok {
				t.Errorf("%s: unnamed callback carries callerName %s, want no key", stage, raw)
			}
			return
		}
		if !ok {
			t.Errorf("%s: named callback has no callerName key", stage)
			return
		}
		var got string
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("%s: callerName is not a string: %s", stage, raw)
		} else if got != wantCallerName {
			t.Errorf("%s: callerName = %q, want %q", stage, got, wantCallerName)
		}
	}

	// The list, for a session and for a key.
	check("GET /callbacks (session) named", rows[named.ID.String()], "张伟")
	check("GET /callbacks (session) unnamed", rows[unnamed.ID.String()], "")
	keyReply := f.do(call{method: http.MethodGet, path: "/callbacks?limit=50", bearer: key})
	if keyReply.status != http.StatusOK {
		t.Fatalf("GET /callbacks with a key: %d %s", keyReply.status, keyReply.body)
	}
	var keyPage struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(keyReply.body, &keyPage); err != nil {
		t.Fatalf("GET /callbacks with a key is not JSON: %v", err)
	}
	keyRows := map[string]map[string]json.RawMessage{}
	for _, item := range keyPage.Items {
		var id string
		if err := json.Unmarshal(item["id"], &id); err != nil {
			t.Fatalf("a callback has no id: %v", err)
		}
		keyRows[id] = item
	}
	check("GET /callbacks (key) named", keyRows[named.ID.String()], "张伟")
	check("GET /callbacks (key) unnamed", keyRows[unnamed.ID.String()], "")

	// Both callback events carry the same contract shape through the mapper.
	sub, _, _ := f.srv.hub.Subscribe(
		events.Subscriber{UserID: uuid.Must(uuid.NewV7()), SeesEveryCall: true}, 0)
	t.Cleanup(sub.Close)
	event := func(eventType events.Type, cbID uuid.UUID, wantCallerName string) {
		t.Helper()
		stored := named
		if cbID == unnamed.ID {
			stored = unnamed
		}
		f.srv.publishCallback(httptest.NewRequest(http.MethodGet, "/", nil), eventType, stored)
		select {
		case ev := <-sub.C:
			if ev.Type != eventType {
				t.Fatalf("published %s, want %s", ev.Type, eventType)
			}
			if _, ok := ev.Payload["callback"].(api.Callback); !ok {
				t.Fatalf("%s payload callback = %T, want api.Callback through callbackOf",
					eventType, ev.Payload["callback"])
			}
			encoded, err := json.Marshal(ev.Payload)
			if err != nil {
				t.Fatalf("marshal %s payload: %v", eventType, err)
			}
			var payload struct {
				Callback map[string]json.RawMessage `json:"callback"`
			}
			if err := json.Unmarshal(encoded, &payload); err != nil {
				t.Fatalf("unmarshal %s payload: %v", eventType, err)
			}
			check(string(eventType)+" named", payload.Callback, wantCallerName)
		case <-time.After(time.Second):
			t.Fatalf("%s was not published", eventType)
		}
	}
	for _, eventType := range []events.Type{events.TypeCallbackCreated, events.TypeCallbackUpdated} {
		event(eventType, named.ID, "张伟")
		event(eventType, unnamed.ID, "")
	}
}
