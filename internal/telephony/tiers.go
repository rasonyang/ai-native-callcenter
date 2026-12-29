// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
)

// Tier is one agent's membership of one queue, as the switch currently holds
// it. Agents and tiers are both runtime state in mod_callcenter, so this is
// what the switch believes rather than what anyone configured.
type Tier struct {
	Queue    string
	Agent    string
	Level    int
	Position int
}

// callcenterTierRows asks the switch which agents staff which queues right now.
//
// Needed because staffing is reconciled rather than merely applied: a tier the
// switch still holds for a queue this system no longer staffs has to be
// removed, and there is no way to learn of it without asking.
func (a *Adapter) callcenterTierRows() ([]Tier, error) {
	out, err := a.cmd.API("callcenter_config tier list")
	if err != nil {
		return nil, fmt.Errorf("list tiers: %w", err)
	}
	return parseTiers(out), nil
}

// CallcenterTiers reports what the switch believes, as agent to the queues
// they staff, using the exact names held by the switch. Legacy qualified names
// must stay distinct so reconciliation can add a missing current tier and
// remove the old one by its actual name.
//
// Names only, for a caller that removes tiers. CallcenterTierNumbers has the
// level and position as well.
func (a *Adapter) CallcenterTiers() (map[string][]string, error) {
	tiers, err := a.callcenterTierRows()
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, t := range tiers {
		out[t.Agent] = append(out[t.Agent], t.Queue)
	}
	return out, nil
}

// CallcenterTierNumbers reports the level and position the switch holds for
// each tier, by agent and then by queue, under the exact names CallcenterTiers
// uses.
//
// They are read to see that they differ from the database's, which are always
// the answer. Nothing may take the switch's numbers over (#1102).
func (a *Adapter) CallcenterTierNumbers() (map[string]map[string]catalog.TierNumbers, error) {
	tiers, err := a.callcenterTierRows()
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]catalog.TierNumbers{}
	for _, t := range tiers {
		if out[t.Agent] == nil {
			out[t.Agent] = map[string]catalog.TierNumbers{}
		}
		out[t.Agent][t.Queue] = catalog.TierNumbers{Level: t.Level, Position: t.Position}
	}
	return out, nil
}

// parseTiers reads mod_callcenter's pipe-separated listing. The header line and
// the trailing +OK are not tiers, and anything that does not carry five fields
// with numeric level and position is skipped rather than guessed at.
func parseTiers(out string) []Tier {
	var tiers []Tier
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "+OK") || strings.HasPrefix(line, "queue|") {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 5 {
			continue
		}
		level, err := strconv.Atoi(parts[3])
		if err != nil {
			continue
		}
		position, err := strconv.Atoi(parts[4])
		if err != nil {
			continue
		}
		tiers = append(tiers, Tier{
			Queue: parts[0], Agent: parts[1], Level: level, Position: position,
		})
	}
	return tiers
}
