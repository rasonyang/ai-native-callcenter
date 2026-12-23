// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"strings"
	"testing"
)

const callcenterConfCommand = "xml_locate configuration configuration name callcenter.conf"

// The captured reply is switch 1's of the two-instance end-to-end overlay, with
// the database password and address replaced.
func TestTheSwitchInstanceIDIsReadFromTheCapturedReply(t *testing.T) {
	t.Parallel()
	a, c := capturedSwitch(t)
	got, err := a.SwitchInstanceID()
	if err != nil || got != "sw1" {
		t.Fatalf("id = %q, %v; want sw1", got, err)
	}
	if len(c.sent) != 1 || c.sent[0] != callcenterConfCommand {
		t.Fatalf("sent = %q", c.sent)
	}
}

func TestAnEmptyCCInstanceIDIsSingleBox(t *testing.T) {
	t.Parallel()
	conf := strings.Replace(switchReply(t, callcenterConfCommand),
		`name="cc-instance-id" value="sw1"`, `name="cc-instance-id" value=""`, 1)
	got, err := ParseSwitchInstanceID(conf)
	if err != nil || got != DefaultSwitchInstanceID {
		t.Fatalf("id = %q, %v; want %s", got, err, DefaultSwitchInstanceID)
	}
}

func TestAnotherConfigurationIsNotReadForTheInstanceID(t *testing.T) {
	t.Parallel()
	conf := strings.Replace(switchReply(t, callcenterConfCommand),
		`name="callcenter.conf"`, `name="switch.conf"`, 1)
	if got, err := ParseSwitchInstanceID(conf); err == nil {
		t.Fatalf("id = %q, want an error", got)
	}
}
