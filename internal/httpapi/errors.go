// SPDX-License-Identifier: Apache-2.0

// Package httpapi exposes the REST and SSE surface and serves the SPA.
package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrorCode is the machine-readable, translatable failure identifier.
// The frontend renders errors.<CODE>; the backend never localizes.
type ErrorCode string

// Error codes shared by the API surface.
const (
	CodeInvalidCredentials ErrorCode = "INVALID_CREDENTIALS"
	CodeSessionExpired     ErrorCode = "SESSION_EXPIRED"
	CodeForbidden          ErrorCode = "FORBIDDEN"
	// CodeAgentRequired is not a denial. The operation works through an
	// agent identity — a presence change, a leg of a call, an agent's own
	// history — and the credential has none: an administrator who takes no
	// calls, or a key that named no agent. Distinct from FORBIDDEN, which
	// would send the caller looking for a permission to add.
	CodeAgentRequired ErrorCode = "AGENT_REQUIRED"
	// CodeAgentImpersonationNotAllowed refuses X-AICC-Agent-ID on a browser
	// session. An account is bound to at most one agent identity, so the
	// header could only ever mean "act as somebody else".
	CodeAgentImpersonationNotAllowed ErrorCode = "AGENT_IMPERSONATION_NOT_ALLOWED"
	// CodeInsufficientScope names what is missing. FORBIDDEN says only that
	// the answer is no, which leaves a caller unable to tell a capability
	// they were never granted from a rule about this particular row.
	CodeInsufficientScope ErrorCode = "INSUFFICIENT_SCOPE"
	CodeValidationFailed  ErrorCode = "VALIDATION_FAILED"
	// CodeTerminalAnnounceRequired refuses a flow this deployment's speech
	// provider could not speak the ending of. It is not VALIDATION_FAILED
	// because nothing is wrong with the document — the same flow publishes on
	// an installation whose provider can be prompted to speak — and an author
	// told to check their spec would be hunting a typo that is not there.
	// params.nodes lists the phases at fault.
	CodeTerminalAnnounceRequired ErrorCode = "TERMINAL_ANNOUNCE_REQUIRED"
	// CodeUserDataTooLarge refuses business data rather than truncating it:
	// a screen showing half a customer's details is worse than one saying the
	// request was refused.
	CodeUserDataTooLarge ErrorCode = "USER_DATA_TOO_LARGE"
	// CodeNumberOnDNC refuses a call to a number on the do-not-call list.
	// Nothing was placed and nothing was recorded.
	CodeNumberOnDNC ErrorCode = "NUMBER_ON_DNC"
	// CodeDIDChannelsExhausted refuses a call from a DID that is at its
	// outbound line limit. Nothing was placed and nothing was recorded.
	CodeDIDChannelsExhausted ErrorCode = "DID_CHANNELS_EXHAUSTED"
	// CodeDIDNotOutbound refuses an AI_OUTBOUND call naming a DID whose
	// allowOutbound is false. Nothing was placed and nothing was recorded.
	CodeDIDNotOutbound ErrorCode = "DID_NOT_OUTBOUND"
	// CodeOutboundNotConfigured refuses to place, or to start a campaign
	// whose every attempt would place, an AI outbound call on a deployment
	// with no AICC_OUTBOUND_ENDPOINT. The deployment cannot dial out at all,
	// so this is neither a bad request nor a database fault: the code says
	// which setting is missing.
	CodeOutboundNotConfigured ErrorCode = "OUTBOUND_NOT_CONFIGURED"
	CodeNotFound              ErrorCode = "NOT_FOUND"

	// The campaign codes.
	//
	// CodeCampaignFlowHasTransfer refuses a flow that can hand the caller to a
	// person: a campaign call has no way to one. 422 when a campaign is being
	// written with such a DID; 409 when publishing a revision or rebinding a
	// DID would put one under a campaign that has not finished.
	CodeCampaignFlowHasTransfer ErrorCode = "CAMPAIGN_FLOW_HAS_TRANSFER"
	// CodeCampaignDIDNotOutbound refuses a DID that does not allow outbound
	// calls: a campaign dials from its DID. 422 when a campaign is being
	// written or started with such a DID; 409 when clearing allowOutbound on a
	// DID would strand a campaign that has not finished.
	CodeCampaignDIDNotOutbound ErrorCode = "CAMPAIGN_DID_NOT_OUTBOUND"
	// CodeCampaignRingTimeoutTooLong refuses a ring timeout that is not below
	// the originator's answer window: an answer after the window would reach
	// a customer who hears silence.
	CodeCampaignRingTimeoutTooLong ErrorCode = "CAMPAIGN_RING_TIMEOUT_TOO_LONG"
	// CodeCampaignWindowOutsideLimit refuses a calling window that is not
	// wholly inside the deployment's outer calling hours.
	CodeCampaignWindowOutsideLimit ErrorCode = "CAMPAIGN_WINDOW_OUTSIDE_LIMIT"
	// CodeCampaignFieldLocked refuses to change, in the campaign's current
	// status, a field that status fixes. params.fields names them.
	CodeCampaignFieldLocked ErrorCode = "CAMPAIGN_FIELD_LOCKED"
	// CodeCampaignInvalidTransition refuses an operation that does not exist
	// in the campaign's current status: starting one that is running,
	// deleting one that has started, importing into one that has finished.
	CodeCampaignInvalidTransition ErrorCode = "CAMPAIGN_INVALID_TRANSITION"
	// CodeTestNumberLimitReached refuses a new number on a full list of test
	// numbers (409). params.limit is the list's size.
	CodeTestNumberLimitReached ErrorCode = "TEST_NUMBER_LIMIT_REACHED"
	// CodeMethodNotAllowed answers the router's own refusal, so that a
	// wrong method lands in the same envelope as everything else. Without
	// it chi replies 405 with an empty body and no content type, and the
	// contract's promise that errors *always* use the envelope is false.
	CodeMethodNotAllowed ErrorCode = "METHOD_NOT_ALLOWED"
	CodeConflict         ErrorCode = "CONFLICT"
	CodeExtensionInUse   ErrorCode = "EXTENSION_IN_USE"
	// CodeExtensionAssignedToAgent refuses to delete an extension somebody
	// works at. Distinct from CodeExtensionInUse, which is a sign-in
	// collision: this one is about the binding, not the session.
	CodeExtensionAssignedToAgent ErrorCode = "EXTENSION_ASSIGNED_TO_AGENT"
	// CodeExtensionPoolExhausted is not a collision: nothing the operator
	// asked for was taken, the deployment has run out of numbers.
	CodeExtensionPoolExhausted ErrorCode = "EXTENSION_POOL_EXHAUSTED"
	// CodeLastAdmin refuses the change that would leave nobody able to
	// administer the product.
	CodeLastAdmin            ErrorCode = "LAST_ADMIN"
	CodeAgentAlreadyLoggedIn ErrorCode = "AGENT_ALREADY_LOGGED_IN"
	CodeAgentNotLoggedIn     ErrorCode = "AGENT_NOT_LOGGED_IN"
	CodeAgentNotInWrapUp     ErrorCode = "AGENT_NOT_IN_WRAP_UP"
	// CodeWrapUpCallMismatch refuses a filing that names another call than the
	// one it would land on.
	CodeWrapUpCallMismatch ErrorCode = "WRAP_UP_CALL_MISMATCH"
	// CodeAgentOnCall refuses an agent's own sign-out while they are on a call.
	CodeAgentOnCall ErrorCode = "AGENT_ON_CALL"
	// CodeDeviceNotRegistered refuses READY because the switch holds no
	// registration for the agent's extension: an agent with no phone
	// cannot be offered a call.
	CodeDeviceNotRegistered ErrorCode = "DEVICE_NOT_REGISTERED"
	// CodeTranscriptionDisabled refuses a request for post-call transcription
	// on a deployment that has it off. Not FORBIDDEN: nothing the caller holds
	// would change the answer; an operator has to enable it.
	CodeTranscriptionDisabled ErrorCode = "TRANSCRIPTION_DISABLED"
	CodeCallNotFound          ErrorCode = "CALL_NOT_FOUND"
	CodeNotCallParty          ErrorCode = "NOT_CALL_PARTY"
	// CodeOperationNotAllowedForCallType refuses a control this kind of
	// call does not offer, rather than a control this caller may not use.
	CodeOperationNotAllowedForCallType ErrorCode = "OPERATION_NOT_ALLOWED_FOR_CALL_TYPE"
	CodeUserSuspended                  ErrorCode = "USER_SUSPENDED"
	CodeSwitchDown                     ErrorCode = "SWITCH_DOWN"
	CodeStorageDown                    ErrorCode = "STORAGE_DOWN"
	CodeRateLimited                    ErrorCode = "RATE_LIMITED"
	CodeInternal                       ErrorCode = "INTERNAL"

	// CodeTransferInProgress refuses a transfer of a caller whose previous
	// transfer the switch has not confirmed: it may still run it, and two
	// would race (#303). Nothing was sent.
	CodeTransferInProgress ErrorCode = "TRANSFER_IN_PROGRESS"
)

// APIError is the single error envelope of the API.
type APIError struct {
	Code    ErrorCode      `json:"code"`
	Message string         `json:"message"`
	Params  map[string]any `json:"params,omitempty"`
}

type errorEnvelope struct {
	Error APIError `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("write json response", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, code ErrorCode, message string, params map[string]any) {
	writeJSON(w, status, errorEnvelope{Error: APIError{Code: code, Message: message, Params: params}})
}

// isUniqueViolation reports a PostgreSQL unique-constraint failure, which
// means the operator chose an identifier somebody already has.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// violatesConstraint reports a PostgreSQL referential failure raised by one
// named constraint. Named, because the answer differs per constraint: a
// referenced row that must not disappear is a conflict the operator can
// resolve, and saying which one lets the message say what to do about it.
//
// Two SQLSTATEs, because PostgreSQL uses different ones for the same idea:
// an explicit ON DELETE RESTRICT raises 23001 restrict_violation, while
// NO ACTION and the insert side raise 23503 foreign_key_violation. Matching
// only 23503 — which is the one everybody knows — let a live delete fall
// through to "storage down" while every test agreed it would not.
func violatesConstraint(err error, name string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != name {
		return false
	}
	return pgErr.Code == "23001" || pgErr.Code == "23503"
}
