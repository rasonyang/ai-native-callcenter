// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/csv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// The call-record export (exportCDRs): what its file holds and how each cell
// is written. The operation itself is ExportCDRs in ledger_handlers.go.

// cdrExportMaxMonths is the widest window one export covers, in calendar
// months of the deployment's time zone.
const cdrExportMaxMonths = 2

// cdrExportHeaders are the header row, in column order, per language. The two
// start columns take the zone's name (%s).
var cdrExportHeaders = map[string][]string{
	"en": {
		"Call ID", "Start date (%s)", "Start time (%s)", "Call type",
		"Caller number", "Called number", "Status", "Hangup cause",
		"Ring duration (s)", "Talk duration (s)", "Billed duration (s)", "Total duration (s)",
		"Campaign ID", "Lead intent",
	},
	"zh": {
		"通话 ID", "开始日期（%s）", "开始时间（%s）", "通话类型",
		"主叫号码", "被叫号码", "状态", "挂断原因",
		"振铃时长（秒）", "通话时长（秒）", "计费时长（秒）", "总时长（秒）",
		"活动 ID", "意向",
	},
}

// cdrExportParamsOf is exportCDRRecordings' parameters as exportCDRs' own: the
// two operations take the same filter, so the recordings archive selects what
// the CSV does through the one conversion.
func cdrExportParamsOf(p api.ExportCDRRecordingsParams) api.ExportCDRsParams {
	out := api.ExportCDRsParams{
		Status: p.Status, LeadIntent: p.LeadIntent, DID: p.DID, Number: p.Number,
		FromNumber: p.FromNumber, ToNumber: p.ToNumber,
		From: p.From, To: p.To, QueueID: p.QueueID, CampaignID: p.CampaignID, AgentID: p.AgentID,
		BillSecMin: p.BillSecMin, BillSecMax: p.BillSecMax, AcceptLanguage: p.AcceptLanguage,
	}
	if p.Language != nil {
		lang := api.ExportCDRsParamsLanguage(*p.Language)
		out.Language = &lang
	}
	return out
}

// cdrExportFilterOf is the ledger filter of both exports.
func cdrExportFilterOf(params api.ExportCDRsParams) store.CDRFilter {
	return cdrFilterOf(api.ListCDRsParams{
		Status:     params.Status,
		LeadIntent: params.LeadIntent,
		DID:        params.DID,
		Number:     params.Number,
		FromNumber: params.FromNumber,
		ToNumber:   params.ToNumber,
		From:       &params.From,
		To:         &params.To,
		QueueID:    params.QueueID,
		CampaignID: params.CampaignID,
		AgentID:    params.AgentID,
		BillSecMin: params.BillSecMin,
		BillSecMax: params.BillSecMax,
	})
}

// isCDRExportWindowTooLong is the window rule of both exports: at most
// cdrExportMaxMonths calendar months in the deployment's zone.
func isCDRExportWindowTooLong(params api.ExportCDRsParams, zone *time.Location) bool {
	return params.To.After(params.From.In(zone).AddDate(0, cdrExportMaxMonths, 0))
}

// writeCDRExportWindowTooLong is the refusal of a window past the rule.
func writeCDRExportWindowTooLong(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, CodeValidationFailed,
		"an export covers at most two calendar months",
		map[string]any{"field": "to", "rule": "EXPORT_WINDOW_TOO_LONG", "maxMonths": cdrExportMaxMonths})
}

// cdrExportLanguage is the header row's language: the language parameter, else
// what Accept-Language prefers of en and zh, else en.
func cdrExportLanguage(params api.ExportCDRsParams) string {
	if params.Language != nil {
		if _, ok := cdrExportHeaders[string(*params.Language)]; ok {
			return string(*params.Language)
		}
	}
	if params.AcceptLanguage != nil {
		if lang := preferredLanguage(*params.AcceptLanguage); lang != "" {
			return lang
		}
	}
	return "en"
}

// preferredLanguage reads an Accept-Language header for the languages the
// export has a header row in: the tag with the highest weight whose primary
// subtag is one of them, the earlier one on a tie, "" when none is acceptable.
// A weight of 0 means "not this one" and is never picked.
func preferredLanguage(header string) string {
	best, bestWeight := "", 0.0
	for part := range strings.SplitSeq(header, ",") {
		tag, attrs, _ := strings.Cut(part, ";")
		weight := 1.0
		for attr := range strings.SplitSeq(attrs, ";") {
			key, value, ok := strings.Cut(strings.TrimSpace(attr), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			if w, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
				weight = w
			}
		}
		primary, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		if _, ok := cdrExportHeaders[primary]; ok && weight > bestWeight {
			best, bestWeight = primary, weight
		}
	}
	return best
}

// cdrExportFileName names the file for its window: calls-<first day>-<last
// day>.csv in the deployment's zone. The window's end is exclusive, so a
// window of whole days names the last day it holds, not the midnight after.
func cdrExportFileName(from, to time.Time, zone *time.Location) string {
	return "calls-" + cdrExportDays(from, to, zone) + ".csv"
}

// cdrExportDays is the window as the two exports name their files for it:
// <first day>-<last day>, YYYYMMDD each, in the deployment's zone.
func cdrExportDays(from, to time.Time, zone *time.Location) string {
	last := to.Add(-time.Nanosecond)
	if last.Before(from) {
		last = from
	}
	return from.In(zone).Format("20060102") + "-" + last.In(zone).Format("20060102")
}

// flusherOf is how a writer that is a response sends what it holds on to the
// client; nil when it cannot.
func flusherOf(w any) func() {
	if f, ok := w.(http.Flusher); ok {
		return f.Flush
	}
	return nil
}

// cdrExportFile is the CSV being written: UTF-8 with a byte order mark, CRLF
// line ends, every cell quoted when it needs it (encoding/csv). It writes to
// any io.Writer: the response of exportCDRs, or the calls.csv entry of the
// recordings archive (exportCDRRecordings), which holds the same bytes.
type cdrExportFile struct {
	w io.Writer
	// send moves what has been written on towards the client; nil when there
	// is nothing further to push.
	send        func()
	csv         *csv.Writer
	language    string
	zone        *time.Location
	countryCode string
	row         []string
}

func newCDRExportFile(w io.Writer, send func(), language string, zone *time.Location, countryCode string) *cdrExportFile {
	out := csv.NewWriter(w)
	out.UseCRLF = true
	return &cdrExportFile{w: w, send: send, csv: out, language: language, zone: zone, countryCode: countryCode,
		row: make([]string, len(cdrExportHeaders[language]))}
}

// beginCDRExportResponse sends the status line and the headers of a CSV
// download.
func beginCDRExportResponse(w http.ResponseWriter, name string) {
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	// Call records: not for a shared cache.
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// begin sends the byte order mark and the header row.
func (f *cdrExportFile) begin() {
	// A spreadsheet that finds no BOM guesses a code page and garbles the
	// Chinese header row.
	_, _ = io.WriteString(f.w, "\uFEFF")
	header := make([]string, len(f.row))
	for i, name := range cdrExportHeaders[f.language] {
		header[i] = strings.ReplaceAll(name, "%s", f.zone.String())
	}
	_ = f.csv.Write(header)
}

// write adds a batch of calls and sends it on, so the client receives the
// file as it is read. The error is the client's: it is no longer there.
func (f *cdrExportFile) write(batch []store.CDR) error {
	for i := range batch {
		f.fill(&batch[i])
		if err := f.csv.Write(f.row); err != nil {
			return err
		}
	}
	return f.flush()
}

// end sends whatever the last batch left in the buffer.
func (f *cdrExportFile) end() error {
	return f.flush()
}

func (f *cdrExportFile) flush() error {
	f.csv.Flush()
	if err := f.csv.Error(); err != nil {
		return err
	}
	if f.send != nil {
		f.send()
	}
	return nil
}

// fill writes one call into the row, in the columns of cdrExportHeaders.
// Enum values are the contract's own; an absent field is an empty cell.
func (f *cdrExportFile) fill(cdr *store.CDR) {
	started := cdr.StartedAt.In(f.zone)
	campaignID := ""
	if cdr.CampaignID != nil {
		campaignID = cdr.CampaignID.String()
	}
	f.row[0] = cdr.CallID.String()
	f.row[1] = started.Format("2006-01-02")
	f.row[2] = started.Format("15:04:05")
	f.row[3] = guardFormula(cdr.CallType)
	f.row[4] = numberCell(phonenum.National(cdr.FromNumber, f.countryCode))
	f.row[5] = numberCell(phonenum.National(cdr.ToNumber, f.countryCode))
	f.row[6] = guardFormula(cdr.Status)
	f.row[7] = guardFormula(cdr.HangupCause)
	f.row[8] = strconv.Itoa(cdr.RingSec)
	f.row[9] = strconv.Itoa(cdr.TalkSec)
	f.row[10] = strconv.Itoa(cdr.BillSec)
	f.row[11] = strconv.Itoa(cdr.TotalSec)
	f.row[12] = campaignID
	f.row[13] = guardFormula(string(cdr.LeadIntent))
}

// numberCell writes a telephone number so that a spreadsheet keeps it as
// text: a leading tab, as the browser's contact export writes one (asText in
// web/src/lib/csv.ts), so a leading 0 stays and an 18-digit number is not
// turned into a rounded figure. Only a value that is a number gets the tab; a
// caller id is whatever the far end sent, so anything else is free text and
// guarded as such.
func numberCell(v string) string {
	if v == "" {
		return ""
	}
	digits := strings.TrimPrefix(v, "+")
	if digits == "" {
		return guardFormula(v)
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return guardFormula(v)
		}
	}
	return "\t" + v
}

// guardFormula keeps a spreadsheet from running a cell: a value that starts
// like a formula (=, + , - or @, also after leading whitespace) or with a tab
// or a carriage return, which a spreadsheet may skip, gets a leading
// apostrophe, the OWASP convention for CSV injection. The same rule as
// guardFormula in web/src/lib/csv.ts.
func guardFormula(v string) string {
	if v == "" {
		return v
	}
	if v[0] == '\t' || v[0] == '\r' {
		return "'" + v
	}
	trimmed := strings.TrimLeftFunc(v, unicode.IsSpace)
	if trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + v
	}
	return v
}
