// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"encoding/json"
	"fmt"
	"strings"
)

// CallcenterAgents reports the agent names the switch holds right now.
//
// Names only. The switch's agent row carries a contact, a status and counters
// that are always the database's or the presence mirror's answer; the reconnect
// pass reads this list against the agents table, and a name the database does
// not hold is the whole of what it does with a row.
//
// mod_callcenter keeps agents in its own database, so this outlives a restart
// of the switch — which is exactly why a delete that never reached the switch
// cannot be waited out.
func (a *Adapter) CallcenterAgents() ([]string, error) {
	out, err := a.cmd.API("callcenter_config agent list")
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	return parseCallcenterAgents(out), nil
}

// parseCallcenterAgents reads mod_callcenter's listing. What it looks like
// depends on the side of a FreeSWITCH change: newer builds answer `SELECT *`
// as a JSON array of row objects, older ones print a pipe-separated table
// under a "name|..." header with a trailing +OK — the shape parseTiers reads
// for tiers. Both carry the name first, and both are parsed here, because a
// deployment is upgraded long after its switch is. A row with no name is
// skipped rather than guessed at.
func parseCallcenterAgents(out string) []string {
	out = strings.TrimSpace(out)
	if strings.HasPrefix(out, "[") {
		return parseCallcenterAgentRows(out)
	}
	var agents []string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "+OK") || strings.HasPrefix(line, "name|") {
			continue
		}
		name, _, ok := strings.Cut(line, "|")
		if !ok || name == "" {
			continue
		}
		agents = append(agents, name)
	}
	return agents
}

// parseCallcenterAgentRows reads the JSON shape, where every row is whatever
// the agents table SELECT returned; only "name" is of interest.
func parseCallcenterAgentRows(out string) []string {
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil
	}
	var agents []string
	for _, row := range rows {
		name, _ := row["name"].(string)
		if name == "" {
			continue
		}
		agents = append(agents, name)
	}
	return agents
}
