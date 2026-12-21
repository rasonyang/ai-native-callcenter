// SPDX-License-Identifier: Apache-2.0

// Package mockprovider is a stand-in voice provider for load testing.
//
// It speaks the Realtime protocol over a WebSocket, which means the
// application reaches it the way it reaches any provider — through
// AICC_PROVIDER_ENDPOINT — and runs its real client against it: the same
// handshake, the same JSON, the same base64 audio path. Nothing in the
// application knows it is under test.
//
// That is deliberately different from the in-process fake design 06 §7
// imagined. A fake VoiceSession would have skipped exactly the layers a load
// test is meant to stress, and the endpoint override already exists as a
// documented extension point. What both designs share is the point of it: two
// hundred concurrent conversations with no wide-area network and no bill.
package mockprovider

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// Config shapes the conversation every session has. The defaults describe a
// provider that behaves well: it answers quickly and says something short.
type Config struct {
	// FirstAudio is the wait between accepting a turn and the first audio of
	// it. The application's own watchdog gives up at three seconds.
	FirstAudio time.Duration
	// TurnAudio is how much speech a turn is worth.
	TurnAudio time.Duration
	// TurnEvery is the gap between one turn ending and the next beginning —
	// the caller's share of the conversation.
	TurnEvery time.Duration
	// SpeechBefore is how long the caller is heard speaking before a turn.
	// Zero skips the speech events entirely.
	SpeechBefore time.Duration

	// DeltaAudio is how much audio rides in one delta, and DeltaPace how long
	// the provider waits between them. Real providers deliver a turn far
	// faster than it plays, which is what fills the application's send queue,
	// so the default is a burst rather than real time.
	DeltaAudio time.Duration
	DeltaPace  time.Duration

	// Scenario switches the server to scripted sessions (scenario.go). Nil is
	// the default mode: a turn on a timer, never a tool.
	Scenario *Scenario
	// VAD switches the default mode from turns on a timer to turns that answer
	// the uplink (vad.go): speech cancels the turn being made, and its end
	// earns a scripted transcript and reply.
	VAD *VAD
	// ResponseGrace is how long AWAIT_TOOL_RESULT waits for the
	// response.create that follows a tool result before continuing without
	// it. Default DefaultResponseGrace.
	ResponseGrace time.Duration

	// Refusals, when set, refuse sessions during setup the way a provider
	// refuses one for its quota: the upgrade is accepted, the client's first
	// message (its session.update) is read, and the socket is closed with
	// the refusal's code and text, as qwen closed production sessions with
	// 1007 and its quota text (#604, #652). Session n (counted from 1) gets
	// Refusals[(n-1) % len(Refusals)]. RefuseSessions refuses only the first
	// that many sessions and serves the rest; 0 refuses every session.
	Refusals       []Refusal
	RefuseSessions int

	Log *slog.Logger
}

// Refusal is a close frame a refused session gets.
type Refusal struct {
	Code int
	Text string
}

// ParseRefusal reads "CODE:TEXT", e.g. "1007:Requests rate limit exceeded,
// please try again later.". The code is one an endpoint may send (1000-4999,
// not 1004-1006 or 1015) and the text fits a close frame (at most 123 bytes).
func ParseRefusal(s string) (Refusal, error) {
	code, text, ok := strings.Cut(s, ":")
	n, err := strconv.Atoi(strings.TrimSpace(code))
	switch {
	case !ok || err != nil:
		return Refusal{}, fmt.Errorf("refusal %q: want CODE:TEXT", s)
	case n < 1000 || n > 4999 || n == 1004 || n == 1005 || n == 1006 || n == 1015:
		return Refusal{}, fmt.Errorf("refusal %q: close code %d cannot be sent", s, n)
	case len(text) > 123:
		return Refusal{}, fmt.Errorf("refusal %q: text of %d bytes, a close frame carries at most 123", s, len(text))
	}
	return Refusal{Code: n, Text: text}, nil
}

func (c *Config) applyDefaults() {
	if c.ResponseGrace <= 0 {
		c.ResponseGrace = DefaultResponseGrace
	}
	if c.FirstAudio <= 0 {
		c.FirstAudio = 400 * time.Millisecond
	}
	if c.TurnAudio <= 0 {
		c.TurnAudio = 4 * time.Second
	}
	if c.TurnEvery <= 0 {
		c.TurnEvery = 6 * time.Second
	}
	if c.DeltaAudio <= 0 {
		c.DeltaAudio = 100 * time.Millisecond
	}
	if c.DeltaPace < 0 {
		c.DeltaPace = 0
	}
	// Speech cancels only a turn still being made, so VAD mode makes its turns
	// in real time.
	if c.VAD != nil && c.DeltaPace == 0 {
		c.DeltaPace = c.DeltaAudio
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Server accepts Realtime sessions. One instance serves every call.
type Server struct {
	cfg      Config
	upgrader websocket.Upgrader

	sessions atomic.Int64
	peak     atomic.Int64
	total    atomic.Int64
	turns    atomic.Int64
	cut      atomic.Int64 // turns that ended without a completion
	audioSec atomic.Int64 // milliseconds of audio sent, summed

	// Scenario mode.
	toolCalls     atomic.Int64 // tool requests sent
	toolResults   atomic.Int64 // tool results received
	scriptsDone   atomic.Int64
	scriptsFailed atomic.Int64
	unmatched     atomic.Int64 // sessions no script claimed
	// textRequests counts POST /v1/chat/completions requests, the lead
	// judge's text model's stand-in.
	textRequests atomic.Int64
	// resultsWithoutCreate counts awaited results with no response.create
	// after them inside the grace period.
	resultsWithoutCreate atomic.Int64
	refused              atomic.Int64 // sessions closed with a Refusal

	// meters are the uplink meters of the most recent sessions, oldest first.
	metersMu sync.Mutex
	meters   []*uplinkMeter
}

// New prepares a server. The audio it speaks is built once here and shared:
// two hundred sessions saying the same thing need one copy of it.
func New(cfg Config) *Server {
	cfg.applyDefaults()
	return &Server{
		cfg: cfg,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(*http.Request) bool { return true },
		},
	}
}

// Stats reports what the server has served.
type Stats struct {
	Live     int64   `json:"live"`
	Peak     int64   `json:"peak"`
	Total    int64   `json:"total"`
	Turns    int64   `json:"turns"`
	Cut      int64   `json:"cut"`
	AudioSec float64 `json:"audioSec"`

	// Scenario mode only.
	ToolCalls     int64 `json:"toolCalls"`
	ToolResults   int64 `json:"toolResults"`
	ScriptsDone   int64 `json:"scriptsDone"`
	ScriptsFailed int64 `json:"scriptsFailed"`
	Unmatched     int64 `json:"unmatched"`
	// ResultsWithoutCreate counts tool results the script continued past
	// after the grace period, with no response.create following.
	ResultsWithoutCreate int64 `json:"resultsWithoutCreate"`
	// Refused counts the sessions closed during setup with a Refusal.
	Refused int64 `json:"refused"`
	// TextRequests counts requests to the mocked text-model endpoint.
	TextRequests int64 `json:"textRequests"`

	// Sessions is what each of the most recent sessions heard of the
	// application's uplink; served only by GET StatsPath?sessions=1, never by
	// Stats, which a load run polls.
	Sessions []SessionStat `json:"sessions,omitempty"`
}

// SessionStats is the uplink record of the most recent sessions (at most
// maxSessionStats), oldest first.
func (s *Server) SessionStats() []SessionStat {
	s.metersMu.Lock()
	meters := append([]*uplinkMeter(nil), s.meters...)
	s.metersMu.Unlock()
	out := make([]SessionStat, 0, len(meters))
	for _, m := range meters {
		out = append(out, m.snapshot())
	}
	return out
}

func (s *Server) addMeter(m *uplinkMeter) {
	s.metersMu.Lock()
	defer s.metersMu.Unlock()
	if len(s.meters) >= maxSessionStats {
		s.meters = append(s.meters[:0], s.meters[1:]...)
	}
	s.meters = append(s.meters, m)
}

func (s *Server) Stats() Stats {
	return Stats{
		Live:     s.sessions.Load(),
		Peak:     s.peak.Load(),
		Total:    s.total.Load(),
		Turns:    s.turns.Load(),
		Cut:      s.cut.Load(),
		AudioSec: float64(s.audioSec.Load()) / 1000,

		ToolCalls:     s.toolCalls.Load(),
		ToolResults:   s.toolResults.Load(),
		ScriptsDone:   s.scriptsDone.Load(),
		ScriptsFailed: s.scriptsFailed.Load(),
		Unmatched:     s.unmatched.Load(),

		ResultsWithoutCreate: s.resultsWithoutCreate.Load(),
		Refused:              s.refused.Load(),
		TextRequests:         s.textRequests.Load(),
	}
}

// StatsPath is where Handler serves the counters as JSON. Real providers have
// no such path, so a session can never be mistaken for a stats request.
const StatsPath = "/_stats"

// Handler is the server as the application reaches it, plus a read-only
// GET StatsPath that reports Stats as JSON, so a test outside the process can
// ask how many sessions were ever opened, and the text-model stand-in the
// lead judge reaches at /v1/chat/completions.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+StatsPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		stats := s.Stats()
		if r.URL.Query().Get("sessions") == "1" {
			stats.Sessions = s.SessionStats()
		}
		_ = json.NewEncoder(w).Encode(stats)
	})
	mux.HandleFunc("POST /v1/chat/completions", s.chatCompletions)
	mux.Handle("/", s)
	return mux
}

// TextVerdict is the fixed verdict the mock text model answers for every
// request. It is a valid lead verdict, so a call the lead judge sends here is
// settled rather than refused.
const TextVerdict = `{"verdict":"CONFIRMED","reason":"The mock text model confirmed the lead."}`

// chatCompletions answers one fixed verdict to any Chat Completions request,
// the way the lead judge's textllm client expects (choices[0].message.content),
// and counts it in Stats.TextRequests.
func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	s.textRequests.Add(1)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": TextVerdict}}},
	})
}

// ServeHTTP upgrades any path to a session. Real providers select the model
// from the query string; this one answers for whatever it is asked.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.cfg.Log.Warn("mockprovider: upgrade failed", "error", err)
		return
	}
	live := s.sessions.Add(1)
	seq := s.total.Add(1)
	for {
		peak := s.peak.Load()
		if live <= peak || s.peak.CompareAndSwap(peak, live) {
			break
		}
	}
	defer s.sessions.Add(-1)

	if n := len(s.cfg.Refusals); n > 0 && (s.cfg.RefuseSessions <= 0 || seq <= int64(s.cfg.RefuseSessions)) {
		s.refuse(conn, seq, s.cfg.Refusals[(seq-1)%int64(n)])
		return
	}

	sess := newSession(s, conn)
	sess.meter = newUplinkMeter(seq)
	s.addMeter(sess.meter)
	defer sess.meter.close()
	if s.cfg.VAD != nil {
		sess.vad = &vadState{}
	}
	sess.run()
}

// refuse closes a session during setup with the refusal's code and text,
// after the client's first message, and waits briefly for its close reply.
func (s *Server) refuse(conn *websocket.Conn, seq int64, r Refusal) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, _ = conn.ReadMessage()
	s.refused.Add(1)
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(r.Code, r.Text),
		time.Now().Add(2*time.Second))
	s.cfg.Log.Warn("mockprovider: session refused", "session", seq, "code", r.Code, "text", r.Text)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// session is one conversation.
type session struct {
	server *Server
	conn   *websocket.Conn
	log    *slog.Logger

	writeMu sync.Mutex

	mu        sync.Mutex
	responded int
	// cancelTurn stops the turn in flight, if any: it is the floor.
	cancelTurn chan struct{}

	done chan struct{}

	// scn is set in scenario mode only.
	scn *scenarioState

	// meter measures the application's uplink.
	meter *uplinkMeter

	// vad is the session's speech detection, set in VAD mode only and used
	// by the read loop alone.
	vad *vadState
}

func newSession(server *Server, conn *websocket.Conn) *session {
	s := &session{
		server: server,
		conn:   conn,
		log:    server.cfg.Log,
		done:   make(chan struct{}),
	}
	if server.cfg.Scenario != nil {
		s.scn = &scenarioState{results: make(chan scnSignal, 16)}
	}
	return s
}

func (s *session) run() {
	defer s.conn.Close()
	defer close(s.done)

	s.send(map[string]any{"type": "session.created", "session": map[string]any{"id": "mock"}})

	// The caller drives the first turn; after that the provider drives them,
	// the way server-side turn detection does: on a timer, or in VAD mode on
	// the speech it hears.
	if s.scn == nil && s.vad == nil {
		go s.converse()
	}

	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		var event struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(data, &event) != nil {
			continue
		}
		switch event.Type {
		case "input_audio_buffer.append":
			levels := s.meter.noteAppend(data)
			if s.vad != nil {
				s.hearUplink(levels)
			}
		case "session.update":
			s.meter.noteSessionUpdate(data)
		case "response.create":
			s.meter.noteResponseCreate(data)
		case "conversation.item.create":
			s.meter.noteToolOutput(data)
		}
		if s.scn != nil && s.observe(event.Type, data) {
			continue
		}
		switch event.Type {
		case "session.update":
			s.send(map[string]any{"type": "session.updated", "session": map[string]any{"id": "mock"}})
		case "response.create":
			go func() {
				if !s.respond() {
					s.refuseCreate()
				}
			}()
		case "response.cancel":
			s.stopTurn()
		default:
			// input_audio_buffer.append, conversation.item.*: the uplink is
			// read and dropped. Counting it would be the only reason to keep
			// it, and the socket read already did the work that costs.
		}
	}
}

// converse produces a turn every TurnEvery, the way a provider with its own
// turn detection does once the caller stops speaking.
func (s *session) converse() {
	ticker := time.NewTicker(s.server.cfg.TurnEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.respond() // a turn in flight already answers the caller
		}
	}
}

// respond plays one turn: speech detected, a response created, audio, done.
// It reports false, having done nothing, when another response holds the
// floor.
func (s *session) respond() bool {
	cfg := s.server.cfg
	cancel, id, ok := s.takeFloor()
	if !ok {
		return false
	}
	defer s.giveFloor(cancel)

	if cfg.SpeechBefore > 0 {
		s.send(map[string]any{"type": "input_audio_buffer.speech_started"})
		if !s.wait(cfg.SpeechBefore, cancel) {
			s.server.cut.Add(1)
			return true
		}
		s.send(map[string]any{"type": "input_audio_buffer.speech_stopped"})
	}
	s.speak(cancel, id, cfg.TurnAudio, nil, nil)
	return true
}

// refuseCreate answers a response.create that found another response holding
// the floor the way OpenAI does: an error, and no response. In VAD mode the
// mock's own reply to an utterance can hold it.
func (s *session) refuseCreate() {
	s.log.Info("mockprovider: a response.create found a response in progress; refused")
	s.send(map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "code": "conversation_already_has_active_response",
		"message": "Conversation already has an active response in progress. " +
			"Wait until the response is finished before creating a new one.",
	}})
}

// takeFloor starts a response when no other is being made, and names it.
func (s *session) takeFloor() (cancel chan struct{}, id string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelTurn != nil {
		return nil, "", false
	}
	s.cancelTurn = make(chan struct{})
	s.responded++
	return s.cancelTurn, fmt.Sprintf("resp_%d", s.responded), true
}

// giveFloor ends the response's hold on the floor, if it still has it, and
// reports whether the response was cancelled. Under the floor's lock, as
// stopTurn's cancel is: a cancel either lands while the response holds the
// floor, and the response ends cancelled, or finds the floor given back and
// cancels nothing.
func (s *session) giveFloor(cancel chan struct{}) (isCancelled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelTurn == cancel {
		s.cancelTurn = nil
	}
	select {
	case <-cancel:
		return true
	default:
		return false
	}
}

// speak makes the response that holds the floor: created, the tool call if
// there is one, then heard if set (VAD mode's transcript), speech of the
// given length, and done. A cancel ends it with response.done cancelled,
// whenever it lands before the floor is given back, also in a response that
// is only a tool call. The floor is given back before the last response.done,
// so a response.create the application sends on reading it finds the floor
// free.
func (s *session) speak(cancel chan struct{}, id string, speech time.Duration, call *scriptedCall, heard func()) {
	cfg := s.server.cfg
	s.send(map[string]any{"type": "response.created", "response": map[string]any{"id": id}})
	done := map[string]any{
		"id": id, "status": "completed",
		"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
	}
	if call != nil {
		done["output"] = []any{s.callTool("item_"+id+"_call", call)}
	}
	if heard != nil {
		heard()
	}

	if speech > 0 {
		s.send(map[string]any{
			"type": "response.output_item.added",
			"item": map[string]any{"id": "item_" + id, "type": "message"},
		})
		if !s.wait(cfg.FirstAudio, cancel) {
			s.server.cut.Add(1)
			s.log.Warn("mockprovider: turn cut before any audio", "response", id)
			s.endCancelled(cancel, id)
			return
		}
		encoded := base64.StdEncoding.EncodeToString(deltaFrame(cfg.DeltaAudio, s.meter.outputRate()))
		for range max(1, int(speech/cfg.DeltaAudio)) {
			if err := s.send(map[string]any{
				"type": "response.output_audio.delta", "delta": encoded,
			}); err != nil {
				s.server.cut.Add(1)
				s.log.Warn("mockprovider: write failed mid-turn", "response", id, "error", err)
				return
			}
			s.server.audioSec.Add(cfg.DeltaAudio.Milliseconds())
			if cfg.DeltaPace > 0 && !s.wait(cfg.DeltaPace, cancel) {
				s.server.cut.Add(1)
				s.endCancelled(cancel, id)
				return
			}
			select {
			case <-cancel:
				s.endCancelled(cancel, id)
				return
			default:
			}
		}
		s.send(map[string]any{
			"type": "response.output_audio_transcript.done", "transcript": "mock turn",
		})
	}

	if s.endCancelled(cancel, id) {
		return
	}
	s.send(map[string]any{"type": "response.done", "response": done})
	s.server.turns.Add(1)
}

// endCancelled gives the floor back and, when the response was cancelled,
// settles it the way a provider does, with the response.done that names the
// cancel; it reports whether it did. A wait the session's end cut short sends
// nothing.
func (s *session) endCancelled(cancel chan struct{}, id string) bool {
	if !s.giveFloor(cancel) {
		return false
	}
	s.send(map[string]any{
		"type":     "response.done",
		"response": map[string]any{"id": id, "status": "cancelled"},
	})
	return true
}

// stopTurn cancels the turn in flight, and reports whether it did: false when
// there is none or its cancel has already been asked for. A provider that
// ignored a cancel would leave the model talking over the caller, which is
// the bug this exercises.
func (s *session) stopTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelTurn == nil {
		return false
	}
	select {
	case <-s.cancelTurn:
		return false
	default:
		close(s.cancelTurn)
		return true
	}
}

// wait sleeps unless the turn is cancelled or the session ends first.
func (s *session) wait(d time.Duration, cancel chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-cancel:
		return false
	case <-s.done:
		return false
	}
}

func (s *session) send(payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

// deltaFrame is one delta's worth of audio: a 440 Hz tone, so anyone
// listening to a load test hears something recognisable rather than silence
// or noise. rate 0 is µ-law; any other is PCM16 at that rate, for a session
// that declared "audio/pcm" output (the gateway's 24 kHz). Built once per size
// and shared.
var deltaFrames sync.Map // deltaFrameKey -> []byte

type deltaFrameKey struct {
	d    time.Duration
	rate int
}

func deltaFrame(d time.Duration, rate int) []byte {
	key := deltaFrameKey{d, rate}
	if cached, ok := deltaFrames.Load(key); ok {
		return cached.([]byte)
	}
	toneRate := cmp.Or(rate, media.RateTelephone)
	pcm := make([]int16, int(d.Seconds()*float64(toneRate)))
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(toneRate)))
	}
	frame := media.PCM16ToBytes(nil, pcm)
	if rate == 0 {
		converter, err := media.NewConverter(
			media.PCM16Format(media.RateTelephone), media.G711Format(media.LawMu))
		if err != nil {
			panic(err) // both formats are constants; this cannot fail
		}
		frame = converter.Convert(make([]byte, 0, len(pcm)), frame)
	}
	deltaFrames.Store(key, frame)
	return frame
}
