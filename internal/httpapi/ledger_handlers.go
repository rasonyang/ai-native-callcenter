// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// ListCDRs pages the ledger with filters.
func (s *Server) ListCDRs(w http.ResponseWriter, r *http.Request, params api.ListCDRsParams) {
	filter, ok := s.supervisedFilter(w, r, cdrFilterOf(params))
	if !ok {
		return
	}
	page, err := s.ledger.ListCDRs(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list calls", nil)
		return
	}
	writeJSON(w, http.StatusOK, s.cdrList(page))
}

// cdrFilterOf is the ledger filter of listCDRs. exportCDRs reads the same one,
// through its parameters converted to these, so a page and a file cannot
// select different calls.
func cdrFilterOf(params api.ListCDRsParams) store.CDRFilter {
	filter := store.CDRFilter{
		Status:      stringOr(params.Status),
		DID:         stringOr(params.DID),
		FromNumber:  stringOr(params.FromNumber),
		ToNumber:    stringOr(params.ToNumber),
		Number:      stringOr(params.Number),
		QueueID:     params.QueueID,
		CampaignID:  params.CampaignID,
		LeadIntents: leadIntentsOf(params.LeadIntent),
		AgentID:     params.AgentID,
		BillSecMin:  params.BillSecMin,
		BillSecMax:  params.BillSecMax,
		Limit:       intOr(params.Limit, 50),
		Offset:      intOr(params.Offset, 0),
	}
	if params.From != nil {
		filter.From = *params.From
	}
	if params.To != nil {
		filter.To = *params.To
	}
	return filter
}

// leadIntentsOf reads the repeatable leadIntent filter; an empty value is no
// filter, as an empty scalar filter is.
func leadIntentsOf(values *[]api.CampaignLeadIntent) []campaign.LeadIntent {
	if values == nil {
		return nil
	}
	out := make([]campaign.LeadIntent, 0, len(*values))
	for _, v := range *values {
		if v != "" {
			out = append(out, campaign.LeadIntent(v))
		}
	}
	return out
}

// cdrList is a page of the ledger as CDRList carries it: the totals over the
// whole filter, and the deployment's zone, so a client dates calls and picks
// a day's window as the export does.
func (s *Server) cdrList(page store.CDRPage) api.CDRList {
	items := make([]api.CDR, 0, len(page.Items))
	for _, row := range page.Items {
		items = append(items, cdrToAPI(row))
	}
	return api.CDRList{
		Items:          items,
		Total:          int(page.Total),
		BillSecTotal:   int(page.BillSecTotal),
		RecordingCount: int(page.RecordingCount),
		TimeZone:       s.cfg.Location().String(),
	}
}

func cdrToAPI(c store.CDR) api.CDR {
	legs := make([]api.Leg, 0, len(c.Legs))
	for _, leg := range c.Legs {
		item := api.Leg{
			Kind:        api.LegKind(leg.Kind),
			Label:       leg.Label,
			DurationSec: leg.DurationSec,
		}
		if leg.Note != "" {
			note := leg.Note
			item.Note = &note
		}
		legs = append(legs, item)
	}
	out := api.CDR{
		CallID:         c.CallID,
		StartedAt:      c.StartedAt,
		EndedAt:        c.EndedAt,
		CallType:       api.CallType(c.CallType),
		FromNumber:     c.FromNumber,
		ToNumber:       c.ToNumber,
		FlowID:         c.FlowID,
		QueueID:        c.QueueID,
		CampaignID:     c.CampaignID,
		PrimaryAgentID: c.PrimaryAgentID,
		RingSec:        c.RingSec,
		BotSec:         c.BotSec,
		QueueWaitSec:   c.QueueWaitSec,
		TalkSec:        c.TalkSec,
		BillSec:        c.BillSec,
		TotalSec:       c.TotalSec,
		Status:         api.CDRStatus(c.Status),
		IsContained:    c.IsContained,
		HasRecording:   c.HasRecording,
		RecordingState: new(api.RecordingState(c.RecordingState)),
		Legs:           legs,
	}
	if !c.AnsweredAt.IsZero() {
		t := c.AnsweredAt
		out.AnsweredAt = &t
	}
	if c.Language != "" {
		v := c.Language
		out.Language = &v
	}
	if c.DID != "" {
		v := c.DID
		out.DID = &v
	}
	if c.LeadIntent != "" {
		v := api.CampaignLeadIntent(c.LeadIntent)
		out.LeadIntent = &v
	}
	if c.DeclaredLeadIntent != "" {
		v := api.CampaignLeadIntent(c.DeclaredLeadIntent)
		out.DeclaredLeadIntent = &v
	}
	if c.LeadVerdict != "" {
		v := api.CampaignLeadVerdict(c.LeadVerdict)
		out.LeadVerdict = &v
	}
	if c.LeadVerdictReason != "" {
		v := c.LeadVerdictReason
		out.LeadVerdictReason = &v
	}
	if c.LeadVerdictCause != "" {
		v := api.CampaignLeadVerdictCause(c.LeadVerdictCause)
		out.LeadVerdictCause = &v
	}
	if len(c.AgentIDs) > 0 {
		ids := append([]uuid.UUID(nil), c.AgentIDs...)
		out.AgentIDs = &ids
	}
	if c.HangupCause != "" {
		v := c.HangupCause
		out.HangupCause = &v
	}
	if c.MissedReason != "" {
		v := api.MissedReason(c.MissedReason)
		out.MissedReason = &v
	}
	if c.Disposition != "" {
		v := c.Disposition
		out.Disposition = &v
	}
	if len(c.UnbackedClaims) > 0 {
		claims := make([]api.UnbackedClaim, len(c.UnbackedClaims))
		for i, claim := range c.UnbackedClaims {
			claims[i] = api.UnbackedClaim(claim)
		}
		out.UnbackedClaims = &claims
	}
	if len(c.UserData) > 0 {
		ud := c.UserData
		out.UserData = &ud
	}
	if len(c.Tech) > 0 {
		tech := c.Tech
		out.Tech = &tech
	}
	if c.WrapUp != nil {
		w := wrapUpToAPI(*c.WrapUp)
		out.WrapUp = &w
	}
	return out
}

func wrapUpToAPI(w store.WrapUp) api.WrapUp {
	out := api.WrapUp{
		AgentID:          w.AgentID,
		DispositionCode:  w.DispositionCode,
		DispositionLabel: w.DispositionLabel,
		Note:             w.Note,
		IsConfirmed:      w.IsConfirmed,
		CreatedAt:        w.CreatedAt,
		DraftNote:        w.DraftNote,
		DraftGeneratedAt: w.DraftGeneratedAt,
	}
	if w.DraftDispositionCode != "" {
		v := w.DraftDispositionCode
		out.DraftDispositionCode = &v
	}
	return out
}

func currentWrapUpToAPI(w store.WrapUp) api.CurrentWrapUp {
	out := api.CurrentWrapUp{
		CallID:           w.CallID,
		DispositionCode:  w.DispositionCode,
		DispositionLabel: w.DispositionLabel,
		Note:             w.Note,
		IsConfirmed:      w.IsConfirmed,
		CreatedAt:        w.CreatedAt,
		DraftNote:        w.DraftNote,
		DraftGeneratedAt: w.DraftGeneratedAt,
	}
	if w.DraftDispositionCode != "" {
		v := w.DraftDispositionCode
		out.DraftDispositionCode = &v
	}
	return out
}

// ExportCDRs writes every call the filters select as one CSV file.
//
// The window is checked before anything is written, so a refusal is the
// envelope and never a short file; the first batch is read before the status
// line for the same reason. After that the file streams a batch at a time and
// nothing is buffered beyond one batch. A batch that cannot be read once the
// file has begun aborts the response: the client sees a download that failed,
// which it can tell from a complete one, where a status written after the
// first byte would be lost.
func (s *Server) ExportCDRs(w http.ResponseWriter, r *http.Request, params api.ExportCDRsParams) {
	zone := s.cfg.Location()
	if isCDRExportWindowTooLong(params, zone) {
		writeCDRExportWindowTooLong(w)
		return
	}

	filter, ok := s.supervisedFilter(w, r, cdrExportFilterOf(params))
	if !ok {
		return
	}
	export := s.ledger.ExportCDRs(filter)
	batch, err := export.Next(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot export calls", "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot export calls", nil)
		return
	}

	beginCDRExportResponse(w, cdrExportFileName(params.From, params.To, zone))
	file := newCDRExportFile(w, flusherOf(w), cdrExportLanguage(params), zone, s.cfg.DefaultCountryCode)
	file.begin()
	rows := 0
	for len(batch) > 0 {
		if err := file.write(batch); err != nil {
			// The client went away; there is nobody left to tell.
			return
		}
		rows += len(batch)
		if batch, err = export.Next(r.Context()); err != nil {
			slog.ErrorContext(r.Context(), "cannot finish a call-record export; aborting the download",
				"error", err, "rowsWritten", rows)
			panic(http.ErrAbortHandler)
		}
	}
	_ = file.end()
}

// ListMyCDRs pages the caller's own finished calls.
//
// The agent identity comes from the session, never from a parameter: "my
// calls" that took an agentId would be every agent's calls to anyone who can
// type a UUID. The wrap-up attached to each row is the caller's own filing for
// that call, not whatever a colleague wrote.
func (s *Server) ListMyCDRs(w http.ResponseWriter, r *http.Request, params api.ListMyCDRsParams) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	filter := store.CDRFilter{
		AgentID:    &agentID,
		Status:     stringOr(params.Status),
		FromNumber: stringOr(params.FromNumber),
		Number:     stringOr(params.Number),
		Limit:      intOr(params.Limit, 50),
		Offset:     intOr(params.Offset, 0),
	}
	if params.From != nil {
		filter.From = *params.From
	}
	if params.To != nil {
		filter.To = *params.To
	}

	page, err := s.ledger.ListCDRs(r.Context(), filter)
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot list an agent's calls", "error", err, "agentId", agentID)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list calls", nil)
		return
	}
	writeJSON(w, http.StatusOK, s.cdrList(page))
}

// ListDispositions serves the after-call-work vocabulary.
func (s *Server) ListDispositions(w http.ResponseWriter, r *http.Request) {
	items, err := s.ledger.ListDispositions(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot read the disposition vocabulary", "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list dispositions", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// GetMyDay serves the caller's own numbers for the day.
//
// The agent is the session. Somebody else's day is supervision, and the
// aggregates for that live under /reports with a supervisor's guard on them.
func (s *Server) GetMyDay(w http.ResponseWriter, r *http.Request, params api.GetMyDayParams) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	// Today, unless asked otherwise: from local midnight to now rather than to
	// midnight, because occupancy over a day that has not happened yet is not
	// a number anybody wants to read.
	now := time.Now()
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	to := now
	if params.From != nil {
		from = *params.From
	}
	if params.To != nil {
		to = *params.To
	}

	day, err := s.ledger.ReportAgentDay(r.Context(), agentID, from, to)
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot aggregate an agent's day", "error", err, "agentId", agentID)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot aggregate", nil)
		return
	}
	writeJSON(w, http.StatusOK, day)
}

// GetCDR returns one finished call with everything it left behind.
func (s *Server) GetCDR(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	cdr, loaded, ok := s.mayReadCall(w, r, callID)
	if !ok {
		return
	}
	if !loaded {
		var err error
		cdr, err = s.ledger.GetCDR(r.Context(), callID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, http.StatusNotFound, CodeNotFound, "no such call", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the call", nil)
			return
		}
	}

	// The detail view wants the whole story in one round trip.
	transcript, err := s.ledger.ListTranscript(r.Context(), callID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the transcript", nil)
		return
	}
	recordings, err := s.ledger.RecordingsByCall(r.Context(), callID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list recordings", nil)
		return
	}
	lines := make([]api.TranscriptLine, 0, len(transcript))
	for _, line := range transcript {
		lines = append(lines, transcriptLineToAPI(line))
	}
	writeJSON(w, http.StatusOK, api.CDRDetail{
		CDR:        cdrToAPI(cdr),
		Transcript: lines,
		Recordings: recordingsToAPI(recordings),
	})
}

//
// Callbacks: the loop from a promise to its keeping.
//

// ListCallbacks pages the work queue.
func (s *Server) ListCallbacks(w http.ResponseWriter, r *http.Request, params api.ListCallbacksParams) {
	status := ""
	if params.Status != nil {
		status = string(*params.Status)
	}
	rows, total, err := s.ledger.ListCallbacks(r.Context(), status, params.CallID,
		intOr(params.Limit, 50), intOr(params.Offset, 0))
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot list callbacks", nil)
		return
	}
	items := make([]api.Callback, 0, len(rows))
	for _, row := range rows {
		items = append(items, callbackOf(row))
	}
	writeJSON(w, http.StatusOK, api.CallbackList{Items: items, Total: int(total)})
}

// callbackOf maps a stored callback to its contract shape.
func callbackOf(c store.Callback) api.Callback {
	out := api.Callback{
		ID: c.ID, CallID: c.CallID, QueueID: c.QueueID,
		PhoneNumber: c.PhoneNumber, Message: c.Message,
		Status: api.CallbackStatus(c.Status), CreatedAt: c.CreatedAt,
		HandledBy: c.HandledBy, HandledAt: c.HandledAt,
		LastAttemptCallID: c.LastAttemptCallID, LastAttemptAt: c.LastAttemptAt,
	}
	if c.CallerName != "" {
		name := c.CallerName
		out.CallerName = &name
	}
	if c.HandledByName != "" {
		name := c.HandledByName
		out.HandledByName = &name
	}
	if c.LastAttemptStatus != "" {
		status := api.CDRStatus(c.LastAttemptStatus)
		out.LastAttemptStatus = &status
	}
	return out
}

// ClaimCallback marks a callback as being worked by the caller.
func (s *Server) ClaimCallback(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	// handled_by has always held a user id and still does. A key working as
	// an agent writes that agent's person, so a promise is kept by somebody a
	// colleague can go and ask — that a key placed the request is the audit
	// trail's business, not this column's (ruling 2).
	if !ac.IsActingForAPerson() {
		writeError(w, http.StatusForbidden, CodeAgentRequired,
			"a callback is claimed by a person; name the agent this key works for", nil)
		return
	}
	callback, err := s.ledger.ClaimCallback(r.Context(), id, ac.ActorUserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Either it does not exist or someone claimed it first; to the
			// caller both mean the same thing — it is not theirs to work.
			writeError(w, http.StatusConflict, CodeConflict, "the callback is not open", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot claim the callback", nil)
		return
	}
	s.publishCallback(r, events.TypeCallbackUpdated, callback)
	writeJSON(w, http.StatusOK, callbackOf(callback))
}

// ReleaseCallback hands a claimed callback back to the pool.
func (s *Server) ReleaseCallback(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	if !ac.IsActingForAPerson() {
		writeError(w, http.StatusForbidden, CodeAgentRequired,
			"a callback is released by the person holding it", nil)
		return
	}
	callback, err := s.ledger.ReleaseCallback(r.Context(), id, ac.ActorUserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Not claimed, or claimed by somebody else: either way it is not
			// this caller's to let go of.
			writeError(w, http.StatusConflict, CodeConflict, "the callback is not yours to release", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot release the callback", nil)
		return
	}
	s.publishCallback(r, events.TypeCallbackUpdated, callback)
	writeJSON(w, http.StatusOK, callbackOf(callback))
}

// completeCallbackRequest closes a callback.
type completeCallbackRequest struct {
	// Status is DONE or DISMISSED.
	Status string `json:"status"`
}

// CompleteCallback closes a callback as kept or dismissed.
func (s *Server) CompleteCallback(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	var req completeCallbackRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Status != store.CallbackStatusDone && req.Status != store.CallbackStatusDismissed {
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "status must be DONE or DISMISSED",
			map[string]any{"allowed": []string{store.CallbackStatusDone, store.CallbackStatusDismissed}})
		return
	}

	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	if !ac.IsActingForAPerson() {
		writeError(w, http.StatusForbidden, CodeAgentRequired,
			"a callback is completed by the person holding it", nil)
		return
	}
	callback, err := s.ledger.HandleCallback(r.Context(), id, req.Status, ac.ActorUserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, CodeNotFound, "no such callback", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot update the callback", nil)
		return
	}
	s.publishCallback(r, events.TypeCallbackUpdated, callback)
	writeJSON(w, http.StatusOK, callbackOf(callback))
}

// publishCallback announces a callback movement to every signed-in screen.
func (s *Server) publishCallback(r *http.Request, eventType events.Type, callback store.Callback) {
	if s.hub == nil {
		return
	}
	s.hub.Publish(r.Context(), events.Event{
		Type:    eventType,
		CallID:  callback.CallID,
		Payload: map[string]any{"callback": callbackOf(callback)},
		// A callback belongs on every screen that can act on one.
	}, events.Scope{IsBroadcast: true})
}

//
// Reports.
//

// reportPeriod resolves the from/to window, defaulting to today.
func reportPeriod(from, to *time.Time) (time.Time, time.Time) {
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	end := start.AddDate(0, 0, 1)
	if from != nil {
		start = *from
	}
	if to != nil {
		end = *to
	}
	return start, end
}

func (s *Server) GetReportOverview(w http.ResponseWriter, r *http.Request, params api.GetReportOverviewParams) {
	from, to := reportPeriod(params.From, params.To)
	overview, err := s.ledger.ReportOverview(r.Context(), from, to, params.QueueID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot aggregate", nil)
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (s *Server) GetReportQueues(w http.ResponseWriter, r *http.Request, params api.GetReportQueuesParams) {
	from, to := reportPeriod(params.From, params.To)
	items, err := s.ledger.ReportByQueue(r.Context(), from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot aggregate", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) GetReportDaily(w http.ResponseWriter, r *http.Request, params api.GetReportDailyParams) {
	from, to := reportPeriod(params.From, params.To)
	items, err := s.ledger.ReportDaily(r.Context(), from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot aggregate", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// intOr bounds an optional count. A missing, negative or absurd value falls
// back to the default, which is what a page size is for.
func intOr(value *int, def int) int {
	if value == nil || *value < 0 || *value > 1_000_000 {
		return def
	}
	return *value
}

// stringOr reads an optional filter, where absent and empty mean the same.
func stringOr[T ~string](value *T) string {
	if value == nil {
		return ""
	}
	return string(*value)
}

// ListCallQueueEvents answers how routing behaved on one call.
//
// The CDR says how a call ended. It cannot say how it got there: it holds one
// queue id where a caller may have crossed several, and one missed reason
// where the caller may have been offered to a dozen agents in turn. Those
// movements have been written since the beginning and read by nothing (C7),
// so the questions they answer had no answer — and one of them is open.
// Seven calls in this database were offered between ten and thirty-three
// times; the worst reads ABANDONED_WAITING, 220 seconds, one agent id.
//
// Supervision rather than an agent's own view, and deliberately so: these
// rows name the colleagues a call was offered to and who did not take it,
// which is exactly the kind of thing an agent's own stream is kept clear of.
func (s *Server) ListCallQueueEvents(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	if s.ledger == nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the queue events", nil)
		return
	}
	if !s.mayHearCall(w, r, callID) {
		return
	}
	rows, err := s.ledger.QueueEventsByCall(r.Context(), callID)
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot read a call's queue events",
			"callId", callID, "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the queue events", nil)
		return
	}

	// Empty is an answer, not an absence: a call that never entered a queue
	// has no journey, and saying so is different from failing to look.
	items := make([]api.QueueEvent, 0, len(rows))
	for _, row := range rows {
		items = append(items, api.QueueEvent{
			OccurredAt: row.OccurredAt,
			QueueID:    row.QueueID,
			Event:      api.QueueEventName(row.Event),
			AgentID:    row.AgentID,
			WaitMs:     int32(row.WaitMs),
		})
	}
	writeJSON(w, http.StatusOK, api.QueueEventList{Items: items})
}

// ListAuditLogs pages the audit trail.
//
// The table has been written since the beginning and read by nothing (W4/D5):
// every mutating request that succeeded is in it, recorded by middleware rather
// than by each handler, and until now the only way to see any of it was psql.
// A trail nobody can read is not an answer to "who changed this", it is only a
// promise that the answer exists somewhere.
//
// ADMIN only. The trail names accounts and carries what their requests
// contained, which is a wider view than supervision needs.
func (s *Server) ListAuditLogs(w http.ResponseWriter, r *http.Request, params api.ListAuditLogsParams) {
	if s.ledger == nil {
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the audit trail", nil)
		return
	}
	filter := store.AuditFilter{
		ActorID:      params.ActorID,
		ActionPrefix: stringOr(params.ActionPrefix),
		Limit:        intOr(params.Limit, 50),
		Offset:       intOr(params.Offset, 0),
	}
	if params.From != nil {
		filter.From = *params.From
	}
	if params.To != nil {
		filter.To = *params.To
	}

	rows, total, err := s.ledger.ListAuditLogs(r.Context(), filter)
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot read the audit trail", "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the audit trail", nil)
		return
	}

	items := make([]api.AuditEntry, 0, len(rows))
	for _, row := range rows {
		entry := api.AuditEntry{
			AuditID:    row.ID,
			OccurredAt: row.OccurredAt,
			ActorID:    row.ActorID,
			Action:     row.Action,
			TargetKind: row.TargetKind,
			TargetID:   row.TargetID,
			Detail:     row.Detail,
		}
		// Absent rather than empty where there is nothing to say: a deleted
		// account has no name to resolve, and a request whose peer could not
		// be determined has no address.
		if row.ActorUsername != "" {
			name := row.ActorUsername
			entry.ActorUsername = &name
		}
		if row.IP != "" {
			ip := row.IP
			entry.IP = &ip
		}
		// Which credential asked, and as whom. Absent on rows written before
		// keys were a managed credential: the shared secret they were written
		// by had no identity to name, and inventing one now would be a
		// forgery in the one table nobody may forge.
		if row.SubjectKind != "" {
			kind := api.AuditEntrySubjectKind(row.SubjectKind)
			entry.SubjectKind = &kind
			entry.SubjectID = row.SubjectID
			if row.SubjectName != "" {
				name := row.SubjectName
				entry.SubjectName = &name
			}
		}
		entry.AgentID = row.AgentID
		items = append(items, entry)
	}
	writeJSON(w, http.StatusOK, api.AuditEntryList{Items: items, Total: int(total)})
}
