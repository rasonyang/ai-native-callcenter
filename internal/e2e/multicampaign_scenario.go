// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
)

// The two-instance campaign cases of #982 use one generated scenario of 5,000
// numbers: 2,500 in the North American fictional 555-0100…0199 block (25 area
// codes) and 2,500 in the Chinese synthetic +86 139 0000 1000…3499 block. No
// number belongs to a real subscriber. The generator is deterministic: one
// fixed seed decides every behaviour and every contact list.
const (
	MultiCampaignSeed   uint64 = 982
	MultiCampaignUS     int    = 2500
	MultiCampaignCN     int    = 2500
	MultiCampaignPool   int    = MultiCampaignUS + MultiCampaignCN
	MultiCampaignRows   int    = 2500
	MultiCampaignUnique int    = 2400
)

// 25 NANP area codes for the fictional 555-01xx blocks; 202 is the plain e2e
// scenario's, so it is left out here to keep the generated and base scenarios
// disjoint.
var multiCampaignUSAreaCodes = []int{
	201, 203, 204, 205, 206, 207, 208, 209, 210, 212, 213, 214, 215, 216, 217,
	218, 219, 220, 224, 225, 226, 228, 229, 231, 234,
}

// multiCampaignNumbers is the fixed pool, in order: 25 US area codes of 100
// fictional numbers, then the 2,500 Chinese synthetic numbers.
func multiCampaignNumbers() []string {
	out := make([]string, 0, MultiCampaignPool)
	for _, area := range multiCampaignUSAreaCodes {
		for n := 0; n < 100; n++ {
			out = append(out, fmt.Sprintf("+1%d555%04d", area, 100+n))
		}
	}
	for i := 0; i < MultiCampaignCN; i++ {
		out = append(out, fmt.Sprintf("+861390000%04d", 1000+i))
	}
	return out
}

// The dedicated slices of the pool. The rest of the pool is split between
// ring-out, busy, 603 and answered behaviours by the seeded generator.
const (
	multiHold20End      = 40 // answered, callee hangs up after 20 s
	multiRingThenAnsEnd = 70 // ring out, then answered for 3 s
	multiRingOutEnd     = 90 // ring out only
)

func multiRingOutBehaviour() calleesim.Behaviour {
	return calleesim.Behaviour{
		Provisionals: []calleesim.Provisional{{Status: 180, AtMs: 100}},
		FinalStatus:  480, FinalAfterMs: 60000,
	}
}

func multiAnsweredBehaviour(byeAfterMs *int) calleesim.Behaviour {
	return calleesim.Behaviour{
		Provisionals: []calleesim.Provisional{{Status: 180, AtMs: 100}},
		FinalStatus:  200, FinalAfterMs: 300, ByeAfterMs: byeAfterMs,
	}
}

// multiCampaignScenario is the one generator: the 5,000-number scenario with a
// fixed seed. Its behaviours cover ring-outs, busy, rejected (603) and
// answered callees, with dedicated numbers whose calls stay up long enough
// for the move and crash cases.
func multiCampaignScenario() calleesim.Scenario {
	numbers := multiCampaignNumbers()
	bye20 := 20000
	bye3 := 3000
	rng := rand.New(rand.NewPCG(MultiCampaignSeed, 0x982))
	out := calleesim.Scenario{Numbers: make(map[string][]calleesim.Behaviour, len(numbers))}
	for i, number := range numbers {
		switch {
		case i < multiHold20End:
			out.Numbers[number] = []calleesim.Behaviour{multiAnsweredBehaviour(&bye20)}
		case i < multiRingThenAnsEnd:
			out.Numbers[number] = []calleesim.Behaviour{multiRingOutBehaviour(), multiAnsweredBehaviour(&bye3)}
		case i < multiRingOutEnd:
			out.Numbers[number] = []calleesim.Behaviour{multiRingOutBehaviour()}
		default:
			var b calleesim.Behaviour
			switch rng.IntN(4) {
			case 0:
				b = multiRingOutBehaviour()
			case 1:
				b = calleesim.Behaviour{
					Provisionals: []calleesim.Provisional{{Status: 180, AtMs: 100}},
					FinalStatus:  486, FinalAfterMs: 300,
				}
			case 2:
				b = calleesim.Behaviour{
					Provisionals: []calleesim.Provisional{{Status: 180, AtMs: 100}},
					FinalStatus:  603, FinalAfterMs: 300,
				}
			default:
				b = multiAnsweredBehaviour(nil)
			}
			out.Numbers[number] = []calleesim.Behaviour{b}
		}
	}
	return out
}

// multiCampaignDedicated returns the pool slices the non-bulk cases use, in
// the scenario's order: numbers answered and held for 20 s, numbers that ring
// out and answer on their retry, and numbers that only ring out.
func multiCampaignDedicated() (hold20, ringThenAnswer, ringOut []string) {
	numbers := multiCampaignNumbers()
	return numbers[:multiHold20End], numbers[multiHold20End:multiRingThenAnsEnd], numbers[multiRingThenAnsEnd:multiRingOutEnd]
}

// MultiContactRow is one generated contact before it is sent to the import
// API: Number is canonical E.164, Raw is the mixed national/formatted/E.164
// string the API reads with the campaign's country code.
type MultiContactRow struct {
	Number string
	Raw    string
}

// multiCampaignFormats mixes the E.164 and national forms for a number whose
// country code matches the campaign's; a foreign number stays E.164 because
// only the campaign's own country code can complete it.
func multiCampaignFormats(rng *rand.Rand, number, countryCode string) string {
	if strings.HasPrefix(number, "+1") && countryCode == "1" {
		d := strings.TrimPrefix(number, "+1")
		switch rng.IntN(4) {
		case 0:
			return number
		case 1:
			return d
		case 2:
			return fmt.Sprintf("(%s) %s-%s", d[:3], d[3:6], d[6:])
		default:
			return fmt.Sprintf("%s-%s-%s", d[:3], d[3:6], d[6:])
		}
	}
	if strings.HasPrefix(number, "+86") && countryCode == "86" {
		d := strings.TrimPrefix(number, "+86")
		switch rng.IntN(4) {
		case 0:
			return number
		case 1:
			return d
		case 2:
			return fmt.Sprintf("%s %s %s", d[:3], d[3:7], d[7:])
		default:
			return fmt.Sprintf("%s-%s-%s", d[:3], d[3:7], d[7:])
		}
	}
	return number
}

// multiCampaignContactRows builds one campaign's 2,500 import rows from the
// 5,000-number pool: 2,400 unique numbers and 100 duplicates, mixed national
// and E.164 forms, in a fixed-seed shuffled order. Campaign 0 is the US-code
// campaign and campaign 1 the Chinese-code campaign, so both lists mix the
// two ranges and share numbers across the two lists.
func multiCampaignContactRows(index int) []MultiContactRow {
	countryCode := "1"
	if index == 1 {
		countryCode = "86"
	}
	pool := multiCampaignNumbers()
	rng := rand.New(rand.NewPCG(MultiCampaignSeed+uint64(index)*1000, 0x982))
	perm := rng.Perm(len(pool))
	rows := make([]MultiContactRow, 0, MultiCampaignRows)
	unique := make([]string, 0, MultiCampaignUnique)
	for i := 0; i < MultiCampaignUnique; i++ {
		number := pool[perm[i]]
		unique = append(unique, number)
		rows = append(rows, MultiContactRow{Number: number, Raw: multiCampaignFormats(rng, number, countryCode)})
	}
	for i := 0; i < MultiCampaignRows-MultiCampaignUnique; i++ {
		number := unique[rng.IntN(len(unique))]
		rows = append(rows, MultiContactRow{Number: number, Raw: multiCampaignFormats(rng, number, countryCode)})
	}
	rng.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	return rows
}

// WriteMultiCampaignScenario writes the generated scenario merged with the
// hand-written plain one (the base wins on any overlap, which the ranges are
// chosen to avoid), so the smoke numbers still answer.
func WriteMultiCampaignScenario(basePath, outPath string) error {
	base, err := calleesim.LoadScenario(basePath)
	if err != nil {
		return fmt.Errorf("base scenario: %w", err)
	}
	generated := multiCampaignScenario()
	for number := range generated.Numbers {
		if _, exists := base.Numbers[number]; exists {
			return fmt.Errorf("generated scenario collides with the base scenario on %s", number)
		}
	}
	merged := calleesim.Scenario{Numbers: make(map[string][]calleesim.Behaviour, len(base.Numbers)+len(generated.Numbers))}
	for number, behaviours := range base.Numbers {
		merged.Numbers[number] = behaviours
	}
	for number, behaviours := range generated.Numbers {
		merged.Numbers[number] = behaviours
	}
	if err := merged.Validate(); err != nil {
		return fmt.Errorf("merged scenario: %w", err)
	}
	data, err := json.MarshalIndent(merged, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(outPath, append(data, '\n'), 0o644)
}
