//go:build devprobe

// SPDX-License-Identifier: Apache-2.0

package postcall

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/recording"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

// Dev probe for #523: real S3 backend against the dev SeaweedFS, real
// PostgreSQL ledger, real CDRAssembler hangup and sweep paths, and a fake
// recognizer in place of the paid post-call vendor.
//
// Run against the dev stack (PostgreSQL on 127.0.0.1:5432, SeaweedFS S3 on
// 127.0.0.1:8333), with synthetic rows and objects cleaned up afterwards:
//
//	AICC_TEST_DATABASE_URL='postgres://aicc:aicc@127.0.0.1:5432/aicc?sslmode=disable' \
//	  go test -tags devprobe -run TestDevProbeSweptRecordingReachesPostCallTranscription -v ./internal/postcall/

type devLogLine struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type devLogCapture struct {
	mu    sync.Mutex
	lines []devLogLine
}

func (c *devLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *devLogCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *devLogCapture) WithGroup(string) slog.Handler            { return c }
func (c *devLogCapture) Handle(_ context.Context, r slog.Record) error {
	l := devLogLine{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool { l.attrs[a.Key] = a.Value.Any(); return true })
	c.mu.Lock()
	c.lines = append(c.lines, l)
	c.mu.Unlock()
	return nil
}

func (c *devLogCapture) has(level slog.Level, msg string, callID uuid.UUID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lines {
		if l.level == level && l.msg == msg && l.attrs["callId"] == callID {
			return true
		}
	}
	return false
}

func (c *devLogCapture) count(level slog.Level, msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, l := range c.lines {
		if l.level == level && l.msg == msg {
			n++
		}
	}
	return n
}

func (c *devLogCapture) reasonClasses(msg string) map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	for _, l := range c.lines {
		if l.msg == msg {
			out[toString(l.attrs["reasonClass"])]++
		}
	}
	return out
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

type devFakeRecognizer struct {
	mu    sync.Mutex
	calls int
}

func (r *devFakeRecognizer) Model() string { return "dev-fake-asr" }
func (r *devFakeRecognizer) Recognize(_ context.Context, _ transcribe.BatchRequest) (transcribe.BatchResult, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return transcribe.BatchResult{
		Language: "en",
		Sentences: []transcribe.BatchSentence{
			{Text: "hello", StartMs: 0, EndMs: 500},
		},
	}, nil
}

func (r *devFakeRecognizer) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func devTimePtr(t time.Time) *time.Time { return &t }

func devStereoWAV(seconds, rate int) []byte {
	n := rate * seconds
	interleaved := make([]int16, 0, n*2)
	for i := 0; i < n; i++ {
		interleaved = append(interleaved, 1000, -1000)
	}
	b := transcribe.EncodeWAV(interleaved, rate)
	binary.LittleEndian.PutUint16(b[22:24], 2)
	binary.LittleEndian.PutUint32(b[28:32], uint32(rate*4))
	binary.LittleEndian.PutUint16(b[32:34], 4)
	return b
}

func devWriteSpool(t *testing.T, root, key string, data []byte, mtime time.Time) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(full, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return full
}

func devWait(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestDevProbeSweptRecordingReachesPostCallTranscription(t *testing.T) {
	dbURL := os.Getenv("AICC_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Fatal("set AICC_TEST_DATABASE_URL to the dev PostgreSQL")
	}
	endpoint := os.Getenv("AICC_S3_ENDPOINT")
	if endpoint == "" {
		endpoint = "127.0.0.1:8333"
	}
	bucket := os.Getenv("AICC_S3_BUCKET")
	if bucket == "" {
		bucket = "aicc-recordings"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	st, err := store.Open(ctx, dbURL, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	spool := t.TempDir()
	bad, err := recording.New(recording.Config{
		Backend: "S3", Dir: spool,
		S3Endpoint: "127.0.0.1:1", S3Bucket: bucket,
		S3AccessKey: os.Getenv("AICC_S3_ACCESS_KEY"), S3SecretKey: os.Getenv("AICC_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	good, err := recording.New(recording.Config{
		Backend: "S3", Dir: spool,
		S3Endpoint: endpoint, S3Bucket: bucket,
		S3AccessKey: os.Getenv("AICC_S3_ACCESS_KEY"), S3SecretKey: os.Getenv("AICC_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	type bucketEnsurer interface{ EnsureBucket(context.Context) error }
	if e, ok := good.(bucketEnsurer); ok {
		if err := e.EnsureBucket(ctx); err != nil {
			t.Fatalf("ensure bucket: %v", err)
		}
	}

	now := time.Now()
	callA, callB, callC := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	agentID := uuid.Must(uuid.NewV7())
	startA := now.Add(-10 * time.Minute).Truncate(time.Second)
	startB := now.Add(-11 * time.Minute).Truncate(time.Second)
	startC := now.Add(-12 * time.Minute).Truncate(time.Second)
	endA, endB, endC := startA.Add(60*time.Second), startB.Add(120*time.Second), startC.Add(90*time.Second)

	// A: bot-only call that should be transcribed.
	snapA := telephony.Snapshot{
		CallID: callA, CallType: events.CallTypeInbound,
		CreatedAt: startA, EndedAt: devTimePtr(endA),
		IsRecordingStarted: true,
		Bot:                telephony.BotShare{Sec: 59, DID: "95001", IsStamped: true},
		Parties: []telephony.PartySnapshot{
			{Role: telephony.RoleOriginator, Number: "13800138000", ChannelID: "caller-a",
				AnsweredAt: devTimePtr(startA), ReleasedAt: devTimePtr(endA)},
			{Role: telephony.RoleTarget, Number: "95001", ChannelID: "bot-a", IsBotLeg: true,
				CreatedAt: startA.Add(time.Second), AnsweredAt: devTimePtr(startA.Add(time.Second)),
				ReleasedAt: devTimePtr(endA),
				Bridges: []telephony.BridgeSpan{{OtherChannelID: "caller-a",
					StartedAt: startA.Add(time.Second), EndedAt: endA}}},
		},
	}

	// B: bot handover to an answered agent whose live transcript covers all
	// three speakers; the sweep must book it but offer no transcription.
	botB := telephony.PartySnapshot{Role: telephony.RoleTarget, Number: "95001", ChannelID: "bot-b",
		IsBotLeg: true, CreatedAt: startB.Add(time.Second),
		AnsweredAt: devTimePtr(startB.Add(time.Second)), ReleasedAt: devTimePtr(startB.Add(30 * time.Second)),
		Bridges: []telephony.BridgeSpan{{OtherChannelID: "caller-b",
			StartedAt: startB.Add(time.Second), EndedAt: startB.Add(30 * time.Second)}}}
	agentB := telephony.PartySnapshot{Role: telephony.RoleTarget, Number: "1008", ChannelID: "agent-b",
		AgentID: &agentID, ExtensionNumber: "1008", CreatedAt: startB.Add(30 * time.Second),
		AnsweredAt: devTimePtr(startB.Add(32 * time.Second)), ReleasedAt: devTimePtr(endB),
		Bridges: []telephony.BridgeSpan{{OtherChannelID: "caller-b",
			StartedAt: startB.Add(32 * time.Second), EndedAt: endB}}}
	snapB := telephony.Snapshot{
		CallID: callB, CallType: events.CallTypeInbound,
		CreatedAt: startB, EndedAt: devTimePtr(endB),
		IsRecordingStarted: true,
		Bot:                telephony.BotShare{Sec: 29, DID: "95001", IsStamped: true},
		Parties: []telephony.PartySnapshot{
			{Role: telephony.RoleOriginator, Number: "13800138000", ChannelID: "caller-b",
				AnsweredAt: devTimePtr(startB), ReleasedAt: devTimePtr(endB)},
			botB, agentB,
		},
	}

	// C: the review's rung-but-never-answered agent shape. Its CDR names the
	// agent in agent_ids without a primary_agent_id, and the live transcript
	// has only CUSTOMER and BOT, which covers the call when hadHuman is false.
	ringingAgentC := telephony.PartySnapshot{Role: telephony.RoleTarget, Number: "1008", ChannelID: "agent-c",
		AgentID: &agentID, ExtensionNumber: "1008", CreatedAt: startC.Add(30 * time.Second),
		ReleasedAt: devTimePtr(startC.Add(45 * time.Second))}
	snapC := telephony.Snapshot{
		CallID: callC, CallType: events.CallTypeInbound,
		CreatedAt: startC, EndedAt: devTimePtr(endC),
		IsRecordingStarted: true,
		Bot:                telephony.BotShare{Sec: 29, DID: "95001", IsStamped: true},
		Parties: []telephony.PartySnapshot{
			{Role: telephony.RoleOriginator, Number: "13800138000", ChannelID: "caller-c",
				AnsweredAt: devTimePtr(startC), ReleasedAt: devTimePtr(endC)},
			{Role: telephony.RoleTarget, Number: "95001", ChannelID: "bot-c", IsBotLeg: true,
				CreatedAt: startC.Add(time.Second), AnsweredAt: devTimePtr(startC.Add(time.Second)),
				ReleasedAt: devTimePtr(startC.Add(30 * time.Second)),
				Bridges: []telephony.BridgeSpan{{OtherChannelID: "caller-c",
					StartedAt: startC.Add(time.Second), EndedAt: startC.Add(30 * time.Second)}}},
			ringingAgentC,
		},
	}

	ids := []uuid.UUID{callA, callB, callC}
	keys := []string{
		recording.Key(startA, callA.String()),
		recording.Key(startB, callB.String()),
		recording.Key(startC, callC.String()),
	}
	files := []string{
		devWriteSpool(t, spool, keys[0], devStereoWAV(30, 8000), startA),
		devWriteSpool(t, spool, keys[1], devStereoWAV(30, 8000), startB),
		devWriteSpool(t, spool, keys[2], devStereoWAV(30, 8000), startC),
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		for _, key := range keys {
			if err := good.Delete(cleanCtx, key); err != nil {
				t.Logf("cleanup delete object %s: %v", key, err)
			}
		}
		for _, q := range []string{
			`DELETE FROM call_transcription_segments WHERE call_id = ANY($1::uuid[])`,
			`DELETE FROM call_transcriptions WHERE call_id = ANY($1::uuid[])`,
			`DELETE FROM transcripts WHERE call_id = ANY($1::uuid[])`,
			`DELETE FROM recordings WHERE call_id = ANY($1::uuid[])`,
			`DELETE FROM cdrs WHERE call_id = ANY($1::uuid[])`,
		} {
			if _, err := st.Pool.Exec(cleanCtx, q, ids); err != nil {
				t.Logf("cleanup query %q: %v", q, err)
			}
		}
	})

	// Hangup path: storage points at a closed port, so all three bookings
	// fail and leave their spool files in place.
	badLogs := &devLogCapture{}
	hangup := telephony.NewCDRAssembler(st.Ledger(), nil, bad, slog.New(badLogs))
	for _, snap := range []telephony.Snapshot{snapA, snapB, snapC} {
		hangup.CallFinished(snap)
	}
	devWait(t, 60*time.Second, "three failed hangup ingests", func() bool {
		return badLogs.count(slog.LevelError, "recording not ingested") == 3
	})
	t.Logf("hangup failures by reasonClass: %v", badLogs.reasonClasses("recording not ingested"))
	booked, err := st.Ledger().BookedRecordingCallIDs(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(booked) != 0 {
		t.Fatalf("recordings booked at hangup: %v, want none", booked)
	}
	for _, full := range files {
		if _, err := os.Stat(full); err != nil {
			t.Fatalf("spool file %s left the spool after a failed booking: %v", full, err)
		}
	}
	cdrA, err := st.Ledger().GetCDR(ctx, callA)
	if err != nil || cdrA.BotSec == 0 {
		t.Fatalf("call A CDR bot_sec = %d, %v; want a bot-only row", cdrA.BotSec, err)
	}
	cdrB, err := st.Ledger().GetCDR(ctx, callB)
	if err != nil || cdrB.BotSec == 0 || cdrB.PrimaryAgentID == nil || *cdrB.PrimaryAgentID != agentID {
		t.Fatalf("call B CDR bot_sec=%d primary=%v, %v; want bot and answered agent", cdrB.BotSec, cdrB.PrimaryAgentID, err)
	}
	cdrC, err := st.Ledger().GetCDR(ctx, callC)
	if err != nil || cdrC.BotSec == 0 || cdrC.PrimaryAgentID != nil || !slices.Contains(cdrC.AgentIDs, agentID) {
		t.Fatalf("call C CDR bot_sec=%d primary=%v agents=%v, %v; want bot and rung-but-unanswered agent",
			cdrC.BotSec, cdrC.PrimaryAgentID, cdrC.AgentIDs, err)
	}
	t.Logf("CDR shapes: A bot-only bot_sec=%d; B bot_sec=%d primary=%s; C bot_sec=%d primary=nil agents=%d",
		cdrA.BotSec, cdrB.BotSec, *cdrB.PrimaryAgentID, cdrC.BotSec, len(cdrC.AgentIDs))

	// Live transcript lines before the sweep: B covers every speaker, C covers
	// the bot-only shape when the rung agent is not counted as answered.
	for i, sp := range []string{store.SpeakerCustomer, store.SpeakerBot, store.SpeakerHumanAgent} {
		line := store.TranscriptLine{
			Seq: i + 1, OccurredAt: now, Speaker: sp, Kind: store.TranscriptKindText,
			Source: store.TranscriptSourceModel,
		}
		if err := st.Ledger().InsertTranscriptLine(ctx, callB, line); err != nil {
			t.Fatal(err)
		}
	}
	for i, sp := range []string{store.SpeakerCustomer, store.SpeakerBot} {
		line := store.TranscriptLine{
			Seq: i + 1, OccurredAt: now, Speaker: sp, Kind: store.TranscriptKindText,
			Source: store.TranscriptSourceModel,
		}
		if err := st.Ledger().InsertTranscriptLine(ctx, callC, line); err != nil {
			t.Fatal(err)
		}
	}

	// The real post-call service with a fake recognizer, started before the
	// sweep so an accepted offer is claimed and finished by its own worker.
	rec := &devFakeRecognizer{}
	postLogs := &devLogCapture{}
	svc := New(Config{MinDurationSec: 10, MaxDurationSec: 3600, Concurrency: 1, MaxAttempts: 1},
		st.Ledger(), good, rec, slog.New(postLogs))
	svc.settle = 10 * time.Millisecond
	svc.poll = 25 * time.Millisecond
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer svc.Stop()

	// Sweep path: storage now points at the dev SeaweedFS.
	sweepLogs := &devLogCapture{}
	sweep := telephony.NewCDRAssembler(st.Ledger(), nil, good, slog.New(sweepLogs))
	sweep.SetRecordingOffer(svc)
	sweep.SweepSpool(ctx)

	devWait(t, 30*time.Second, "the sweep offers and the fake recognizer finishes call A", func() bool {
		return postLogs.has(slog.LevelInfo, "post-call transcription: queued", callA) &&
			postLogs.has(slog.LevelInfo, "post-call transcription: skipped", callB) &&
			postLogs.has(slog.LevelInfo, "post-call transcription: skipped", callC) &&
			postLogs.has(slog.LevelInfo, "post-call transcription: done", callA)
	})
	if got := sweepLogs.count(slog.LevelInfo, "recording booked from the spool"); got != 3 {
		t.Errorf("sweep booked %d recordings, want 3", got)
	}

	for i, id := range ids {
		cdr, err := st.Ledger().GetCDR(ctx, id)
		if err != nil {
			t.Fatalf("call %s CDR: %v", id, err)
		}
		if !cdr.HasRecording {
			t.Errorf("call %s cdr.has_recording is false after the sweep", id)
		}
		recs, err := st.Ledger().RecordingsByCall(ctx, id)
		if err != nil || len(recs) != 1 {
			t.Errorf("call %s recordings = %d, %v; want one", id, len(recs), err)
		}
		if _, err := os.Stat(files[i]); !os.IsNotExist(err) {
			t.Errorf("call %s spool file survived release: %v", id, err)
		}
		r, size, err := good.Open(ctx, keys[i])
		if err != nil {
			t.Fatalf("call %s object in S3: %v", id, err)
		}
		head := make([]byte, 4)
		_, readErr := io.ReadFull(r, head)
		r.Close()
		if readErr != nil || string(head) != "RIFF" || size != int64(len(devStereoWAV(30, 8000))) {
			t.Errorf("call %s S3 object head=%q size=%d readErr=%v", id, head, size, readErr)
		}
	}

	run, err := st.Ledger().GetTranscription(ctx, callA)
	if err != nil {
		t.Fatalf("call A transcription row: %v", err)
	}
	if run.Status != store.TranscriptionDone || run.Model != rec.Model() || run.Attempts != 1 {
		t.Errorf("call A transcription = %+v, want DONE by %s on attempt 1", run, rec.Model())
	}
	segs, err := st.Ledger().TranscriptionSegments(ctx, callA)
	if err != nil || len(segs) == 0 {
		t.Errorf("call A segments = %d, %v; want at least one", len(segs), err)
	}
	for _, id := range []uuid.UUID{callB, callC} {
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM call_transcriptions WHERE call_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("call %s has %d transcription rows, want none", id, n)
		}
	}
	t.Logf("call A: transcription %s (%s, segments=%d, recognizer calls=%d)",
		run.Status, run.Model, len(segs), rec.count())
	t.Logf("calls B and C: booked and released, no call_transcriptions row")
}
