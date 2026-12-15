// SPDX-License-Identifier: Apache-2.0

package telephony

import "testing"

// A queue is called what it is called. The domain suffix was ours — the switch
// stores and reports literally what it is told — and in a single-tenant product
// it said nothing except which address this host had at the time. That is the
// part that hurt: when the machine moved from one address to another, every
// tier written under the old name became something converge could neither match
// nor delete, and it outlived the queue it named (C1).
func TestAQueueNameCarriesNoDomain(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "aicc.demo")
	if got := a.QueueName("support-en"); got != "support-en" {
		t.Fatalf("QueueName = %q, want the name itself", got)
	}
	if got := a.bareQueueName("support-en"); got != "support-en" {
		t.Errorf("bareQueueName(bare) = %q", got)
	}
	// Rows written before the suffix was dropped are still out there, under
	// whatever address the host had then. Reading them as the queue they always
	// were is what lets converge reconcile them away; leaving them qualified is
	// what let one survive a change of address in the first place.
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
