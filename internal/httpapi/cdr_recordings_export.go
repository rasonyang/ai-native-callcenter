// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"archive/zip"
	"encoding/csv"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// The recordings export (exportCDRRecordings): one zip archive holding the
// recordings of the calls a call-record filter selects, beside the CSV export
// and with the same filter.

// cdrExportMaxRecordings is the most recordings one archive holds. A filter
// that selects more is refused before the first byte.
const cdrExportMaxRecordings = 150

// The manifest's statuses, one per row.
const (
	manifestIncluded      = "INCLUDED"
	manifestNoRecording   = "NO_RECORDING"
	manifestAudioMissing  = "AUDIO_MISSING"
	cdrRecordingsCallsCSV = "calls.csv"
	cdrRecordingsManifest = "manifest.csv"
)

// cdrManifestHeader is manifest.csv's header row: fixed English, whatever the
// language of calls.csv.
var cdrManifestHeader = []string{"callId", "recordingId", "file", "status"}

// cdrRecordingsFileName names the archive for its window, as the CSV export
// names its file: recordings-<first day>-<last day>.zip in the deployment's
// zone.
func cdrRecordingsFileName(from, to time.Time, zone *time.Location) string {
	return "recordings-" + cdrExportDays(from, to, zone) + ".zip"
}

// cdrRecordingEntryName is the archive entry of a call's n-th recording
// (1-based): <start>_<callId>.wav, start being the call's start in the
// deployment's zone as YYYYMMDD-HHMMSS; the second and later recordings of one
// call carry _2, _3 before the extension.
func cdrRecordingEntryName(startedAt time.Time, callID uuid.UUID, n int, zone *time.Location) string {
	name := startedAt.In(zone).Format("20060102-150405") + "_" + callID.String()
	if n > 1 {
		name += "_" + strconv.Itoa(n)
	}
	return name + ".wav"
}

// manifestRow is what manifest.csv says of one call, or of one recording of a
// call that has several.
type manifestRow struct {
	callID      uuid.UUID
	recordingID uuid.UUID // uuid.Nil when the call has no stored recording
	file        string
	status      string
}

// recordingJob is one recording still to be copied into the archive.
type recordingJob struct {
	row       int // index into the manifest rows
	rec       store.Recording
	startedAt time.Time
}

// ExportCDRRecordings writes the recordings of every call the filters select
// as one zip archive.
//
// Everything that can refuse the export is checked before the status line:
// the window, the number of recordings (counted from the recordings still
// stored, with the filter listCDRs counts by) and the first batch of calls.
// The audit row is written there too, once the export is certain to start.
// After the first byte the archive streams: calls.csv as the calls are read,
// then one entry per recording opened from storage and closed before the next,
// then manifest.csv, always last. Memory holds one batch of calls and a row
// per call for the manifest, never audio. A failure after the first byte
// aborts the transfer, so a truncated archive cannot be taken for a whole one
// (it has no central directory either, so no reader opens it).
func (s *Server) ExportCDRRecordings(w http.ResponseWriter, r *http.Request, params api.ExportCDRRecordingsParams) {
	ctx := r.Context()
	zone := s.cfg.Location()
	csvParams := cdrExportParamsOf(params)
	if isCDRExportWindowTooLong(csvParams, zone) {
		writeCDRExportWindowTooLong(w)
		return
	}

	filter, ok := s.supervisedFilter(w, r, cdrExportFilterOf(csvParams))
	if !ok {
		return
	}
	totals, err := s.ledger.CountCDRs(ctx, filter)
	if err != nil {
		slog.ErrorContext(ctx, "cannot count the recordings to export", "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot export recordings", nil)
		return
	}
	if totals.RecordingCount > cdrExportMaxRecordings {
		writeError(w, http.StatusBadRequest, CodeValidationFailed,
			"an export holds at most 150 recordings; narrow the filters",
			map[string]any{"rule": "EXPORT_TOO_MANY_RECORDINGS",
				"maxRecordings": cdrExportMaxRecordings, "recordingCount": totals.RecordingCount})
		return
	}

	export := s.ledger.ExportCDRs(filter)
	batch, err := export.Next(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "cannot export recordings", "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot export recordings", nil)
		return
	}

	// Recorded before the first byte, as RevealExtensionPassword records a
	// disclosure: a failed write is logged loudly by writeAudit and does not
	// stop the export, because the audio is going out either way.
	if s.auditor != nil {
		s.writeAudit(r, "GET "+routePattern(r), "recordings", "", map[string]any{
			"filter":         cdrExportAuditFilter(params),
			"callCount":      totals.Total,
			"recordingCount": totals.RecordingCount,
			"recordingBytes": totals.RecordingBytes,
		})
	}

	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+cdrRecordingsFileName(params.From, params.To, zone)+`"`)
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	send := flusherOf(w)
	zw := zip.NewWriter(w)
	push := func() {
		_ = zw.Flush()
		if send != nil {
			send()
		}
	}
	now := time.Now()

	// calls.csv: what exportCDRs answers for the filter, written through the
	// same writer into a compressed entry.
	entry, err := zw.CreateHeader(&zip.FileHeader{Name: cdrRecordingsCallsCSV, Method: zip.Deflate, Modified: now})
	if err != nil {
		return
	}
	file := newCDRExportFile(entry, push, cdrExportLanguage(csvParams), zone, s.cfg.DefaultCountryCode)
	file.begin()

	var rows []manifestRow
	var jobs []recordingJob
	for len(batch) > 0 {
		if err := file.write(batch); err != nil {
			return // the client went away
		}
		ids := make([]uuid.UUID, len(batch))
		for i := range batch {
			ids[i] = batch[i].CallID
		}
		recs, err := s.ledger.LiveRecordingsOf(ctx, ids)
		if err != nil {
			s.abortRecordingsExport(r, "cannot read the recordings of a batch of calls", err, len(rows))
		}
		byCall := make(map[uuid.UUID][]store.Recording, len(recs))
		for _, rec := range recs {
			byCall[rec.CallID] = append(byCall[rec.CallID], rec)
		}
		for i := range batch {
			cdr := &batch[i]
			if len(byCall[cdr.CallID]) == 0 {
				rows = append(rows, manifestRow{callID: cdr.CallID, status: manifestNoRecording})
				continue
			}
			for n, rec := range byCall[cdr.CallID] {
				jobs = append(jobs, recordingJob{row: len(rows), rec: rec, startedAt: cdr.StartedAt})
				rows = append(rows, manifestRow{callID: cdr.CallID, recordingID: rec.ID, status: manifestIncluded,
					file: cdrRecordingEntryName(cdr.StartedAt, cdr.CallID, n+1, zone)})
			}
		}
		if batch, err = export.Next(ctx); err != nil {
			s.abortRecordingsExport(r, "cannot read the calls of a recordings export", err, len(rows))
		}
	}
	if err := file.end(); err != nil {
		return
	}

	// The audio, one recording at a time, each closed before the next.
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		isCopied, isGone := s.copyRecording(r, zw, rows[job.row].file, job)
		if isGone {
			return
		}
		if !isCopied {
			rows[job.row].status = manifestAudioMissing
		}
		push()
	}

	// manifest.csv, last: it says what the archive holds.
	manifest, err := zw.CreateHeader(&zip.FileHeader{Name: cdrRecordingsManifest, Method: zip.Deflate, Modified: now})
	if err != nil {
		return
	}
	out := csv.NewWriter(manifest)
	out.UseCRLF = true
	_ = out.Write(cdrManifestHeader)
	for _, row := range rows {
		recordingID := ""
		if row.recordingID != uuid.Nil {
			recordingID = row.recordingID.String()
		}
		entryName := row.file
		if row.status == manifestAudioMissing {
			entryName = "" // there is no entry of that name
		}
		_ = out.Write([]string{row.callID.String(), recordingID, guardFormula(entryName), row.status})
	}
	out.Flush()
	if out.Error() != nil {
		return
	}
	if err := zw.Close(); err != nil {
		return
	}
	if send != nil {
		send()
	}
}

// abortRecordingsExport ends a transfer that has begun and cannot go on.
func (s *Server) abortRecordingsExport(r *http.Request, what string, err error, rows int) {
	slog.ErrorContext(r.Context(), what+"; aborting the download", "error", err, "rowsWritten", rows)
	panic(http.ErrAbortHandler)
}

// copyRecording opens one recording from storage and writes it into the
// archive as an entry of its own. isCopied is false when the audio is no
// longer there (nothing was written for it); isGone is true when the client
// is. A read that fails once the entry has begun aborts the transfer.
func (s *Server) copyRecording(r *http.Request, zw *zip.Writer, name string, job recordingJob) (isCopied, isGone bool) {
	if s.recordings == nil {
		return false, false
	}
	audio, _, err := s.recordings.Open(r.Context(), job.rec.ObjectKey)
	if err != nil {
		slog.WarnContext(r.Context(), "a recording is no longer stored; skipping it in the export",
			"recordingId", job.rec.ID, "callId", job.rec.CallID, "error", err)
		return false, r.Context().Err() != nil
	}
	defer audio.Close()

	// Stored, not deflated: the entry streams at the cost of a copy, and the
	// archive's size is the sum of its recordings, which the audit row states.
	entry, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: job.startedAt})
	if err != nil {
		return false, true
	}
	src := &trackedReader{r: audio}
	if _, err := io.Copy(entry, src); err != nil {
		if src.err != nil && r.Context().Err() == nil {
			s.abortRecordingsExport(r, "cannot read a recording of an export", src.err, 0)
		}
		return false, true
	}
	return true, false
}

// trackedReader remembers a failed read, which tells a recording that broke
// from a client that went away: io.Copy reports both the same way.
type trackedReader struct {
	r   io.Reader
	err error
}

func (t *trackedReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		t.err = err
	}
	return n, err
}

// cdrExportAuditFilter is the filter of an export as the request gave it, for
// the audit row: only what was asked for, in the contract's names.
func cdrExportAuditFilter(p api.ExportCDRRecordingsParams) map[string]any {
	f := map[string]any{
		"from": p.From.Format(time.RFC3339),
		"to":   p.To.Format(time.RFC3339),
	}
	if p.Status != nil {
		f["status"] = string(*p.Status)
	}
	if p.LeadIntent != nil {
		intents := make([]string, 0, len(*p.LeadIntent))
		for _, intent := range *p.LeadIntent {
			if intent != "" {
				intents = append(intents, string(intent))
			}
		}
		if len(intents) > 0 {
			f["leadIntent"] = intents
		}
	}
	for name, v := range map[string]*string{"did": p.DID, "number": p.Number,
		"fromNumber": p.FromNumber, "toNumber": p.ToNumber} {
		if v != nil {
			f[name] = *v
		}
	}
	for name, v := range map[string]*uuid.UUID{"queueId": p.QueueID, "campaignId": p.CampaignID, "agentId": p.AgentID} {
		if v != nil {
			f[name] = v.String()
		}
	}
	if p.BillSecMin != nil {
		f["billSecMin"] = *p.BillSecMin
	}
	if p.BillSecMax != nil {
		f["billSecMax"] = *p.BillSecMax
	}
	if p.Language != nil {
		f["language"] = string(*p.Language)
	}
	return f
}
