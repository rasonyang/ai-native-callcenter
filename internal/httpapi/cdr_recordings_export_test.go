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

	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// fakeRecordings is the object store of these tests: what a key holds, which
// objects retention or an operator removed, and which ones break while they
// are read.
type fakeRecordings struct {
	files   map[string][]byte
	missing map[string]bool
	broken  map[string]bool

	mu      sync.Mutex
	opened  int
	open    int // reads in progress now
	maxOpen int // the most at once
}

// counts is what was opened, how many are open now and the most at once.
func (f *fakeRecordings) counts() (opened, open, maxOpen int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened, f.open, f.maxOpen
}

func (f *fakeRecordings) Open(_ context.Context, key string) (io.ReadSeekCloser, int64, error) {
	if f.missing[key] {
		return nil, 0, errors.New("no such object")
	}
	data, ok := f.files[key]
	if !ok {
		data = []byte("RIFF-synthetic-" + key)
	}
	f.mu.Lock()
	f.opened++
	f.open++
	f.maxOpen = max(f.maxOpen, f.open)
	f.mu.Unlock()
	var r io.Reader = bytes.NewReader(data)
	if f.broken[key] {
		r = io.MultiReader(bytes.NewReader(data[:len(data)/2]), errReader{})
	}
	return &countedFile{Reader: r, size: int64(len(data)), owner: f}, int64(len(data)), nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("the object store broke") }

type countedFile struct {
	io.Reader
	size   int64
	owner  *fakeRecordings
	closed bool
}

func (c *countedFile) Seek(int64, int) (int64, error) { return 0, errors.New("not seekable") }
func (c *countedFile) Close() error {
	if !c.closed {
		c.closed = true
		c.owner.mu.Lock()
		c.owner.open--
		c.owner.mu.Unlock()
	}
	return nil
}

// recordingsCall is one call of the fixture and what it holds in storage.
type recordingsCall struct {
	name     string
	start    string // Asia/Shanghai
	callType string
	status   string
	billSec  int
	campaign string // "", "A" or "B"
	// recordings is how many recording rows the call has; deleted of them are
	// removed by retention (the row stays, deleted_at set) and missing of the
	// live ones are gone from storage.
	recordings, deleted, missing int
	hasRecording                 bool
}

var recordingsCalls = []recordingsCall{
	{name: "before", start: "2026-11-30 23:59:50", callType: "OUTBOUND", status: store.CDRStatusAnswered, billSec: 12, campaign: "A", recordings: 1, hasRecording: true},
	{name: "first", start: "2026-12-01 00:00:05", callType: "OUTBOUND", status: store.CDRStatusAnswered, billSec: 60, campaign: "A", recordings: 1, hasRecording: true},
	{name: "two", start: "2026-12-01 09:30:00", callType: "INBOUND", status: store.CDRStatusAnswered, billSec: 300, recordings: 2, hasRecording: true},
	{name: "unanswered", start: "2026-12-01 09:31:00", callType: "INBOUND", status: store.CDRStatusNoAnswer},
	{name: "retention", start: "2026-12-01 10:00:00", callType: "OUTBOUND", status: store.CDRStatusAnswered, billSec: 45, campaign: "B", recordings: 1, deleted: 1, hasRecording: true},
	{name: "gone", start: "2026-12-01 10:05:00", callType: "INTERNAL", status: store.CDRStatusAnswered, billSec: 20, recordings: 1, missing: 1, hasRecording: true},
	{name: "busy", start: "2026-12-20 08:00:00", callType: "OUTBOUND", status: store.CDRStatusBusy, campaign: "A"},
	{name: "mid", start: "2026-12-15 14:20:00", callType: "OUTBOUND", status: store.CDRStatusAnswered, billSec: 90, campaign: "B", recordings: 1, hasRecording: true},
	{name: "last", start: "2026-12-31 23:59:59", callType: "INBOUND", status: store.CDRStatusAnswered, billSec: 3725, recordings: 1, hasRecording: true},
	{name: "after", start: "2027-01-01 00:00:00", callType: "INBOUND", status: store.CDRStatusAnswered, billSec: 30, recordings: 1, hasRecording: true},
}

type recordingsFixture struct {
	*fixture
	zone     *time.Location
	storage  *fakeRecordings
	key      string
	admin    string
	campaign map[string]uuid.UUID
	ids      map[string]uuid.UUID // call name -> call id
	start    map[string]time.Time
	recs     map[string][]store.Recording
}

func newRecordingsFixture(t *testing.T, calls []recordingsCall) *recordingsFixture {
	t.Helper()
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	storage := &fakeRecordings{files: map[string][]byte{}, missing: map[string]bool{}, broken: map[string]bool{}}
	f := newFixtureWithConfig(t, func(c *config.Config) {
		c.TimeZone = zone
		c.DefaultCountryCode = "86"
	}, func(_ *store.Store, d *Deps) { d.Recordings = storage })
	e := &recordingsFixture{fixture: f, zone: zone, storage: storage,
		campaign: map[string]uuid.UUID{"A": uuid.Must(uuid.NewV7()), "B": uuid.Must(uuid.NewV7())},
		ids:      map[string]uuid.UUID{}, start: map[string]time.Time{}, recs: map[string][]store.Recording{}}
	e.admin = f.seedAdmin()
	_, e.key = f.issueKey(e.admin, "history:read:all")
	for _, c := range calls {
		e.addCall(t, c)
	}
	return e
}

func (e *recordingsFixture) addCall(t *testing.T, c recordingsCall) {
	t.Helper()
	ctx := context.Background()
	started, err := time.ParseInLocation("2006-01-02 15:04:05", c.start, e.zone)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.Must(uuid.NewV7())
	cdr := store.CDR{
		CallID: id, StartedAt: started, EndedAt: started.Add(time.Duration(c.billSec+7) * time.Second),
		CallType: c.callType, Status: c.status, FromNumber: "02155550101", ToNumber: "13800000001",
		RingSec: 7, BillSec: c.billSec, TalkSec: c.billSec, TotalSec: c.billSec + 7,
		HangupCause: "NORMAL_CLEARING", HasRecording: c.hasRecording,
	}
	if c.billSec > 0 {
		cdr.AnsweredAt = started.Add(7 * time.Second)
	}
	if err := e.st.Ledger().InsertCDR(ctx, cdr); err != nil {
		t.Fatalf("InsertCDR(%s): %v", c.name, err)
	}
	if c.campaign != "" {
		// The campaign of a call is the attempt's; the column is what the
		// filter reads, so these tests set it directly.
		if _, err := e.st.Pool.Exec(ctx, `UPDATE cdrs SET campaign_id = $2 WHERE call_id = $1`,
			id, e.campaign[c.campaign]); err != nil {
			t.Fatal(err)
		}
	}
	e.ids[c.name], e.start[c.name] = id, started
	for i := range c.recordings {
		key := fmt.Sprintf("rec/%s/%d.wav", c.name, i+1)
		rec, err := e.st.Ledger().InsertRecording(ctx, store.Recording{
			CallID: id, Backend: "S3", Bucket: "aicc", ObjectKey: key,
			SizeBytes: int64(len(e.audio(key))), DurationSec: c.billSec,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Created in order, a moment apart, so the second is the second.
		if _, err := e.st.Pool.Exec(ctx, `UPDATE recordings SET created_at = $2 WHERE id = $1`,
			rec.ID, started.Add(time.Duration(c.billSec+i+1)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if i < c.deleted {
			if err := e.st.Ledger().MarkRecordingDeleted(ctx, rec.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if i >= c.recordings-c.missing {
			e.storage.missing[key] = true
		}
		e.recs[c.name] = append(e.recs[c.name], rec)
	}
}

// audio is what the storage holds under a key: distinct per key, and not text.
func (e *recordingsFixture) audio(key string) []byte {
	b := []byte("RIFF\x00\x01\x02WAVE-" + key)
	e.storage.files[key] = b
	return b
}

func (e *recordingsFixture) day(y int, m time.Month, d int) string {
	return time.Date(y, m, d, 0, 0, 0, 0, e.zone).Format(time.RFC3339)
}

func (e *recordingsFixture) december() url.Values {
	return url.Values{"from": {e.day(2026, time.December, 1)}, "to": {e.day(2027, time.January, 1)}}
}

func (e *recordingsFixture) get(t *testing.T, path string, query url.Values, cookie, bearer string, header map[string]string) reply {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.server.URL+"/api/v1"+path+"?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "aicc_session", Value: cookie})
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return reply{status: res.StatusCode, code: env.Error.Code, body: raw, header: res.Header}
}

func (e *recordingsFixture) archive(t *testing.T, query url.Values, header map[string]string) reply {
	t.Helper()
	return e.get(t, "/cdrs/recordings/export", query, "", e.key, header)
}

// zipEntries opens an archive and returns its entries in order.
func zipEntries(t *testing.T, r reply) (names []string, files map[string][]byte) {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200; body %.300s", r.status, r.code, r.body)
	}
	zr, err := zip.NewReader(bytes.NewReader(r.body), int64(len(r.body)))
	if err != nil {
		t.Fatalf("the answer is not a zip archive: %v", err)
	}
	files = map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		names = append(names, f.Name)
		files[f.Name] = data
	}
	return names, files
}

func manifestRows(t *testing.T, raw []byte) [][]string {
	t.Helper()
	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatalf("parse manifest.csv: %v", err)
	}
	if !slices.Equal(rows[0], []string{"callId", "recordingId", "file", "status"}) {
		t.Fatalf("manifest header = %v", rows[0])
	}
	return rows[1:]
}

func (e *recordingsFixture) entryName(call string, n int) string {
	name := e.start[call].In(e.zone).Format("20060102-150405") + "_" + e.ids[call].String()
	if n > 1 {
		name += fmt.Sprintf("_%d", n)
	}
	return name + ".wav"
}

// The archive of a December filter holds exactly the recordings still stored of
// the calls in the window, newest call first, calls.csv as the CSV export
// writes it, and a manifest that says the truth about every call, last.
func TestTheRecordingsArchiveHoldsWhatTheFilterSelects(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)

	r := e.archive(t, e.december(), nil)
	if got := r.header.Get("Content-Type"); got != "application/zip" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := r.header.Get("Content-Disposition"); got != `attachment; filename="recordings-20261201-20261231.zip"` {
		t.Errorf("Content-Disposition = %q", got)
	}
	names, files := zipEntries(t, r)

	wantNames := []string{
		"calls.csv",
		e.entryName("last", 1),
		e.entryName("mid", 1),
		e.entryName("two", 1),
		e.entryName("two", 2),
		e.entryName("first", 1),
		"manifest.csv",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("entries:\n%v\nwant\n%v", names, wantNames)
	}
	// A non-UTC zone: the call at 23:59:59 on the 31st is named by its local time.
	if !strings.HasPrefix(names[1], "20261231-235959_") {
		t.Errorf("entry %q is not dated in the deployment's zone", names[1])
	}
	for call, n := range map[string]int{"last": 1, "mid": 1, "first": 1} {
		if got, want := files[e.entryName(call, n)], e.audio(e.recs[call][n-1].ObjectKey); !bytes.Equal(got, want) {
			t.Errorf("%s holds %q, want %q", e.entryName(call, n), got, want)
		}
	}
	for n := 1; n <= 2; n++ {
		if got, want := files[e.entryName("two", n)], e.audio(e.recs["two"][n-1].ObjectKey); !bytes.Equal(got, want) {
			t.Errorf("%s holds %q, want %q", e.entryName("two", n), got, want)
		}
	}

	csvFile := e.get(t, "/cdrs/export", e.december(), "", e.key, nil)
	if !bytes.Equal(files["calls.csv"], csvFile.body) {
		t.Errorf("calls.csv is not the CSV export's file:\n%q\n%q", files["calls.csv"], csvFile.body)
	}

	id := func(call string) string { return e.ids[call].String() }
	rec := func(call string, n int) string { return e.recs[call][n-1].ID.String() }
	want := [][]string{
		{id("last"), rec("last", 1), e.entryName("last", 1), "INCLUDED"},
		{id("busy"), "", "", "NO_RECORDING"},
		{id("mid"), rec("mid", 1), e.entryName("mid", 1), "INCLUDED"},
		{id("gone"), rec("gone", 1), "", "AUDIO_MISSING"},
		{id("retention"), "", "", "NO_RECORDING"},
		{id("unanswered"), "", "", "NO_RECORDING"},
		{id("two"), rec("two", 1), e.entryName("two", 1), "INCLUDED"},
		{id("two"), rec("two", 2), e.entryName("two", 2), "INCLUDED"},
		{id("first"), rec("first", 1), e.entryName("first", 1), "INCLUDED"},
	}
	if got := manifestRows(t, files["manifest.csv"]); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("manifest:\n%v\nwant\n%v", got, want)
	}
	// Every INCLUDED row names an entry that is there, and the other way round.
	for _, row := range manifestRows(t, files["manifest.csv"]) {
		if _, ok := files[row[2]]; (row[3] == "INCLUDED") != ok {
			t.Errorf("row %v: entry present = %v", row, ok)
		}
	}
	opened, open, maxOpen := e.storage.counts()
	if open != 0 || maxOpen != 1 {
		t.Errorf("recordings open now %d, at most %d at once; want 0 and 1", open, maxOpen)
	}
	if got := opened; got != 5 {
		t.Errorf("%d recordings opened, want 5 (the retained one is never asked for)", got)
	}
}

// calls.csv follows the request language and still equals the CSV export's
// file; manifest.csv stays English.
func TestTheRecordingsArchiveCallsFileFollowsTheLanguage(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)
	for name, tc := range map[string]struct {
		query  url.Values
		header map[string]string
		marker string
	}{
		"language zh":       {query: url.Values{"language": {"zh"}}, marker: "通话 ID"},
		"language en":       {query: url.Values{"language": {"en"}}, marker: "Call ID"},
		"Accept-Language":   {header: map[string]string{"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.5"}, marker: "通话 ID"},
		"nothing asked for": {marker: "Call ID"},
	} {
		t.Run(name, func(t *testing.T) {
			q := e.december()
			for k, v := range tc.query {
				q[k] = v
			}
			_, files := zipEntries(t, e.archive(t, q, tc.header))
			if !bytes.Contains(files["calls.csv"], []byte(tc.marker)) {
				t.Errorf("calls.csv does not start with %q: %.80q", tc.marker, files["calls.csv"])
			}
			csvFile := e.get(t, "/cdrs/export", q, "", e.key, tc.header)
			if !bytes.Equal(files["calls.csv"], csvFile.body) {
				t.Error("calls.csv differs from the CSV export's file for the same request")
			}
			if !bytes.HasPrefix(files["manifest.csv"], []byte("callId,recordingId,file,status\r\n")) {
				t.Errorf("manifest.csv is not the English one: %.60q", files["manifest.csv"])
			}
		})
	}
}

// The list's recordingCount is the whole filter's, never the page's, and the
// archive for the same filter holds exactly that many (a missing object is
// listed and still counted).
func TestTheListCountsTheRecordingsTheArchiveWouldHold(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)
	campaignA := e.campaign["A"].String()
	for name, tc := range map[string]struct {
		extra url.Values
		count int
	}{
		"the window alone":      {nil, 6},
		"a campaign":            {url.Values{"campaignId": {campaignA}}, 1},
		"a status":              {url.Values{"status": {store.CDRStatusAnswered}}, 6},
		"unanswered calls":      {url.Values{"status": {store.CDRStatusNoAnswer}}, 0},
		"billed seconds":        {url.Values{"billSecMin": {"100"}}, 3},
		"campaign and status":   {url.Values{"campaignId": {e.campaign["B"].String()}, "status": {store.CDRStatusAnswered}}, 1},
		"all three":             {url.Values{"campaignId": {campaignA}, "status": {store.CDRStatusAnswered}, "billSecMin": {"1"}}, 1},
		"a filter nothing fits": {url.Values{"campaignId": {uuid.NewString()}}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			q := e.december()
			for k, v := range tc.extra {
				q[k] = v
			}
			list := q
			list.Set("limit", "1")
			var page struct {
				Total          int `json:"total"`
				RecordingCount int `json:"recordingCount"`
			}
			r := e.get(t, "/cdrs", list, "", e.key, nil)
			if err := json.Unmarshal(r.body, &page); err != nil || r.status != http.StatusOK {
				t.Fatalf("list: %d %v %.200s", r.status, err, r.body)
			}
			if page.RecordingCount != tc.count {
				t.Errorf("recordingCount = %d, want %d", page.RecordingCount, tc.count)
			}
			q.Del("limit")
			_, files := zipEntries(t, e.archive(t, q, nil))
			var listed, calls int
			seen := map[string]bool{}
			for _, row := range manifestRows(t, files["manifest.csv"]) {
				if row[3] != "NO_RECORDING" {
					listed++
				}
				seen[row[0]] = true
			}
			calls = len(seen)
			if listed != page.RecordingCount {
				t.Errorf("the manifest lists %d recordings, the list counts %d", listed, page.RecordingCount)
			}
			if calls != page.Total {
				t.Errorf("the manifest names %d calls, the list's total is %d", calls, page.Total)
			}
		})
	}
}

// At most 150 recordings: 151 is refused with the rule and both numbers and not
// one byte of an archive, 150 is served.
func TestTheRecordingsArchiveIsRefusedPast150(t *testing.T) {
	var calls []recordingsCall
	for i := range 148 {
		calls = append(calls, recordingsCall{name: fmt.Sprintf("j%03d", i), callType: "OUTBOUND", status: store.CDRStatusAnswered,
			start: fmt.Sprintf("2027-01-%02d 10:%02d:00", 1+i/60, i%60), billSec: 30, recordings: 1, hasRecording: true})
	}
	// Two recordings on one call count as two.
	calls = append(calls, recordingsCall{name: "pair", callType: "INBOUND", status: store.CDRStatusAnswered,
		start: "2027-01-10 12:00:00", billSec: 30, recordings: 2, hasRecording: true})
	e := newRecordingsFixture(t, calls)
	window := url.Values{"from": {e.day(2027, time.January, 1)}, "to": {e.day(2027, time.February, 1)}}

	r := e.archive(t, window, nil)
	names, _ := zipEntries(t, r)
	if len(names) != 150+2 {
		t.Fatalf("exactly 150 recordings: %d entries, want 152", len(names))
	}

	e.addCall(t, recordingsCall{name: "one-too-many", callType: "OUTBOUND", status: store.CDRStatusAnswered,
		start: "2027-01-20 09:00:00", billSec: 30, recordings: 1, hasRecording: true})
	auditsBefore := e.exportAudits(t)
	r = e.archive(t, window, nil)
	if r.status != http.StatusBadRequest || r.code != "VALIDATION_FAILED" {
		t.Fatalf("151 recordings: status %d (%s), want 400 VALIDATION_FAILED", r.status, r.code)
	}
	if r.header.Get("Content-Type") == "application/zip" || bytes.HasPrefix(r.body, []byte("PK")) {
		t.Error("a refusal carries archive bytes")
	}
	var env struct {
		Error struct {
			Params map[string]any `json:"params"`
		} `json:"error"`
	}
	if err := json.Unmarshal(r.body, &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Params["rule"] != "EXPORT_TOO_MANY_RECORDINGS" ||
		env.Error.Params["maxRecordings"] != float64(150) || env.Error.Params["recordingCount"] != float64(151) {
		t.Errorf("params = %v", env.Error.Params)
	}
	if got := len(e.exportAudits(t)); got != len(auditsBefore) {
		t.Errorf("a refused export wrote %d audit rows", got-len(auditsBefore))
	}
}

// The CSV export's window rule applies unchanged, and a refusal is no audit.
func TestTheRecordingsArchiveWindowIsBoundedLikeTheCSV(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)
	for name, q := range map[string]url.Values{
		"three months": {"from": {e.day(2026, time.December, 1)}, "to": {e.day(2027, time.March, 2)}},
	} {
		t.Run(name, func(t *testing.T) {
			r := e.archive(t, q, nil)
			csvR := e.get(t, "/cdrs/export", q, "", e.key, nil)
			if r.status != http.StatusBadRequest || r.code != "VALIDATION_FAILED" || !bytes.Equal(r.body, csvR.body) {
				t.Errorf("status %d (%s) body %.200s; the CSV export says %d %.200s", r.status, r.code, r.body, csvR.status, csvR.body)
			}
			if !strings.Contains(string(r.body), "EXPORT_WINDOW_TOO_LONG") {
				t.Errorf("body = %s", r.body)
			}
		})
	}
	for _, missing := range []string{"from", "to"} {
		q := e.december()
		q.Del(missing)
		if r := e.archive(t, q, nil); r.status != http.StatusBadRequest {
			t.Errorf("without %s: status %d, want 400", missing, r.status)
		}
	}
	if got := len(e.exportAudits(t)); got != 0 {
		t.Errorf("%d audit rows after refusals only", got)
	}
}

func TestTheRecordingsArchiveNeedsTheScopeThatReadsEveryCall(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)
	q := e.december()
	superv := e.seedSupervisor("sofia", 1020)

	if r := e.get(t, "/cdrs/recordings/export", q, "", e.key, nil); r.status != http.StatusOK {
		t.Errorf("a key with history:read:all: %d (%s)", r.status, r.code)
	}
	if r := e.get(t, "/cdrs/recordings/export", q, superv, "", nil); r.status != http.StatusOK {
		t.Errorf("a supervisor's login: %d (%s)", r.status, r.code)
	}
	if r := e.get(t, "/cdrs/recordings/export", q, e.agent.cookie, "", nil); r.status != http.StatusForbidden {
		t.Errorf("an agent's login (history:read:own): %d (%s), want 403", r.status, r.code)
	}
	_, own := e.issueKey(e.admin, "history:read:own")
	if r := e.get(t, "/cdrs/recordings/export", q, "", own, nil); r.status != http.StatusForbidden {
		t.Errorf("a key with history:read:own only: %d (%s), want 403", r.status, r.code)
	}
	if r := e.get(t, "/cdrs/recordings/export", q, "", "", nil); r.status != http.StatusUnauthorized {
		t.Errorf("no credential: %d (%s), want 401", r.status, r.code)
	}
	// Two successful exports above, nothing written for the refused ones.
	if got := len(e.exportAudits(t)); got != 2 {
		t.Errorf("%d audit rows, want 2 (the key's and the supervisor's)", got)
	}
}

func (e *recordingsFixture) exportAudits(t *testing.T) []store.AuditEntry {
	t.Helper()
	rows, _, err := e.st.Ledger().ListAuditLogs(context.Background(), store.AuditFilter{ActionPrefix: "GET ", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var out []store.AuditEntry
	for _, row := range rows {
		if strings.HasSuffix(row.Action, "/cdrs/recordings/export") {
			out = append(out, row)
		}
	}
	return out
}

// One audit row per export: who, the filter as given, how many recordings and
// how many bytes.
func TestTheRecordingsExportIsAuditedOnce(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)
	q := e.december()
	q.Set("campaignId", e.campaign["B"].String())
	q.Set("language", "zh")
	r := e.archive(t, q, nil)
	zipEntries(t, r)

	rows := e.exportAudits(t)
	if len(rows) != 1 {
		t.Fatalf("%d audit rows, want 1", len(rows))
	}
	row := rows[0]
	if len(row.Action) > 64 || row.SubjectKind != "API_KEY" || row.SubjectName == "" {
		t.Errorf("row = %+v", row)
	}
	filter, _ := row.Detail["filter"].(map[string]any)
	if filter["campaignId"] != e.campaign["B"].String() || filter["language"] != "zh" ||
		filter["from"] != e.december().Get("from") || filter["to"] != e.december().Get("to") {
		t.Errorf("filter = %v", filter)
	}
	if _, ok := filter["status"]; ok {
		t.Errorf("the filter lists a parameter nobody gave: %v", filter)
	}
	// Campaign B in December: "retention" (its recording deleted) and "mid".
	wantBytes := float64(len(e.audio(e.recs["mid"][0].ObjectKey)))
	if row.Detail["recordingCount"] != float64(1) || row.Detail["recordingBytes"] != wantBytes || row.Detail["callCount"] != float64(2) {
		t.Errorf("detail = %v, want 1 recording of %v bytes over 2 calls", row.Detail, wantBytes)
	}
}

// A recording that breaks while it is read ends the transfer with a failure the
// client sees, never a shorter archive that opens.
func TestARecordingsExportThatBreaksMidStreamIsNotTakenForWhole(t *testing.T) {
	e := newRecordingsFixture(t, recordingsCalls)
	e.storage.broken[e.recs["mid"][0].ObjectKey] = true

	req, err := http.NewRequest(http.MethodGet, e.server.URL+"/api/v1/cdrs/recordings/export?"+e.december().Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, readErr := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	if readErr == nil {
		t.Fatal("the download ended cleanly although a recording broke")
	}
	if _, err := zip.NewReader(bytes.NewReader(body), int64(len(body))); err == nil {
		t.Error("the part that arrived opens as an archive")
	}
	if _, open, _ := e.storage.counts(); open != 0 {
		t.Errorf("%d recordings left open", open)
	}
}

func TestCDRRecordingsNames(t *testing.T) {
	t.Parallel()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	id := uuid.MustParse("0192f3a0-0000-7000-8000-000000000001")
	at := time.Date(2026, time.December, 31, 15, 59, 59, 0, time.UTC) // 23:59:59 in Shanghai
	for n, want := range map[int]string{
		1: "20261231-235959_0192f3a0-0000-7000-8000-000000000001.wav",
		2: "20261231-235959_0192f3a0-0000-7000-8000-000000000001_2.wav",
		3: "20261231-235959_0192f3a0-0000-7000-8000-000000000001_3.wav",
	} {
		if got := cdrRecordingEntryName(at, id, n, shanghai); got != want {
			t.Errorf("entry %d = %q, want %q", n, got, want)
		}
	}
	from := time.Date(2026, time.November, 30, 16, 0, 0, 0, time.UTC) // 2026-12-01 00:00 +08:00
	to := time.Date(2026, time.December, 31, 16, 0, 0, 0, time.UTC)
	if got := cdrRecordingsFileName(from, to, shanghai); got != "recordings-20261201-20261231.zip" {
		t.Errorf("file name = %q", got)
	}
}
