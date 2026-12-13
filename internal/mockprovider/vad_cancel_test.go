// SPDX-License-Identifier: Apache-2.0

package mockprovider

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// vadCancels counts the turns speech cancelled, each of which ends with
// response.done cancelled: not speech over a turn whose cancel the
// application has already asked for, and a reply that is only a tool call is
// cancelled like any turn. The windows are too narrow to hit through the
// socket, so the session is driven directly.
func TestVADCancelsCountsOnlyTheTurnsSpeechCancels(t *testing.T) {
	conns := make(chan *websocket.Conn, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conns <- conn
	}))
	defer ts.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	s := newSession(New(Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}), <-conns)
	defer s.conn.Close()
	s.meter, s.vad = newUplinkMeter(1), &vadState{}
	loud := []float64{2 * uplinkSilenceRMS}
	cancels := func() int64 {
		s.meter.mu.Lock()
		defer s.meter.mu.Unlock()
		return s.meter.stat.VADCancels
	}

	// The application's response.cancel has closed the turn's channel, and
	// the turn has not given the floor back yet: speech cancels nothing.
	cancel, _, _ := s.takeFloor()
	s.stopTurn()
	s.hearUplink(loud)
	if n := cancels(); n != 0 {
		t.Errorf("speech over a turn already cancelled counted %d, want 0", n)
	}
	s.giveFloor(cancel)

	// A reply that is only a tool call, cut by speech while it holds the
	// floor, ends cancelled.
	s.vad = &vadState{}
	cancel, id, _ := s.takeFloor()
	s.hearUplink(loud)
	s.speak(cancel, id, 0, &scriptedCall{id: "call_" + id, name: "set_intent", args: `{"value": "yes"}`}, nil)
	if n := cancels(); n != 1 {
		t.Errorf("speech over a reply that is only a tool call counted %d, want 1", n)
	}
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Status string `json:"status"`
			} `json:"response"`
		}
		if err := client.ReadJSON(&event); err != nil {
			t.Fatalf("no response.done: %v", err)
		}
		if event.Type == "response.done" {
			if event.Response.Status != "cancelled" {
				t.Errorf("the reply speech cut ended %q, want cancelled", event.Response.Status)
			}
			return
		}
	}
}
