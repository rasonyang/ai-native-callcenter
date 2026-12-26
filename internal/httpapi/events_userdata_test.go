// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// frameCounter closes all once that many CALL_USER_DATA frames were written.
type frameCounter struct {
	*httptest.ResponseRecorder
	left int
	all  chan struct{}
}

func (w *frameCounter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if bytes.HasPrefix(p, []byte("event: CALL_USER_DATA\n")) {
		if w.left--; w.left == 0 {
			close(w.all)
		}
	}
	return n, err
}

// A client resumes while the call's business data keeps changing. Every
// CALL_USER_DATA it gets, replayed or live, says what the data was at its own
// step, and rendering one never meets a merge writing the same map: run with
// -race, that is reported here, and without it the process can die (#1092).
func TestAStreamRendersACallWhoseBusinessDataIsChanging(t *testing.T) {
	// Fewer live ones than a subscriber may lag behind, or a slow run is cut off.
	const replayed, live = 200, 50
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	reg := telephony.NewRegistry(hub)
	t.Cleanup(reg.Shutdown)
	callID := uuid.Must(uuid.NewV7())
	if _, err := reg.CreateCall(t.Context(), callID, events.CallTypeInbound, "zh", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Each step replaces two keys; "回电" is there on odd steps only.
	merge := func(from, to int) {
		for step := from; step < to; step++ {
			patch := map[string]any{"step": strconv.Itoa(step), "备注": fmt.Sprintf("第%d步", step), "回电": nil}
			if step%2 == 1 {
				patch["回电"] = "是"
			}
			if _, err := reg.MergeUserData(callID, patch); err != nil {
				t.Errorf("merge %d: %v", step, err)
				return
			}
		}
	}

	first := hub.Publish(context.Background(), events.Event{Type: events.TypeAgentReady}, events.Scope{})
	merge(0, replayed)

	ctx, cancel := context.WithCancel(contextWithIdentity(context.Background(), auth.Identity{Role: auth.RoleAdmin}))
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
	r.Header.Set("Last-Event-ID", strconv.FormatInt(first.Seq, 10))
	w := &frameCounter{ResponseRecorder: httptest.NewRecorder(), left: replayed + live, all: make(chan struct{})}
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		srv.StreamEvents(w, r, api.StreamEventsParams{})
	}()
	merge(replayed, replayed+live)
	select {
	case <-w.all:
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Error("the stream did not carry every change in time")
	}
	cancel()
	<-ended
	body := w.Body.String()

	step := 0
	for line := range strings.Lines(body) {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok || !strings.Contains(data, `"type":"CALL_USER_DATA"`) {
			continue
		}
		var ev struct {
			UserData map[string]string `json:"userData"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("event %d: %v\n%s", step, err, data)
		}
		callback := ""
		if step%2 == 1 {
			callback = "是"
		}
		if got := ev.UserData; got["step"] != strconv.Itoa(step) ||
			got["备注"] != fmt.Sprintf("第%d步", step) || got["回电"] != callback {
			t.Fatalf("the event of step %d carries the data of another: %v", step, got)
		}
		step++
	}
	if step != replayed+live {
		t.Errorf("the stream carried %d changes, want %d", step, replayed+live)
	}
}
