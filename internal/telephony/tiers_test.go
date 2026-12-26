// SPDX-License-Identifier: Apache-2.0

package telephony

import "testing"

// A queue is called what it is called (C1).
func TestAQueueNameCarriesNoDomain(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "aicc.demo")
	if got := a.QueueName("support-en"); got != "support-en" {
		t.Fatalf("QueueName = %q, want the name itself", got)
	}
	if got := a.bareQueueName("support-en"); got != "support-en" {
		t.Errorf("bareQueueName(bare) = %q", got)
	}
	for _, legacy := range []string{"support-en@aicc.demo", "support-en@192.168.31.176"} {
		if got := a.bareQueueName(legacy); got != "support-en" {
			t.Errorf("bareQueueName(%q) = %q, want support-en — a tier converge cannot name is a tier it cannot remove", legacy, got)
		}
	}
}

func TestParseCallcenterAgentsReadsNamesFromTheListing(t *testing.T) {
	t.Parallel()
	out := "name|instance_id|uuid|type|contact|status|state|max_no_answer\n" +
		"agent-wei|single_box||callback|{leg_timeout=30}user/1008@aicc.test|Available|Waiting|2\n" +
		"agent-wei2|single_box||callback||Logged Out|Waiting|2\n" +
		"malformed row without a delimiter\n" +
		"+OK\n"
	got := parseCallcenterAgents(out)
	want := []string{"agent-wei", "agent-wei2"}
	if len(got) != len(want) {
		t.Fatalf("parseCallcenterAgents() = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("name %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseTiersSkipsTheHeaderAndTheStatusLine(t *testing.T) {
	t.Parallel()
	out := "queue|agent|state|level|position\n" +
		"support-en@aicc.demo|agent-wei|Ready|1|2\n" +
		"malformed|row\n" +
		"+OK\n"
	tiers := parseTiers(out)
	if len(tiers) != 1 {
		t.Fatalf("parsed %d tiers, want 1: %+v", len(tiers), tiers)
	}
	got := tiers[0]
	if got.Queue != "support-en@aicc.demo" || got.Agent != "agent-wei" ||
		got.Level != 1 || got.Position != 2 {
		t.Errorf("tier = %+v", got)
	}
}
