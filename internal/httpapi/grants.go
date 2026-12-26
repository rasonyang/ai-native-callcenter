// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"slices"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
)

// grantedScopes turns a signed-in account's role into the scopes it holds.
//
// This map is a convenience for page login and nothing more. The model is the
// scope: a key's grant is written down when it is issued and owes nothing to
// this table, and no code below the authentication middleware asks what role
// anybody has.
//
// The rows are derived: `python3 docs/auth/scopemap.py` prints them, and
// enumerates every widening and narrowing against what each role could reach
// on 2026-08-31. The widenings are all config:read, ruled deliberately.
// Narrowings of reach: none. One narrowing of range, ruled 2026-12-19 (#979):
// a supervisor holds the :queue ranges of calls:read and history:read in
// place of the :all ones.
func grantedScopes(role auth.Role) []string {
	switch role {
	case auth.RoleAdmin:
		return slices.Clone(api.AllScopes)
	case auth.RoleSupervisor:
		return slices.Clone(supervisorScopes)
	case auth.RoleAgent:
		return slices.Clone(agentScopes)
	default:
		return nil
	}
}

// An agent takes calls: their own presence, their own calls, the customer
// record book they read from while talking, and their own history.
var agentScopes = sorted([]string{
	api.ScopeAgentAct,
	api.ScopeAgentRead,
	api.ScopeCallsControl,
	api.ScopeCallsCreate,
	api.ScopeCallsReadOwn,
	api.ScopeContactsRead,
	api.ScopeContactsWrite,
	api.ScopeHistoryReadOwn,
})

// A supervisor does everything an agent does, plus what is listed here. The
// live calls and history are those of the queues they staff (supervision.go).
var supervisorScopes = sorted(append([]string{
	api.ScopeAgentManage,
	api.ScopeCallsCreateAI,
	api.ScopeCallsMonitor,
	api.ScopeCallsReadQueue,
	api.ScopeCampaignsRead,
	api.ScopeCampaignsWrite,
	api.ScopeConfigRead,
	api.ScopeDncRead,
	api.ScopeDncWrite,
	api.ScopeHistoryReadQueue,
	api.ScopeQualityReview,
	api.ScopeReportsRead,
	api.ScopeTestnumbersRead,
	api.ScopeTestnumbersWrite,
}, agentScopes...))

func sorted(s []string) []string {
	slices.Sort(s)
	return slices.Compact(s)
}
