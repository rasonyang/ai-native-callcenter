// SPDX-License-Identifier: Apache-2.0

// Package campaign is the AI outbound campaign model: what a campaign is, the
// rules for what may be said about one, its state machine and the import of
// its contacts (docs/design/10-campaigns.md).
//
// This package knows nothing about HTTP and nothing about SQL. It owns the
// meaning (validation, field locks, which transitions exist, how a contact list
// row becomes a contact) and reaches persistence through Repository, the
// dialer through Controller. The dialer itself is a later slice: until it
// exists the controller is a plain database update (RepoController); when it
// does, the API still asks and the dialer actor decides.
package campaign

import (
	"slices"
	"time"

	"github.com/google/uuid"
)

// Status is where a campaign is in its life. The values are byte-identical in
// JSON and the database.
type Status string

const (
	StatusDraft     Status = "DRAFT"
	StatusRunning   Status = "RUNNING"
	StatusPaused    Status = "PAUSED"
	StatusCompleted Status = "COMPLETED"
	StatusCancelled Status = "CANCELLED"
)

// IsTerminal reports whether nothing can happen to a campaign in this status
// any more: its contacts and leads stay readable and that is all.
func (s Status) IsTerminal() bool { return s == StatusCompleted || s == StatusCancelled }

// IsStopped reports whether a pause or a cancel stopped the campaign's dialing.
// The calls it placed before go on until they end.
func (s Status) IsStopped() bool { return s == StatusPaused || s == StatusCancelled }

// IsValid reports whether s is one of the five statuses.
func (s Status) IsValid() bool {
	switch s {
	case StatusDraft, StatusRunning, StatusPaused, StatusCompleted, StatusCancelled:
		return true
	}
	return false
}

// PauseReason says why a campaign is PAUSED.
type PauseReason string

const (
	PauseManual          PauseReason = "MANUAL"
	PauseTrunkFailure    PauseReason = "TRUNK_FAILURE"
	PauseProviderFailure PauseReason = "PROVIDER_FAILURE"
	// PauseOutboundNotConfigured: the dialer found the deployment with no
	// outbound endpoint (AICC_OUTBOUND_ENDPOINT) while the campaign ran.
	PauseOutboundNotConfigured PauseReason = "OUTBOUND_NOT_CONFIGURED"
	// PauseCarrierRefusedNumbers: a run of attempts the carrier refused as a
	// number that does not exist or is badly formed (#804); see
	// CarrierRefusalBreakerTrips.
	PauseCarrierRefusedNumbers PauseReason = "CARRIER_REFUSED_NUMBERS"
)

// ContactStatus is where a contact is in a campaign.
type ContactStatus string

const (
	ContactActive        ContactStatus = "ACTIVE"
	ContactDone          ContactStatus = "DONE"
	ContactExhausted     ContactStatus = "EXHAUSTED"
	ContactInvalidNumber ContactStatus = "INVALID_NUMBER"
	ContactDoNotCall     ContactStatus = "DNC"
)

// IsValid reports whether s is one of the five contact statuses.
func (s ContactStatus) IsValid() bool {
	switch s {
	case ContactActive, ContactDone, ContactExhausted, ContactInvalidNumber, ContactDoNotCall:
		return true
	}
	return false
}

// Outcome is how an attempt ended (design 10 section 7.2). LINE_REJECTED is
// the line refusing the call before it reached a phone (a CALL_REJECTED whose
// final SIP status is not the callee's 603, such as a carrier's 402): a system
// failure, paid for as TRANSIENT, where REJECTED is the callee declining.
// MACHINE_ANSWERED is an answered call the platform marked as answered by a
// machine (the CDR's userData.botMachineKind): reached, as ANSWERED is, and
// the one answered outcome a campaign may choose to redial.
type Outcome string

const (
	OutcomeAnswered        Outcome = "ANSWERED"
	OutcomeBotFailed       Outcome = "BOT_FAILED"
	OutcomeOverflow        Outcome = "OVERFLOW"
	OutcomeNoAnswer        Outcome = "NO_ANSWER"
	OutcomeBusy            Outcome = "BUSY"
	OutcomeRejected        Outcome = "REJECTED"
	OutcomeUnknown         Outcome = "UNKNOWN"
	OutcomeTransient       Outcome = "TRANSIENT"
	OutcomeLineRejected    Outcome = "LINE_REJECTED"
	OutcomeOriginateFailed Outcome = "ORIGINATE_FAILED"
	OutcomeInvalidNumber   Outcome = "INVALID_NUMBER"
	OutcomeDNCSkipped      Outcome = "DNC_SKIPPED"
	// Last, after the twelve outcomes before it, so that their positions in
	// the contract's enum and the outcome summary do not move.
	OutcomeMachineAnswered Outcome = "MACHINE_ANSWERED"
)

// LeadIntent is what a call concluded about the customer (design 10
// section 11).
type LeadIntent string

const (
	LeadHigh      LeadIntent = "HIGH"
	LeadMedium    LeadIntent = "MEDIUM"
	LeadLow       LeadIntent = "LOW"
	LeadNone      LeadIntent = "NONE"
	LeadDoNotCall LeadIntent = "DO_NOT_CALL"
)

// AllLeadIntents is every intent, in the order of the type's declaration. It
// is the one list IsValid reads.
func AllLeadIntents() []LeadIntent {
	return []LeadIntent{LeadHigh, LeadMedium, LeadLow, LeadNone, LeadDoNotCall}
}

// IsValid reports whether i is one of the five intents.
func (i LeadIntent) IsValid() bool { return slices.Contains(AllLeadIntents(), i) }

// ContactCounts is how many contacts a campaign has in each status.
type ContactCounts struct {
	Total         int `json:"total"`
	Active        int `json:"active"`
	Done          int `json:"done"`
	Exhausted     int `json:"exhausted"`
	InvalidNumber int `json:"invalidNumber"`
	DNC           int `json:"dnc"`
}

// Campaign is one AI outbound campaign.
type Campaign struct {
	ID   uuid.UUID
	Name string
	// DIDID is the outbound DID: it names the flow and the caller id.
	DIDID uuid.UUID
	// DIDNumber is that DID's number, for display. Read-only.
	DIDNumber   string
	Status      Status
	PauseReason PauseReason
	// TimeZone is the IANA name that contacts without their own fall back to.
	TimeZone      string
	CallingWindow CallingWindow
	// DefaultCountryCode completes national numbers on import; empty falls
	// back to the deployment's AICC_DEFAULT_COUNTRY_CODE.
	DefaultCountryCode string
	MaxConcurrent      int
	RingTimeoutSec     int
	RetryPolicy        RetryPolicy
	FollowUpQueueID    *uuid.UUID
	CreatedAt          time.Time
	UpdatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	Contacts           ContactCounts
	// Progress is the dialer's read-only account of a RUNNING campaign; the
	// zero value when it is not running or the dialer has no view.
	Progress Progress
	// FlowFields are the business-data names the DID's flow reads
	// (flow.UserDataNames): the vocabulary an imported column may map to. Read
	// from the published revision on every read, never stored; empty when the
	// number has no published flow.
	FlowFields []string
}

// Contact is one number a campaign dials.
type Contact struct {
	ID         uuid.UUID
	CampaignID uuid.UUID
	// Number is canonical E.164; NumberRaw is what was imported.
	Number    string
	NumberRaw string
	// TimeZone overrides the campaign's when set.
	TimeZone       string
	Slots          map[string]string
	Status         ContactStatus
	Attempts       int
	SystemFailures int
	NextAttemptAt  *time.Time
	// FrequencyHoldEndsAt is when another campaign's call stops holding this
	// ACTIVE contact back (that campaign's latest touch of the number plus the
	// frequency window); nil when nothing holds it, and for a number on the
	// list of test numbers. Filled when contacts are listed, never stored.
	FrequencyHoldEndsAt *time.Time
	LastOutcome         Outcome
	LeadIntent          LeadIntent
	LeadNotes           string
	// LastAttemptID and LastCallID name the latest finished attempt and its
	// call; nil before the first attempt has finished. They follow every
	// attempt, while the lead is kept from the latest call that recorded one,
	// so after a retry that recorded none they name a later call than the
	// lead's (design 10 section 14).
	LastAttemptID *uuid.UUID
	LastCallID    *uuid.UUID
	CreatedAt     time.Time
}

// ListFilter narrows and pages a listing of campaigns.
type ListFilter struct {
	Status Status
	Limit  int
	Offset int
}

// ContactFilter narrows and pages a listing of contacts.
type ContactFilter struct {
	Status     ContactStatus
	LeadIntent LeadIntent
	// LastOutcome keeps the contacts whose latest finished attempt ended so;
	// a contact no attempt has finished for has none and is never kept.
	LastOutcome Outcome
	// IsTestNumber: nil every contact, else only those whose latest finished
	// attempt's IsTestNumber is equal (a contact no attempt has finished for is
	// not a test-number contact).
	IsTestNumber *bool
	// PhoneNumber keeps the contact with this number. The service is given
	// what the client sent and hands the repository its canonical E.164 form
	// (Service.searchNumber), which the repository matches exactly; empty
	// keeps every contact.
	PhoneNumber string
	Limit       int
	Offset      int
}
