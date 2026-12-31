// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// CallService is the call-control surface used by the API.
type CallService interface {
	Answer(ctx context.Context, callID, agentID uuid.UUID) error
	Hold(ctx context.Context, callID, agentID uuid.UUID) error
	Retrieve(ctx context.Context, callID, agentID uuid.UUID) error
	Mute(ctx context.Context, callID, agentID uuid.UUID) error
	Unmute(ctx context.Context, callID, agentID uuid.UUID) error
	Hangup(ctx context.Context, callID, agentID uuid.UUID) error
	// EndCall ends the whole conversation, for a caller with no leg of their
	// own to leave. Hangup is the agent's operation and takes an agent; this
	// one takes none, because there is nobody on the call to name.
	EndCall(ctx context.Context, callID uuid.UUID) error
	Transfer(ctx context.Context, callID, agentID uuid.UUID, destination string) error
	// Monitor attaches a supervisor's phone to an agent's leg on a call, in
	// one of the api.MonitorMode modes. ErrNoAgentLeg when the agent is not
	// on the call.
	Monitor(ctx context.Context, callID, agentID, supervisorID uuid.UUID, supervisorExtension, mode string) error
	// Monitoring is what a supervisor is monitoring, if anything.
	Monitoring(supervisorID uuid.UUID) (telephony.Monitoring, bool)
	// CheckMonitoring repairs, in the background, a state whose leg the switch
	// no longer has.
	CheckMonitoring(ctx context.Context, supervisorID uuid.UUID)
	// LeaveMonitoring ends a supervisor's own monitoring leg. Nothing to end is
	// no error; an error leaves the state as it was.
	LeaveMonitoring(ctx context.Context, supervisorID uuid.UUID) error
	// EndMonitoring ends a supervisor's monitoring leg because they are signed
	// out: the state goes at once, and a leg the switch cannot be told to end
	// now is ended when it can. It does not wait for the switch, touches no call
	// their phone is a party to, and logs its own failures.
	EndMonitoring(ctx context.Context, supervisorID uuid.UUID)
	SendDTMF(ctx context.Context, callID, agentID uuid.UUID, digits string) error
	CallsForAgent(agentID uuid.UUID) []telephony.Snapshot
	// CheckLegs ends, in the background, the legs of the agent's calls that the
	// switch no longer has: what repairs a lost hangup (#1006).
	CheckLegs(ctx context.Context, agentID uuid.UUID)
	AllCalls() []telephony.Snapshot
	// WaitingCalls is the queue's own view: who has joined and not yet
	// reached anybody. It cannot be derived from the calls above — a caller
	// on hold music in a queue looks like any other live call.
	WaitingCalls(queueIDs []uuid.UUID) []telephony.WaitingCall
	// AllWaitingCalls is the same view across every queue, for whoever
	// watches the whole floor rather than working one line of it.
	AllWaitingCalls() []telephony.WaitingCall
	// PatchUserData merges business data into a live call and answers with
	// the result and what moved. All of the patch lands or none of it does.
	PatchUserData(callID, agentID uuid.UUID, patch map[string]any) (
		map[string]any, telephony.UserDataChange, error)
}

// PatchUserData attaches business data to a call that is already running.
//
// The order number a backend resolved after the call arrived, the case the
// agent opened while talking: things nobody could have known when the call was
// placed, which is the only reason this exists separately from the userData
// createCall already takes.
//
// RFC 7386, so null removes a key. That is why the patch's values are
// *string here and plain strings on the way in: a JSON null and an absent key
// are different instructions, and only a pointer can tell them apart.
func (s *Server) PatchUserData(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	var req api.PatchUserDataRequest
	if !decode(w, r, &req) {
		return
	}
	// The shape of the patch is refused here, where refusing costs nothing and
	// the answer is exact: a value too long, or more keys than a call may hold
	// at all. What cannot be judged without the call — whether *this* call has
	// room — is the merge's to refuse, and it does so without writing.
	if err := checkUserDataPatch(req.UserData); err != nil {
		writeError(w, http.StatusBadRequest, CodeUserDataTooLarge, err.Error(),
			map[string]any{"maxKeys": userDataMaxKeys, "maxValueBytes": userDataMaxValueBytes})
		return
	}

	patch := make(map[string]any, len(req.UserData))
	for k, v := range req.UserData {
		if v == nil {
			patch[k] = nil
			continue
		}
		patch[k] = *v
	}

	result, change, err := s.calls.PatchUserData(callID, agentID, patch)
	switch {
	case err == nil:
	case errors.Is(err, telephony.ErrCallNotFound):
		writeError(w, http.StatusNotFound, CodeCallNotFound, "no such call", nil)
		return
	case errors.Is(err, telephony.ErrNotCallParty):
		writeError(w, http.StatusForbidden, CodeNotCallParty, "you are not on this call", nil)
		return
	case errors.Is(err, telephony.ErrUserDataWouldNotFit):
		// wouldNotFit names the keys that were over the line, which is what a
		// client needs to build a retry that works — not every key it sent.
		// Nothing was written either way, and the message says so.
		writeError(w, http.StatusConflict, CodeUserDataTooLarge,
			"this call has no room for all of these keys, and none of them were written",
			map[string]any{"maxKeys": userDataMaxKeys, "wouldNotFit": change.Dropped})
		return
	default:
		slog.ErrorContext(r.Context(), "patching business data failed", "error", err, "callId", callID)
		writeError(w, http.StatusInternalServerError, CodeInternal, "could not attach the business data", nil)
		return
	}

	writeJSON(w, http.StatusOK, api.UserDataResponse{
		UserData:    userDataForWire(result),
		ChangedKeys: emptyIfNil(change.Changed),
		DeletedKeys: emptyIfNil(change.Deleted),
	})
}

// userDataForWire narrows the call's map to the contract's shape. Values are
// strings by contract and by every path that writes them; anything else could
// only come from a future writer that broke that rule, and rendering it with
// %v here would let it out onto the wire looking legitimate.
func userDataForWire(data map[string]any) api.UserData {
	out := make(api.UserData, len(data))
	for k, v := range data {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// emptyIfNil keeps a required array out of the response as [] rather than
// null: the contract says the field is always there, and a client iterating it
// should not have to check.
func emptyIfNil(keys []string) []string {
	if keys == nil {
		return []string{}
	}
	return keys
}

// checkUserDataPatch applies the same bounds as checkUserData to a patch,
// where a null value is a deletion rather than a value to measure.
func checkUserDataPatch(patch api.UserDataPatch) error {
	if len(patch) > userDataMaxKeys {
		return fmt.Errorf("userData has %d keys, at most %d are accepted",
			len(patch), userDataMaxKeys)
	}
	for k, v := range patch {
		if v == nil {
			continue
		}
		if len(*v) > userDataMaxValueBytes {
			return fmt.Errorf("userData[%q] is %d bytes, at most %d are accepted",
				k, len(*v), userDataMaxValueBytes)
		}
	}
	return nil
}

// ListMyCalls lists the calls the caller is currently a party to.
func (s *Server) ListMyCalls(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	calls := s.calls.CallsForAgent(agentID)
	writeJSON(w, http.StatusOK, api.CallList{Items: callSnapshotsToAPI(calls)})
	// The agent's page reads this as it loads, so a reload gets them off a call
	// that is over. The answer does not wait for the switch.
	s.calls.CheckLegs(r.Context(), agentID)
}

// ListWaitingCalls lists the callers waiting in the queues this subject staffs,
// or every queue for one that sees the whole floor, along with the queues
// themselves.
//
// The queues come from the staffing, not from the request: an agent works the
// line they are on and a supervisor covers the ones they staff, and the same
// rule already decides which queue events reach their event stream.
//
// The queues ride along because the waiting callers cannot stand in for them.
// An agent on a quiet line and an agent on no line at all both have nothing
// waiting, and a cockpit that renders only the callers tells them apart by
// showing the same emptiness for both — which is how a staffing mistake goes
// unnoticed until a call never arrives.
func (s *Server) ListWaitingCalls(w http.ResponseWriter, r *http.Request) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	queues, err := s.catalog.Queues(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "cannot read the queues", "error", err)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read your queues", nil)
		return
	}
	// Every line, or the lines this subject works. calls:read:all is what
	// says which.
	if ac.Has(api.ScopeCallsReadAll) {
		writeJSON(w, http.StatusOK, api.WaitingCallList{
			Items:  waitingCallsToAPI(s.calls.AllWaitingCalls()),
			Queues: staffedQueues(queues, nil),
		})
		return
	}

	set, ok := s.supervisedLive(w, r, ac)
	if !ok {
		return
	}
	var queueIDs []uuid.UUID
	if set != nil {
		queueIDs = set.QueueIDs
	} else {
		agentID, ok := s.agentIDFor(w, r)
		if !ok {
			return
		}
		if queueIDs, err = s.agentDir.QueuesForAgent(r, agentID); err != nil {
			slog.ErrorContext(r.Context(), "cannot resolve staffed queues", "error", err, "agentId", agentID)
			writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read your queues", nil)
			return
		}
	}
	writeJSON(w, http.StatusOK, api.WaitingCallList{
		Items:  waitingCallsToAPI(s.calls.WaitingCalls(queueIDs)),
		Queues: staffedQueues(queues, queueIDs),
	})
}

// staffedQueues renders the queues a reader works, in the catalogue's own
// order. A nil filter means every queue; otherwise only the ids given, and a
// staffed queue the catalogue no longer has is simply absent rather than a row
// with no name.
func staffedQueues(queues []catalog.Queue, only []uuid.UUID) []api.StaffedQueue {
	var wanted map[uuid.UUID]bool
	if only != nil {
		wanted = make(map[uuid.UUID]bool, len(only))
		for _, id := range only {
			wanted[id] = true
		}
	}
	// Never nil: the contract says this array is always present, and an agent
	// on no queue at all is exactly the case the field exists to report.
	out := make([]api.StaffedQueue, 0, len(queues))
	for _, q := range queues {
		if wanted != nil && !wanted[q.ID] {
			continue
		}
		out = append(out, api.StaffedQueue{
			QueueID:         q.ID,
			Name:            q.Name,
			DisplayName:     q.DisplayName,
			SLAThresholdSec: q.SLAThresholdSec,
		})
	}
	return out
}

// ListCalls lists the live calls, for supervision: every one, or those the
// subject supervises.
func (s *Server) ListCalls(w http.ResponseWriter, r *http.Request) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	set, ok := s.supervisedLive(w, r, ac)
	if !ok {
		return
	}
	snaps := s.calls.AllCalls()
	if set != nil {
		snaps = slices.DeleteFunc(snaps, func(snap telephony.Snapshot) bool { return !set.Covers(snap.Involved) })
	}
	writeJSON(w, http.StatusOK, api.CallList{Items: callSnapshotsToAPI(snaps)})
}

func callSnapshotsToAPI(snaps []telephony.Snapshot) []api.CallSnapshot {
	out := make([]api.CallSnapshot, 0, len(snaps))
	for _, snap := range snaps {
		out = append(out, callSnapshotToAPI(snap))
	}
	return out
}

func callSnapshotToAPI(snap telephony.Snapshot) api.CallSnapshot {
	parties := make([]api.PartySnapshot, 0, len(snap.Parties))
	for _, p := range snap.Parties {
		parties = append(parties, partySnapshotToAPI(p))
	}
	out := api.CallSnapshot{
		CallID:    snap.CallID,
		CallType:  api.CallType(snap.CallType),
		State:     api.CallState(snap.State),
		QueueID:   snap.QueueID,
		Parties:   parties,
		CreatedAt: snap.CreatedAt,
		EndedAt:   snap.EndedAt,
	}
	if snap.Language != "" {
		lang := snap.Language
		out.Language = &lang
	}
	if len(snap.UserData) > 0 {
		ud := snap.UserData
		out.UserData = &ud
	}
	if q := queueFactsToAPI(snap.Queue); q != nil {
		out.Queue = q
	}
	return out
}

func partySnapshotToAPI(p telephony.PartySnapshot) api.PartySnapshot {
	out := api.PartySnapshot{
		PartyID:    p.PartyID,
		ChannelID:  p.ChannelID,
		Role:       api.PartyRole(p.Role),
		State:      api.PartyState(p.State),
		AgentID:    p.AgentID,
		CreatedAt:  p.CreatedAt,
		AnsweredAt: p.AnsweredAt,
		ReleasedAt: p.ReleasedAt,
	}
	if p.Number != "" {
		v := p.Number
		out.Number = &v
	}
	if p.OtherNumber != "" {
		v := p.OtherNumber
		out.OtherNumber = &v
	}
	if p.ExtensionNumber != "" {
		v := p.ExtensionNumber
		out.ExtensionNumber = &v
	}
	if p.IsBotLeg {
		v := true
		out.IsBotLeg = &v
	}
	if p.IsMuted {
		v := true
		out.IsMuted = &v
	}
	return out
}

func queueFactsToAPI(q telephony.QueueFacts) *api.QueueFacts {
	if q == (telephony.QueueFacts{}) {
		return nil
	}
	out := &api.QueueFacts{AgentID: q.AgentID}
	if q.Name != "" {
		v := q.Name
		out.Name = &v
	}
	if !q.JoinedAt.IsZero() {
		t := q.JoinedAt
		out.JoinedAt = &t
	}
	if !q.BridgedAt.IsZero() {
		t := q.BridgedAt
		out.BridgedAt = &t
	}
	if !q.LeftAt.IsZero() {
		t := q.LeftAt
		out.LeftAt = &t
	}
	if q.Cause != "" {
		v := q.Cause
		out.Cause = &v
	}
	if q.CancelReason != "" {
		v := q.CancelReason
		out.CancelReason = &v
	}
	return out
}

func waitingCallsToAPI(calls []telephony.WaitingCall) []api.WaitingCall {
	out := make([]api.WaitingCall, 0, len(calls))
	for _, c := range calls {
		item := api.WaitingCall{
			CallID:           c.CallID,
			CallType:         api.CallType(c.CallType),
			FromNumber:       c.FromNumber,
			QueueID:          c.QueueID,
			QueueName:        c.QueueName,
			QueueDisplayName: c.QueueDisplayName,
			SLAThresholdSec:  c.SLAThresholdSec,
			JoinedAt:         c.JoinedAt,
		}
		if c.Language != "" {
			v := c.Language
			item.Language = &v
		}
		if len(c.UserData) > 0 {
			ud := c.UserData
			item.UserData = &ud
		}
		out = append(out, item)
	}
	return out
}

//
// The control operations themselves. Each one is the contract operation, and
// each acts on the call id the wrapper already parsed.
//

func (s *Server) AnswerCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	s.callOp(w, r, callID, s.calls.Answer)
}

func (s *Server) HoldCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	s.callOp(w, r, callID, s.calls.Hold)
}

func (s *Server) RetrieveCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	s.callOp(w, r, callID, s.calls.Retrieve)
}

func (s *Server) MuteCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	s.callOp(w, r, callID, s.calls.Mute)
}

func (s *Server) UnmuteCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	s.callOp(w, r, callID, s.calls.Unmute)
}

// HangupCall ends a leg or a call, depending on what the caller has.
//
// A subject with an agent identity has a leg and ends that; one with none can
// only end the call. One verb rather than two, because "hang up" is what both
// are asking for and the difference is entirely in what the asker is holding —
// the same reading that makes an agent's dial and a system's dial one
// POST /calls.
//
// Ending any call rather than only ones the caller placed: a narrower rule
// would need every call to record who ordered it, which nothing does today. So
// a leaked key that holds calls:control can end any call.
func (s *Server) HangupCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	if ac.IsAgent() {
		s.callOp(w, r, callID, s.calls.Hangup)
		return
	}
	s.callResult(w, r, callID, s.calls.EndCall(r.Context(), callID))
}

func (s *Server) SendCallDTMF(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	var req api.DTMFRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil ||
		req.Digits == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"digits are required", map[string]any{"field": "digits"})
		return
	}
	s.callOp(w, r, callID, func(ctx context.Context, callID, agentID uuid.UUID) error {
		return s.calls.SendDTMF(ctx, callID, agentID, req.Digits)
	})
}

func (s *Server) TransferCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	var req api.TransferRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil ||
		req.Destination == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"destination is required", map[string]any{"field": "destination"})
		return
	}
	s.callOp(w, r, callID, func(ctx context.Context, callID, agentID uuid.UUID) error {
		return s.calls.Transfer(ctx, callID, agentID, req.Destination)
	})
}

// MonitorCall lets a supervisor listen to, whisper into or join an agent's
// call from their own phone.
//
// The phone is resolved, never named: it is the one they are signed in at when
// they also work as an agent, else the one bound to their agent identity in
// configuration. Asking the caller which phone to ring would let a supervisor
// raise somebody else's handset and put a live conversation into it, and it is
// a question the platform can already answer.
func (s *Server) MonitorCall(w http.ResponseWriter, r *http.Request, callID uuid.UUID) {
	var req api.MonitorRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "malformed body", nil)
		return
	}
	if !req.Mode.Valid() {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"mode must be LISTEN, WHISPER or BARGE", map[string]any{"field": "mode"})
		return
	}
	if req.AgentID == uuid.Nil {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"agentId is required", map[string]any{"field": "agentId"})
		return
	}
	ac, ok := mustAuth(w, r)
	if !ok || !s.maySuperviseAgent(w, r, ac, req.AgentID) {
		return
	}
	// Listening in is done from a phone, and the phone is the one bound to
	// the listener's own agent identity. calls:monitor already said they may;
	// this says they have somewhere to hear it.
	if !ac.IsAgent() {
		writeError(w, http.StatusConflict, CodeConflict,
			"this account has no phone; bind one to it first", nil)
		return
	}
	supervisorID := ac.AgentID
	// Listening to yourself is a feedback loop, not supervision.
	if supervisorID == req.AgentID {
		writeError(w, http.StatusConflict, CodeConflict, "you cannot monitor your own call", nil)
		return
	}
	extension, err := s.monitoringPhoneOf(r.Context(), supervisorID)
	if err != nil {
		writePresenceUnread(w, r, err)
		return
	}
	if extension == "" {
		writeError(w, http.StatusConflict, CodeConflict,
			"this account has no phone; bind one to it first", nil)
		return
	}
	if !s.isPhoneReachable(w, r, extension) {
		return
	}

	err = s.calls.Monitor(r.Context(), callID, req.AgentID, supervisorID, extension, string(req.Mode))
	if errors.Is(err, telephony.ErrNoAgentLeg) {
		writeError(w, http.StatusConflict, CodeConflict, "the agent is not on this call", nil)
		return
	}
	s.callResult(w, r, callID, err)
}

// GetMonitoring answers what the caller is monitoring, so a reloaded page or an
// integration knows it without waiting for an event.
func (s *Server) GetMonitoring(w http.ResponseWriter, r *http.Request) {
	supervisorID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	m, ok := s.calls.Monitoring(supervisorID)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	out := api.Monitoring{
		CallID: m.CallID, AgentID: m.AgentID, AgentExtensionNumber: m.AgentExtensionNumber,
		Mode: api.MonitorMode(m.Mode), State: api.MonitoringState(m.State), EnteredAt: m.EnteredAt,
		IsModeChange: m.IsModeChange, IsInterrupted: m.IsInterrupted,
	}
	if m.Cause != "" {
		out.Cause = &m.Cause
	}
	writeJSON(w, http.StatusOK, out)
	s.calls.CheckMonitoring(r.Context(), supervisorID)
}

// EndMonitoring takes the caller off the call they monitor. The leg is found by
// who they are, so no request can name somebody else's.
func (s *Server) EndMonitoring(w http.ResponseWriter, r *http.Request) {
	supervisorID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	err := s.calls.LeaveMonitoring(r.Context(), supervisorID)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, esl.ErrTimeout):
		slog.WarnContext(r.Context(), "leaving a monitored call sent and not confirmed by the switch; it may still run",
			"error", err, "agentId", supervisorID)
		w.WriteHeader(http.StatusAccepted)
	case errors.Is(err, esl.ErrDown):
		writeError(w, http.StatusServiceUnavailable, CodeSwitchDown, "the switch is unreachable", nil)
	default:
		slog.ErrorContext(r.Context(), "leaving a monitored call failed", "error", err, "agentId", supervisorID)
		writeError(w, http.StatusInternalServerError, CodeInternal, "the switch rejected the request", nil)
	}
}

// monitoringPhoneOf is the phone a person listens in from: where they are
// signed in beats where they are configured, because a supervisor who took a
// seat on the floor is at that seat. Empty when they are signed in nowhere and
// no phone is bound to them.
func (s *Server) monitoringPhoneOf(ctx context.Context, agentID uuid.UUID) (string, error) {
	p, err := s.agents.Presence(ctx, agentID)
	if err != nil || p.ExtensionNumber != "" {
		return p.ExtensionNumber, err
	}
	return s.agents.BoundExtensionFor(ctx, agentID)
}

// callOp runs one call operation on behalf of the calling agent. The call id
// arrives already parsed by the generated wrapper.
//
// Every operation acts through the caller's own agent identity, so an agent
// can only control a call they are actually part of: the call id in the path
// is never enough on its own.
func (s *Server) callOp(w http.ResponseWriter, r *http.Request, callID uuid.UUID, run func(context.Context, uuid.UUID, uuid.UUID) error) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	s.callResult(w, r, callID, run(r.Context(), callID, agentID))
}

// callResult turns what the switch said into the one answer every call
// operation gives. Split from callOp because not every such operation is an
// agent's: ending a call takes no agent, and it still owes the caller the same
// vocabulary of failures.
//
// A command the switch did not answer (esl.ErrTimeout) is 202 like one it
// accepted (#303). It was written, and a stalled switch runs what it has read
// when it recovers: a hangup ends the call a minute later, a transfer moves the
// caller. Answering 500 "the switch rejected the request" told the client
// something false and invited a retry that raced the first. 202 already says
// what is true of every one of these operations, accepted and not yet done;
// the outcome arrives as an event. Nothing is retried here.
func (s *Server) callResult(w http.ResponseWriter, r *http.Request, callID uuid.UUID, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusAccepted)
	case errors.Is(err, esl.ErrTimeout):
		slog.WarnContext(r.Context(), "call operation sent and not confirmed by the switch; it may still run",
			"error", err, "callId", callID)
		w.WriteHeader(http.StatusAccepted)
	case errors.Is(err, telephony.ErrTransferInFlight):
		writeError(w, http.StatusConflict, CodeTransferInProgress,
			"a transfer of this caller is already on its way and the switch has not confirmed it; "+
				"its outcome arrives on the event stream", nil)
	case errors.Is(err, telephony.ErrCallNotFound):
		writeError(w, http.StatusNotFound, CodeCallNotFound, "no such call", nil)
	case errors.Is(err, telephony.ErrNoAgentLeg), errors.Is(err, telephony.ErrNotCallParty):
		writeError(w, http.StatusForbidden, CodeNotCallParty, "you are not on this call", nil)
	case errors.Is(err, telephony.ErrNoExtensionLeg):
		writeError(w, http.StatusConflict, CodeConflict,
			"this call has no leg at an extension to hang up", nil)
	case errors.Is(err, telephony.ErrLegNotAnswered):
		writeError(w, http.StatusConflict, CodeConflict,
			"your phone has not been answered on this call, so there is nothing to mute", nil)
	case errors.Is(err, telephony.ErrNotForCallType):
		writeError(w, http.StatusConflict, CodeOperationNotAllowedForCallType,
			"this is not available on an internal call", nil)
	case errors.Is(err, telephony.ErrInvalidDTMF):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"digits must be 0-9, A-D, * or #", map[string]any{"field": "digits"})
	case errors.Is(err, telephony.ErrInvalidDestination):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"a destination is an extension or a number: 1 to 20 digits with an optional leading +",
			map[string]any{"field": "destination", "rule": "DESTINATION_FORMAT"})
	case errors.Is(err, esl.ErrDown):
		writeError(w, http.StatusServiceUnavailable, CodeSwitchDown, "the switch is unreachable", nil)
	default:
		slog.ErrorContext(r.Context(), "call operation failed", "error", err, "callId", callID)
		writeError(w, http.StatusInternalServerError, CodeInternal, "the switch rejected the request", nil)
	}
}
