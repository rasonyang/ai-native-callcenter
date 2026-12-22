// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// OutboundService places calls on request.
type OutboundService interface {
	Dial(ctx context.Context, req outbound.AgentDialRequest) (uuid.UUID, error)
	DialAI(ctx context.Context, req outbound.AIDialRequest) (uuid.UUID, error)
}

// callIDMustBeV7 is the refusal's sentence for a client-minted callId.
const callIDMustBeV7 = "callId must be a UUIDv7 (version 7, RFC 4122 variant); leave it out to have one minted"

// didNamesNoDID is the refusal's sentence for an AI_OUTBOUND did that is no
// DID's number. The contract's didIsNotANumber example quotes it.
const didNamesNoDID = "did names no DID: it must be the DID's number (the number field of GET /dids), not its id"

// isUUIDv7 reports whether id is a version 7 UUID of the RFC 4122 variant. The
// nil UUID is neither.
func isUUIDv7(id uuid.UUID) bool {
	return id.Version() == 7 && id.Variant() == uuid.RFC4122
}

// CreateCall places a call: one entry point, told apart by kind.
//
// Both kinds create an OUTBOUND call and both are idempotent by a
// client-minted callId, so what actually differs is who is raised first — the
// customer, to be handed to the bot, or an agent's phone, to be joined to the
// customer once they pick up. That is a parameter, not an endpoint, which is
// what design 04 said before the click-to-dial path grew one of its own.
func (s *Server) CreateCall(w http.ResponseWriter, r *http.Request) {
	var req api.CreateCallRequest
	if !decode(w, r, &req) {
		return
	}
	// kind is optional and defaults to AGENT_OUTBOUND: a plain {to} is a
	// click-to-dial, the call an integration places most often. AI_OUTBOUND
	// has to be asked for by name, since it also needs a second scope.
	kind := api.CreateCallRequestKindAGENTOUTBOUND
	if req.Kind != nil {
		kind = *req.Kind
	}
	if !kind.Valid() {
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "unknown kind",
			map[string]any{"allowed": []string{
				string(api.CreateCallRequestKindAIOUTBOUND),
				string(api.CreateCallRequestKindAGENTOUTBOUND),
			}})
		return
	}
	if req.UserData != nil {
		if err := checkUserData(*req.UserData); err != nil {
			writeError(w, http.StatusBadRequest, CodeUserDataTooLarge, err.Error(),
				map[string]any{"maxKeys": userDataMaxKeys, "maxValueBytes": userDataMaxValueBytes})
			return
		}
	}
	// The language rides the call to the switch and to the bot, so it is the
	// tag the contract describes or nothing. Checked whatever the kind, as the
	// contract states it, and as sent: empty means the DID's own.
	if req.Language != nil && *req.Language != "" && !catalog.IsLanguageTag(*req.Language) {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, catalog.LanguageTagRule,
			map[string]any{"field": "language", "rule": "LANGUAGE_SUBTAG"})
		return
	}

	// A client-minted id is a UUIDv7 or nothing (#400): call ids are
	// time-ordered. Checked before any path can dial or write, the callback's
	// attempt mark included. Omitted, the server mints one.
	if req.CallID != nil {
		if !isUUIDv7(*req.CallID) {
			writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, callIDMustBeV7,
				map[string]any{"field": "callId", "rule": "UUID_V7"})
			return
		}
		noteCallID(r.Context(), *req.CallID)
	}

	switch kind {
	case api.CreateCallRequestKindAIOUTBOUND:
		s.createAICall(w, r, req)
	case api.CreateCallRequestKindAGENTOUTBOUND:
		s.createAgentCall(w, r, req)
	}
}

// createAICall originates the customer leg and hands whoever answers to the
// bot running the DID's flow.
//
// The second scope cannot live in the contract's security block, because its
// alternatives choose between credentials and this route serves two kinds of
// call with two different answers: click-to-dial is an agent's own work,
// starting a bot on a number is an operations decision. calls:create reaches
// the operation; the contract's x-body-scopes on createCall states what
// kind=AI_OUTBOUND requires on top of it (calls:create:ai, owner ruling
// 2026-08-31), and it is applied here, where the kind first exists, from the
// generated table rather than from a literal.
//
// The scope exists because the baseline's rule was a SUPERVISOR check inside
// this handler — exactly the shape docs/auth/scopemap.py cannot see, since it
// reads the routing table's guards and this one was never there. Letting
// calls:create alone through would have handed every agent the ability to
// launch outbound bot campaigns, an escalation nobody ruled on. The script
// now carries a HANDLER_CHECKS table so the next one of these is in the
// derivation rather than outside it.
func (s *Server) createAICall(w http.ResponseWriter, r *http.Request, req api.CreateCallRequest) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	for _, scope := range api.ScopesForBody("createCall", string(api.CreateCallRequestKindAIOUTBOUND)) {
		if !ac.Has(scope) {
			writeError(w, http.StatusForbidden, CodeInsufficientScope,
				"starting the bot on a number is not the same act as placing a call",
				map[string]any{"requiredScope": scope})
			return
		}
	}

	dial := outbound.AIDialRequest{To: req.To}
	if req.UserData != nil {
		dial.UserData = *req.UserData
	}
	if req.DID != nil {
		dial.DIDNumber = *req.DID
	}
	if req.Language != nil {
		dial.Language = *req.Language
	}
	if req.CallID != nil {
		dial.CallID = *req.CallID
	}

	callID, err := s.outbound.DialAI(r.Context(), dial)
	noteCallID(r.Context(), callID)
	if err != nil {
		if errors.Is(err, outbound.ErrAlreadyPlaced) {
			// The retry did its job: the call exists. Point at it.
			writeDuplicate(w, callID)
			return
		}
		if errors.Is(err, outbound.ErrPlacementUnconfirmed) {
			writeUnconfirmed(w, callID)
			return
		}
		writeOutboundError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, api.CreateCallResponse{CallID: callID})
}

// createAgentCall places a click-to-dial: an agent's phone is raised first and
// the destination is dialled when that leg answers.
//
// Who may name which phone is the whole of the authorization here. An agent
// dials from the phone they signed in at and may name no other, which is the
// same rule their call-control operations follow — a signed-in identity acts
// as itself. A supervisor and the API key have no phone of their own, so they
// must say which one to raise, and the phone is checked against the switch
// rather than against presence: a system integrating with this places calls
// for agents who are on the floor with a registered phone and never signed
// into this application at all, and presence has nothing to say about them.
func (s *Server) createAgentCall(w http.ResponseWriter, r *http.Request, req api.CreateCallRequest) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}

	var extension, callcenterName string
	switch {
	case req.ExtensionNumber == nil || *req.ExtensionNumber == "":
		// No extension named: the caller means their own, so they had better
		// have one.
		if !ac.IsAgent() {
			writeError(w, http.StatusBadRequest, CodeValidationFailed,
				"name the extension to dial from", nil)
			return
		}
		agentID := ac.AgentID
		presence, err := s.agents.Presence(r.Context(), agentID)
		if err != nil {
			writePresenceUnread(w, r, err)
			return
		}
		if presence.ExtensionNumber == "" {
			writeError(w, http.StatusConflict, CodeConflict, "sign in to a phone first", nil)
			return
		}
		extension = presence.ExtensionNumber
		// The switch's own name for this agent, so mod_callcenter can be told
		// they are on a call and stop offering them queue calls while they are.
		callcenterName = s.agents.CallcenterNameFor(r.Context(), agentID)

	default:
		extension = *req.ExtensionNumber
		// An agent naming a phone may only name their own, and a supervisor
		// their own or one where an agent they supervise is signed in.
		// Somebody who may see the whole floor's calls is naming a phone on
		// purpose and is taken at their word; that is the same line
		// calls:read:all draws everywhere else, and it is the capability
		// rather than the rank that draws it now.
		set, ok := s.supervisedLive(w, r, ac)
		if !ok {
			return
		}
		if set != nil {
			isOwn := false
			if ac.IsAgent() {
				own, err := s.monitoringPhoneOf(r.Context(), ac.AgentID)
				if err != nil {
					writePresenceUnread(w, r, err)
					return
				}
				isOwn = own == extension
			}
			agentID, isStaffed := s.agents.AgentAtExtension(r.Context(), extension)
			if !isOwn && !(isStaffed && set.CoversAgent(agentID)) {
				writeError(w, http.StatusForbidden, CodeForbidden,
					"dial from your own phone, or from one where an agent you supervise is signed in", nil)
				return
			}
		} else if ac.IsAgent() && !ac.Has(api.ScopeCallsReadAll) {
			presence, err := s.agents.Presence(r.Context(), ac.AgentID)
			if err != nil {
				writePresenceUnread(w, r, err)
				return
			}
			// Rejected rather than quietly redirected: a cockpit that sent
			// the wrong extension has a bug, and dialling from the right one
			// anyway would hide it.
			if presence.ExtensionNumber != extension {
				writeError(w, http.StatusForbidden, CodeForbidden,
					"an agent dials from their own phone", nil)
				return
			}
		}
		if !s.isPhoneReachable(w, r, extension) {
			return
		}
		// Somebody may still be signed in at the named phone; if they are,
		// their queues need telling just the same.
		if agentID, ok := s.agents.AgentAtExtension(r.Context(), extension); ok {
			callcenterName = s.agents.CallcenterNameFor(r.Context(), agentID)
		}
	}

	dial := outbound.AgentDialRequest{
		AgentExtension: extension,
		To:             req.To,
		CallcenterName: callcenterName,
	}
	if req.UserData != nil {
		dial.UserData = *req.UserData
	}
	if req.CallID != nil {
		dial.CallID = *req.CallID
	}

	// A dial made to keep a callback is checked against the callback before
	// anything is sent: nobody else's promise gets a call recorded against
	// it. The check writes nothing. The attempt is written once the call is
	// placed (keepCallback), under an id minted here so the two can be joined
	// when the call's CDR lands; a dial refused before the phone rings leaves
	// the callback's last attempt as it was (#478).
	if req.CallbackID != nil {
		if s.ledger == nil || !ac.IsActingForAPerson() {
			writeError(w, http.StatusBadRequest, CodeValidationFailed,
				"a callback is kept by a signed-in agent", nil)
			return
		}
		if dial.CallID == uuid.Nil {
			dial.CallID = uuid.Must(uuid.NewV7())
		}
		isHeld, err := s.ledger.IsCallbackHeldBy(r.Context(), *req.CallbackID, ac.ActorUserID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the callback", nil)
			return
		}
		if !isHeld {
			writeError(w, http.StatusConflict, CodeConflict, "claim the callback before calling back", nil)
			return
		}
	}

	callID, err := s.outbound.Dial(r.Context(), dial)
	noteCallID(r.Context(), callID)
	if err != nil {
		if errors.Is(err, outbound.ErrAlreadyPlaced) {
			// Nothing was placed by this request: the call it names was, by an
			// earlier one, which noted it on the callback when it did. Noting
			// it again would only move that attempt's time, wipe the outcome
			// its CDR gave it, or put it back over a newer attempt.
			writeDuplicate(w, callID)
			return
		}
		if errors.Is(err, outbound.ErrPlacementUnconfirmed) {
			// The agent's phone may still ring: the call is kept, and so is
			// the callback's note of it.
			s.keepCallback(r, req.CallbackID, callID, ac.ActorUserID)
			writeUnconfirmed(w, callID)
			return
		}
		writeOutboundError(w, r, err)
		return
	}
	s.keepCallback(r, req.CallbackID, callID, ac.ActorUserID)
	writeJSON(w, http.StatusCreated, api.CreateCallResponse{CallID: callID})
}

// callbackMarkTimeout bounds the write of a callback's attempt after its call
// was placed.
const callbackMarkTimeout = 5 * time.Second

// keepCallback notes on the callback, if the dial was made to keep one, the
// call just placed to keep it, and tells every screen. The call is placed by
// now, so nothing here changes the answer: a client that has gone away still
// gets its attempt written, and a write that fails is logged and the call
// answered as placed. A claim lost while the call was being placed (released,
// or closed) leaves the callback alone; it is no longer the caller's.
func (s *Server) keepCallback(r *http.Request, callbackID *uuid.UUID, callID, userID uuid.UUID) {
	if callbackID == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), callbackMarkTimeout)
	defer cancel()
	callback, err := s.ledger.MarkCallbackAttempt(ctx, *callbackID, callID, userID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		slog.WarnContext(ctx, "callback attempt not noted: the claim was lost while the call was being placed",
			"callId", callID, "callbackId", *callbackID)
		return
	case err != nil:
		slog.ErrorContext(ctx, "callback attempt not noted", "callId", callID, "callbackId", *callbackID, "error", err)
		return
	}
	s.publishCallback(r, events.TypeCallbackUpdated, callback)
}

// isPhoneReachable refuses a call at a phone that cannot take it, and says
// which way it cannot.
//
// An extension the switch has never mentioned is refused as unknown rather
// than as unregistered: the two are different mistakes — a typo in an
// integration versus a phone that is switched off — and an operator reading
// the error has to be able to tell them apart.
func (s *Server) isPhoneReachable(w http.ResponseWriter, r *http.Request, extension string) bool {
	isRegistered, isInService, isKnown, err := s.agents.DeviceAtExtension(r.Context(), extension)
	switch {
	case err != nil:
		writePresenceUnread(w, r, err)
		return false
	case !isKnown:
		writeError(w, http.StatusConflict, CodeConflict, "no such phone", nil)
		return false
	case !isRegistered:
		writeError(w, http.StatusConflict, CodeConflict, "the phone is not registered", nil)
		return false
	case !isInService:
		writeError(w, http.StatusConflict, CodeConflict, "the phone is not answering", nil)
		return false
	}
	return true
}

// writeDuplicate answers a retry that named a call already placed.
func writeDuplicate(w http.ResponseWriter, callID uuid.UUID) {
	isDuplicate := true
	writeJSON(w, http.StatusOK, api.CreateCallResponse{CallID: callID, IsDuplicate: &isDuplicate})
}

// writeUnconfirmed answers a placement the switch has not confirmed (#221,
// #302): the originate reached it and its reply did not come back, in time or
// before the link closed, so the customer may still be called. Not an error,
// because it may not be one, and never SWITCH_DOWN, which tells a client the
// call failed and invites a retry under a new callId: a second call to the
// same person. 202 with the callId says what is true: accepted, not
// confirmed, and the id to retry or look for.
func writeUnconfirmed(w http.ResponseWriter, callID uuid.UUID) {
	writeJSON(w, http.StatusAccepted, api.CreateCallResponse{CallID: callID})
}

// The bounds are the call's, not this layer's: telephony.MergeUserData holds
// the same two numbers, because every other way business data reaches a call —
// an inbound channel variable, a REFER, a tool the bot calls — goes through
// there and never through here.
//
// What differs is the answer. A request can be refused, so this checks first
// and returns 400 with nothing written; a phone call cannot be refused, so the
// merge drops what will not fit and reports it. Same limits, and the caller
// that has a client to answer to is the one that answers.
const (
	userDataMaxKeys       = telephony.UserDataMaxKeys
	userDataMaxValueBytes = telephony.UserDataMaxValueBytes
)

// checkUserData refuses what will not fit. Refusing is the point: truncating
// business data leaves a screen showing half a customer's details and no sign
// that the other half was ever sent.
//
// Bytes, not characters: the limit is about what is stored and shipped, and a
// Chinese value is three bytes a character where an English one is one.
//
// It counts the keys in the request, which is the resulting call's key count
// only because both endpoints here place a new call. A write against a call
// that already carries data would have to check the total instead, or it would
// answer 201 to a patch the merge then silently trimmed.
func checkUserData(data map[string]string) error {
	if len(data) > userDataMaxKeys {
		return fmt.Errorf("userData has %d keys, at most %d are accepted",
			len(data), userDataMaxKeys)
	}
	for k, v := range data {
		if len(v) > userDataMaxValueBytes {
			return fmt.Errorf("userData[%q] is %d bytes, at most %d are accepted",
				k, len(v), userDataMaxValueBytes)
		}
	}
	return nil
}

func writeOutboundError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, outbound.ErrNumberOnDNC):
		writeError(w, http.StatusUnprocessableEntity, CodeNumberOnDNC,
			"that number is on the do-not-call list", nil)
	case errors.Is(err, outbound.ErrDIDChannelsExhausted):
		writeError(w, http.StatusConflict, CodeDIDChannelsExhausted,
			"the number is at its outbound line limit; retry when a call on it ends", nil)
	case errors.Is(err, outbound.ErrBadNumber):
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "not a dialable number", nil)
	case errors.Is(err, outbound.ErrNoDefaultOutbound):
		// Its own answer, because the operator can act on it: mark a number as
		// the one calls go out from.
		writeError(w, http.StatusConflict, CodeConflict,
			"no number is marked as the default outbound one", nil)
	case errors.Is(err, outbound.ErrNoOutboundEndpoint):
		// The deployment cannot dial: nothing was placed and nothing is
		// wrong with the request. Its own code, so an operator is sent to
		// the setting rather than to the database STORAGE_DOWN would name.
		writeError(w, http.StatusConflict, CodeOutboundNotConfigured,
			"this deployment has no outbound endpoint configured (AICC_OUTBOUND_ENDPOINT); see deploy/carrier.md", nil)
	case errors.Is(err, outbound.ErrNotReady):
		// Starting up: the calls that outlived a restart are still being
		// accounted for, and dialling before that could double-dial one.
		// Retryable, and the 503 is declared for these operations.
		writeError(w, http.StatusServiceUnavailable, CodeSwitchDown,
			"the switch is still being reconciled; retry shortly", nil)
	case errors.Is(err, outbound.ErrUnknownDID):
		// An id, an unknown number, a number with a + or spaces, or none:
		// the message says what the field is, since the field's name alone
		// let a client send the DID's id (#811).
		writeError(w, http.StatusBadRequest, CodeValidationFailed, didNamesNoDID, nil)
	case errors.Is(err, outbound.ErrDIDDisabled):
		writeError(w, http.StatusBadRequest, CodeValidationFailed,
			"the DID with that number is disabled; set isEnabled on it first", nil)
	case errors.Is(err, outbound.ErrDIDNotOutbound):
		writeError(w, http.StatusUnprocessableEntity, CodeDIDNotOutbound,
			"the DID does not allow outbound calls; set allowOutbound on it first", nil)
	case errors.Is(err, outbound.ErrFlowless):
		writeError(w, http.StatusConflict, CodeConflict, "the DID has no published flow", nil)
	case errors.Is(err, outbound.ErrBadLanguage):
		// The request's own language was checked on arrival, so this is the
		// number's: something the operator fixes on the number, like a
		// missing flow.
		writeError(w, http.StatusConflict, CodeConflict,
			"the DID's language is not a language tag a call can carry; correct it on the number", nil)
	case errors.Is(err, esl.ErrDown):
		// The link to the switch is not up and the originate was not sent: the
		// same answer every call operation gives for it. An originate written
		// before the link closed is unconfirmed instead (esl.ErrTimeout).
		writeError(w, http.StatusServiceUnavailable, CodeSwitchDown, "the switch is unreachable", nil)
	default:
		// Logged, because the answer cannot say which of the many ways it
		// went wrong, and nothing else records a placement that sent nothing.
		slog.ErrorContext(r.Context(), "call placement failed", "error", err)
		writeError(w, http.StatusBadGateway, CodeSwitchDown, "the switch did not take the call", nil)
	}
}
