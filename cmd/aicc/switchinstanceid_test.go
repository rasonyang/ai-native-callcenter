// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// ccSwitch answers every command with one reply, and notes what the connect had
// done by the time it was asked.
type ccSwitch struct {
	reply string
	err   error
	asked []string
	// atAsk runs on every command, for what has to be true at that moment.
	atAsk func()
}

func (s *ccSwitch) API(cmd string) (string, error) {
	s.asked = append(s.asked, cmd)
	if s.atAsk != nil {
		s.atAsk()
	}
	return s.reply, s.err
}

func (s *ccSwitch) BgAPI(string) (string, error) { return "", errors.New("not used") }
func (s *ccSwitch) IsUp() bool                   { return true }

// capturedCallcenterConf is the whole callcenter.conf a real switch printed,
// less the agent-originate-timeout line of each queue (#1154), and the line of
// it that names the switch, `sw1`.
func capturedCallcenterConf(t *testing.T) (conf, idLine string) {
	t.Helper()
	b, err := os.ReadFile("../../internal/telephony/testdata/switchstatus/" +
		"xml_locate_configuration_configuration_name_callcenter.conf.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, `name="cc-instance-id" value="sw1"`) {
			return string(b), strings.TrimSpace(line)
		}
	}
	t.Fatal("the captured reply names no cc-instance-id sw1")
	return "", ""
}

func instanceIDFixture(t *testing.T, sw *ccSwitch, instanceID string) (*wiringFixture, *bytes.Buffer) {
	t.Helper()
	f := newWiringFixture(t)
	var logs bytes.Buffer
	f.comp.InstanceID = newSwitchInstanceIDCheck(telephony.NewAdapter(sw, "").SwitchInstanceID,
		instanceID, slog.New(slog.NewJSONHandler(&logs, nil)))
	f.comp.connect()
	return f, &logs
}

func logRecords(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	dec := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for dec.More() {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	return records
}

func assertMismatch(t *testing.T, r map[string]any, want, got string) {
	t.Helper()
	if r["level"] != "ERROR" || r["instanceId"] != want || r["switchInstanceId"] != got {
		t.Errorf("record %v; want an ERROR with instanceId %q and switchInstanceId %q", r, want, got)
	}
	msg, _ := r["msg"].(string)
	for _, setting := range []string{"AICC_INSTANCE_ID", "FS_CALLCENTER_INSTANCE_ID"} {
		if !strings.Contains(msg, setting) {
			t.Errorf("the message does not name %s: %q", setting, msg)
		}
	}
}

func TestTheSwitchInstanceIDIsComparedAtConnect(t *testing.T) {
	t.Parallel()
	conf, idLine := capturedCallcenterConf(t)
	with := func(line string) string { return strings.Replace(conf, idLine, line, 1) }
	absent := with("")

	const (
		silent = iota
		mismatch
		unreadable
		notAsked
	)
	for _, row := range []struct {
		name       string
		instanceID string
		reply      string
		err        error
		want       int
		switchID   string
	}{
		{name: "the same id", instanceID: "sw1", reply: conf, want: silent},
		{name: "a different id", instanceID: "sw1", reply: with(strings.Replace(idLine, "sw1", "sw2", 1)), want: mismatch, switchID: "sw2"},
		{name: "absent", instanceID: "sw1", reply: absent, want: mismatch, switchID: "single_box"},
		// The value in the comment is the matching one, so that a reader which
		// finds it there says nothing.
		{name: "only inside a comment", instanceID: "sw1", reply: with("<!--" + idLine + "-->"), want: mismatch, switchID: "single_box"},
		{name: "single_box and absent", instanceID: "single_box", reply: absent, want: silent},
		{name: "the command fails", instanceID: "sw1", err: errors.New("timeout"), want: unreadable},
		{name: "an empty reply", instanceID: "sw1", reply: "", want: unreadable},
		{name: "an -ERR reply", instanceID: "sw1", reply: "-ERR no reply\n", want: unreadable},
		{name: "truncated XML", instanceID: "sw1", reply: conf[:len(conf)/2], want: unreadable},
		{name: "unset", instanceID: "", reply: with(strings.Replace(idLine, "sw1", "sw2", 1)), want: notAsked},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			sw := &ccSwitch{reply: row.reply, err: row.err}
			f, logs := instanceIDFixture(t, sw, row.instanceID)
			f.link.connected(t.Context())

			records := logRecords(t, logs)
			switch row.want {
			case silent, notAsked:
				if len(records) != 0 {
					t.Errorf("logged %v, want nothing", records)
				}
			case mismatch:
				if len(records) != 1 {
					t.Fatalf("logged %v, want one record", records)
				}
				assertMismatch(t, records[0], row.instanceID, row.switchID)
			case unreadable:
				if len(records) != 1 {
					t.Fatalf("logged %v, want one record", records)
				}
				msg, _ := records[0]["msg"].(string)
				if records[0]["level"] != "WARN" || !strings.Contains(msg, "was not checked") {
					t.Errorf("record %v; want a WARN that says the check was not made", records[0])
				}
			}
			asked := 1
			if row.want == notAsked {
				asked = 0
			}
			if len(sw.asked) != asked {
				t.Errorf("sent %q, want %d command(s)", sw.asked, asked)
			}
			if f.agents.synced != 1 || f.catalog.tiersSynced != 1 || f.coordinator.waitingReconciled != 1 {
				t.Errorf("agents synced %d, tiers %d, waiting line %d times; want 1 each",
					f.agents.synced, f.catalog.tiersSynced, f.coordinator.waitingReconciled)
			}
		})
	}
}

func TestTheSwitchInstanceIDIsCheckedBeforeTheWaitingLineIsRebuilt(t *testing.T) {
	t.Parallel()
	conf, _ := capturedCallcenterConf(t)
	sw := &ccSwitch{reply: conf}
	f, _ := instanceIDFixture(t, sw, "sw9")
	var rebuiltWhenAsked []int
	sw.atAsk = func() { rebuiltWhenAsked = append(rebuiltWhenAsked, f.coordinator.waitingReconciled) }

	f.link.connected(t.Context())

	if len(rebuiltWhenAsked) != 1 || rebuiltWhenAsked[0] != 0 || f.coordinator.waitingReconciled != 1 {
		t.Fatalf("waiting line rebuilt %v times when the switch was asked, %d after; want [0] and 1",
			rebuiltWhenAsked, f.coordinator.waitingReconciled)
	}
}

func TestEveryConnectReportsAMismatch(t *testing.T) {
	t.Parallel()
	conf, _ := capturedCallcenterConf(t)
	f, logs := instanceIDFixture(t, &ccSwitch{reply: conf}, "sw9")

	f.link.connected(t.Context())
	f.link.connected(t.Context())

	records := logRecords(t, logs)
	if len(records) != 2 {
		t.Fatalf("logged %v, want one error per connect", records)
	}
	for _, r := range records {
		assertMismatch(t, r, "sw9", "sw1")
	}
}

// mod_callcenter reads agent-originate-timeout in <settings> only; inside a
// <queue> the switch logs "is unfortunately not valid" for every queue at load.
func TestAgentOriginateTimeoutIsNotWrittenInsideAQueue(t *testing.T) {
	t.Parallel()
	conf, _ := capturedCallcenterConf(t)
	script, err := os.ReadFile("../../freeswitch/scripts/aicc_xml.lua")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"captured callcenter.conf": conf, "aicc_xml.lua": string(script)} {
		queues := text[strings.Index(text, "<queues>"):]
		if strings.Contains(queues, "agent-originate-timeout") {
			t.Errorf("%s writes agent-originate-timeout inside the queues", name)
		}
	}
}
