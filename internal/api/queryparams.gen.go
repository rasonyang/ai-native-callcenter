// SPDX-License-Identifier: Apache-2.0

// Code generated from docs/openapi.json (enum and date-time query parameters) by scripts/gen-queryparams.mjs. DO NOT EDIT.

package api

// QueryEnumsByRoute is every query parameter whose schema is an enum, keyed
// "METHOD /path" then parameter name — the same route key
// OperationSecurityByRoute uses — with its allowed values in contract order.
// The generated binding reads such a parameter as any string; a value not
// listed here is not one the operation takes.
var QueryEnumsByRoute = map[string]map[string][]string{
	"GET /callbacks": {
		"status": {"OPEN", "CLAIMED", "DONE", "DISMISSED"},
	},
	"GET /campaigns": {
		"status": {"DRAFT", "RUNNING", "PAUSED", "COMPLETED", "CANCELLED"},
	},
	"GET /campaigns/{campaignId}/attempts": {
		"botOpening": {"HEARD", "LEFT_DURING", "SPOKEN_OVER", "NO_OPENING"},
		"endedBy":    {"PEER", "PLATFORM"},
		"leadIntent": {"HIGH", "MEDIUM", "LOW", "NONE", "DO_NOT_CALL"},
		"outcome":    {"ANSWERED", "BOT_FAILED", "OVERFLOW", "NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN", "TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED", "INVALID_NUMBER", "DNC_SKIPPED", "MACHINE_ANSWERED"},
	},
	"GET /campaigns/{campaignId}/contacts": {
		"lastOutcome": {"ANSWERED", "BOT_FAILED", "OVERFLOW", "NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN", "TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED", "INVALID_NUMBER", "DNC_SKIPPED", "MACHINE_ANSWERED"},
		"leadIntent":  {"HIGH", "MEDIUM", "LOW", "NONE", "DO_NOT_CALL"},
		"status":      {"ACTIVE", "DONE", "EXHAUSTED", "INVALID_NUMBER", "DNC"},
	},
	"GET /cdrs": {
		"status": {"ANSWERED", "NO_ANSWER", "BUSY", "FAILED"},
	},
	"GET /cdrs/export": {
		"language": {"en", "zh"},
		"status":   {"ANSWERED", "NO_ANSWER", "BUSY", "FAILED"},
	},
	"GET /cdrs/mine": {
		"status": {"ANSWERED", "NO_ANSWER", "BUSY", "FAILED"},
	},
	"GET /cdrs/recordings/export": {
		"language": {"en", "zh"},
		"status":   {"ANSWERED", "NO_ANSWER", "BUSY", "FAILED"},
	},
}

// QueryEnumArraysByRoute is every query parameter whose schema is an array of
// an enum, keyed "METHOD /path" then parameter name — the same route key
// OperationSecurityByRoute uses — with the allowed values of its items in
// contract order. The parameter may be repeated once per value; every value
// not listed here is not one the operation takes.
var QueryEnumArraysByRoute = map[string]map[string][]string{
	"GET /cdrs": {
		"leadIntent": {"HIGH", "MEDIUM", "LOW", "NONE", "DO_NOT_CALL"},
	},
	"GET /cdrs/export": {
		"leadIntent": {"HIGH", "MEDIUM", "LOW", "NONE", "DO_NOT_CALL"},
	},
	"GET /cdrs/recordings/export": {
		"leadIntent": {"HIGH", "MEDIUM", "LOW", "NONE", "DO_NOT_CALL"},
	},
}

// QueryDateTimesByRoute is every query parameter declared `format: date-time`,
// keyed "METHOD /path", names sorted. The generated binding also accepts a
// bare date there and reads it as UTC midnight; the contract does not.
var QueryDateTimesByRoute = map[string][]string{
	"GET /audit-logs":                      {"from", "to"},
	"GET /campaigns/{campaignId}/attempts": {"from", "to"},
	"GET /campaigns/{campaignId}/report":   {"from", "to"},
	"GET /cdrs":                            {"from", "to"},
	"GET /cdrs/export":                     {"from", "to"},
	"GET /cdrs/mine":                       {"from", "to"},
	"GET /cdrs/recordings/export":          {"from", "to"},
	"GET /reports/daily":                   {"from", "to"},
	"GET /reports/me":                      {"from", "to"},
	"GET /reports/overview":                {"from", "to"},
	"GET /reports/queues":                  {"from", "to"},
}
