// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

func TestMultiCampaignScenarioIsDeterministicAndMerged(t *testing.T) {
	base := filepath.Join("..", "..", "deploy", "e2e", "scenario.json")
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.json"), filepath.Join(dir, "second.json")
	if err := WriteMultiCampaignScenario(base, first); err != nil {
		t.Fatal(err)
	}
	if err := WriteMultiCampaignScenario(base, second); err != nil {
		t.Fatal(err)
	}
	a, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("the generated scenario is not deterministic")
	}
	baseScenario, err := calleesim.LoadScenario(base)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := calleesim.LoadScenario(first)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(merged.Numbers), len(baseScenario.Numbers)+MultiCampaignPool; got != want {
		t.Fatalf("merged scenario has %d numbers, want %d (%d base + %d generated)", got, want, len(baseScenario.Numbers), MultiCampaignPool)
	}
	for number, want := range baseScenario.Numbers {
		got, ok := merged.Numbers[number]
		if !ok || string(mustJSON(t, got)) != string(mustJSON(t, want)) {
			t.Errorf("base number %s changed in the merged scenario", number)
		}
	}
	generated := multiCampaignScenario()
	if len(generated.Numbers) != MultiCampaignPool {
		t.Fatalf("generated scenario has %d numbers, want %d", len(generated.Numbers), MultiCampaignPool)
	}
	counts := map[string]int{}
	for number, list := range generated.Numbers {
		if _, ok := merged.Numbers[number]; !ok {
			t.Errorf("generated number %s is missing from the merged scenario", number)
		}
		final := list[0].Final()
		var kind string
		switch {
		case len(list) > 1:
			kind = "ring-then-answer"
		case final == 200 && list[0].ByeAfterMs != nil:
			kind = "held-answer"
		case final == 200:
			kind = "answer"
		case final == 480:
			kind = "ring-out"
		case final == 486:
			kind = "busy"
		case final == 603:
			kind = "reject"
		}
		counts[kind]++
		if final == 480 && list[0].FinalAfterMs < 60000 {
			t.Errorf("%s: ring-out ends at %d ms before the switch's ring timer", number, list[0].FinalAfterMs)
		}
	}
	for _, kind := range []string{"ring-out", "busy", "reject", "answer", "held-answer", "ring-then-answer"} {
		if counts[kind] == 0 {
			t.Errorf("the scenario has no %s behaviour (%v)", kind, counts)
		}
	}
	// Every generated number is a canonical E.164 number in one of the two
	// documented ranges.
	for _, number := range multiCampaignNumbers() {
		if !phonenum.IsCanonical(number) {
			t.Errorf("generated number %q is not canonical", number)
		}
		if !strings.HasPrefix(number, "+120") && !strings.HasPrefix(number, "+121") &&
			!strings.HasPrefix(number, "+122") && !strings.HasPrefix(number, "+123") &&
			!strings.HasPrefix(number, "+861390000") {
			t.Errorf("generated number %q is outside the fictional/reserved ranges", number)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMultiCampaignContactsMixFormsAndDuplicates(t *testing.T) {
	uniqueSets := make([]map[string]bool, 2)
	for index := 0; index < 2; index++ {
		countryCode := "1"
		if index == 1 {
			countryCode = "86"
		}
		rows := multiCampaignContactRows(index)
		if len(rows) != MultiCampaignRows {
			t.Fatalf("campaign %d has %d rows, want %d", index, len(rows), MultiCampaignRows)
		}
		again := multiCampaignContactRows(index)
		if len(again) != len(rows) {
			t.Fatal("contact generation is not deterministic")
		}
		for i := range rows {
			if again[i] != rows[i] {
				t.Fatalf("campaign %d: row %d changed between runs", index, i)
			}
		}
		unique := map[string]bool{}
		national, e164 := 0, 0
		pool := map[string]bool{}
		for _, n := range multiCampaignNumbers() {
			pool[n] = true
		}
		for _, row := range rows {
			if !pool[row.Number] {
				t.Fatalf("campaign %d: %s is not in the pool", index, row.Number)
			}
			canonical, err := phonenum.Canonical(row.Raw, countryCode)
			if err != nil {
				t.Fatalf("campaign %d: canonical(%q): %v", index, row.Raw, err)
			}
			if canonical != row.Number {
				t.Fatalf("campaign %d: %q canonicalises to %s, want %s", index, row.Raw, canonical, row.Number)
			}
			unique[row.Number] = true
			if strings.HasPrefix(row.Raw, "+") {
				e164++
			} else {
				national++
			}
		}
		if len(unique) != MultiCampaignUnique {
			t.Errorf("campaign %d has %d unique numbers, want %d", index, len(unique), MultiCampaignUnique)
		}
		if national == 0 || e164 == 0 {
			t.Errorf("campaign %d forms: %d national, %d E.164; want both", index, national, e164)
		}
		uniqueSets[index] = unique
	}
	shared := 0
	for n := range uniqueSets[0] {
		if uniqueSets[1][n] {
			shared++
		}
	}
	if shared == 0 {
		t.Error("the two campaigns share no number")
	}
}
