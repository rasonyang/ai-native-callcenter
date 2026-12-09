// SPDX-License-Identifier: Apache-2.0

package httpapi

// A recording's backend and format are the contract's enums (#849): FS or S3,
// and WAV, upper case, as the server has always sent them. Each recording is
// booked the way ingestion books one, with the backend its storage names and
// the format the ledger defaults, and read back through GET /cdrs/{callId}.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/recording"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

func TestARecordingNamesItsBackendAndFormatAsTheContractsEnums(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	ctx := context.Background()

	callID := uuid.Must(uuid.NewV7())
	if _, err := f.st.Pool.Exec(ctx,
		`INSERT INTO cdrs (call_id, call_type, from_number, to_number, started_at, ended_at, status)
		 VALUES ($1, 'INBOUND', '18600000002', '95001', now() - interval '1 minute', now(), 'ANSWERED')`,
		callID); err != nil {
		t.Fatalf("seed a CDR: %v", err)
	}

	// One recording on each backend. Neither storage is reached: only the
	// name each gives itself is booked, as ingestion books it.
	want := map[string]api.RecordingBackend{}
	for _, cfg := range []recording.Config{
		{Backend: "FS", Dir: t.TempDir()},
		{Backend: "S3", S3Endpoint: "127.0.0.1:9", S3Bucket: "aicc-recordings"},
	} {
		storage, err := recording.New(cfg)
		if err != nil {
			t.Fatalf("%s storage: %v", cfg.Backend, err)
		}
		booked, err := f.st.Ledger().InsertRecording(ctx, store.Recording{
			CallID: callID, Backend: storage.Backend(), Bucket: storage.Bucket(),
			ObjectKey: "2026/12/09/" + callID.String() + ".wav", SizeBytes: 44 + 64_000,
		})
		if err != nil {
			t.Fatalf("book the %s recording: %v", cfg.Backend, err)
		}
		want[booked.ID.String()] = api.RecordingBackend(cfg.Backend)
	}

	got := f.do(call{method: http.MethodGet, path: "/cdrs/" + callID.String(), cookie: admin})
	if got.status != http.StatusOK {
		t.Fatalf("GET /cdrs/%s: %d %s", callID, got.status, got.body)
	}
	var detail api.CDRDetail
	if err := json.Unmarshal(got.body, &detail); err != nil {
		t.Fatalf("decode the call: %v", err)
	}
	if len(detail.Recordings) != len(want) {
		t.Fatalf("%d recordings, want %d", len(detail.Recordings), len(want))
	}
	for _, rec := range detail.Recordings {
		if !rec.Backend.Valid() || rec.Backend != want[rec.ID.String()] {
			t.Errorf("recording %s: backend %q, want %q, one of the contract's RecordingBackend",
				rec.ID, rec.Backend, want[rec.ID.String()])
		}
		if !rec.Format.Valid() || rec.Format != api.RecordingFormatWAV {
			t.Errorf("recording %s: format %q, want %q", rec.ID, rec.Format, api.RecordingFormatWAV)
		}
	}
}
