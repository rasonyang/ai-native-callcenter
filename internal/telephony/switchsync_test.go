// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// What the event socket answers for a module that is not loaded, or a
// mod_callcenter that is loaded and not running (development switch, 1.11.5).
const moduleGone = "-ERR callcenter_config Command not found!\n"

func TestASwitchThatIsNotReadyIsATypedError(t *testing.T) {
	t.Parallel()
	calls := map[string]func(*Adapter) error{
		"a write":        func(a *Adapter) error { return a.SetCallcenterAgentStatus("agent-1", "Available") },
		"a tier":         func(a *Adapter) error { return a.AddCallcenterTier("support", "agent-1", 1, 1) },
		"the agent list": func(a *Adapter) error { _, err := a.CallcenterAgents(); return err },
		"the tier list":  func(a *Adapter) error { _, err := a.CallcenterTiers(); return err },
		"the queue list": func(a *Adapter) error { _, err := a.LoadedQueues(); return err },
		"the members":    func(a *Adapter) error { _, err := a.QueueMembers("support"); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name, reply string
				err         error
				want        bool
			}{
				{"not ready", moduleGone, nil, true},
				{"control: refused", "-ERR Unknown Error!\n", nil, false},
				{"control: no link", "", esl.ErrDown, false},
			} {
				a, c := newTestAdapter()
				c.reply, c.err = tc.reply, tc.err
				err := call(a)
				var notReady *NotReadyError
				if got := errors.As(err, &notReady) && notReady.SwitchNotReady(); got != tc.want {
					t.Errorf("%s: %v is not ready = %v, want %v", tc.name, err, got, tc.want)
				}
				if tc.err != nil && !errors.Is(err, tc.err) {
					t.Errorf("%s: error = %v, want it to wrap %v", tc.name, err, tc.err)
				}
			}
		})
	}
}

// reloadEvents are the MODULE_LOAD events of one load of a module, one for each
// interface it registers, in the switch's order.
func reloadEvents(file string, interfaces ...[2]string) (out []*esl.Event) {
	for _, i := range interfaces {
		out = append(out, event(map[string]string{"Event-Name": "MODULE_LOAD",
			"type": i[0], "name": i[1], "key": file, "filename": "/usr/local/freeswitch/mod/" + file + ".so"}))
	}
	return out
}

func TestOneLoadOfTheCallcenterModuleIsOneEvent(t *testing.T) {
	t.Parallel()
	if !slices.Contains(Subscriptions, "MODULE_LOAD") {
		t.Error("the switch is not asked for MODULE_LOAD")
	}
	for name, tc := range map[string]struct {
		events []*esl.Event
		want   int
	}{
		"mod_callcenter": {reloadEvents("mod_callcenter", [2]string{"application", "callcenter_track"},
			[2]string{"application", "callcenter"}, [2]string{"api", "callcenter_break"},
			[2]string{"api", "callcenter_config"}, [2]string{"json_api", "callcenter_config"}), 1},
		"another module": {reloadEvents("mod_db", [2]string{"application", "db"}, [2]string{"api", "db"}), 0},
	} {
		n := 0
		for _, raw := range tc.events {
			if ev, ok := Normalize(raw); ok && ev.Kind == KindCallcenterLoaded {
				n++
			} else if ok {
				t.Errorf("%s: %v became %s", name, raw.Headers(), ev.Kind)
			}
		}
		if n != tc.want {
			t.Errorf("%s: %d events, want %d", name, n, tc.want)
		}
	}
}

// What a pass over the tiers left undone is returned, and only what the switch
// can be brought to: a tier that waits for its agent's sign-in is not.
// acceptedOnly answers +OK to one kind of command and does nothing for it.
func acceptedOnly(f *fakeCallcenter, command string) func(string) (string, error) {
	answer := f.replyFor
	return func(cmd string) (string, error) {
		if strings.Contains(cmd, command) {
			return "+OK\n", nil
		}
		return answer(cmd)
	}
}

func TestATierPassReturnsTheAgentsItLeftOutOfStep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeCallcenter)
		want   string // in the agent's error; empty for none
	}{
		{"refused", func(f *fakeCallcenter) { f.setReply = "-ERR Unknown Error!\n" }, "Unknown Error!"},
		{"accepted and not made", func(f *fakeCallcenter) { f.setReply = "+OK\n" }, "still differs"},
		{"an add accepted and not made", func(f *fakeCallcenter) {
			f.rows = nil
			f.replyFor = acceptedOnly(f, "tier add")
		}, "still missing"},
		{"a removal accepted and not made", func(f *fakeCallcenter) {
			f.rows = []Tier{benAt(3, 5), {Queue: "sales", Agent: "agent-ben", Level: 1, Position: 1}}
			f.replyFor = acceptedOnly(f, "tier del")
		}, "still there"},
		{"not readable afterwards", func(f *fakeCallcenter) {
			lists, answer := 0, f.replyFor
			f.replyFor = func(cmd string) (string, error) {
				if strings.HasSuffix(cmd, "tier list") {
					if lists++; lists == 2 {
						return "", errors.New("no reply")
					}
				}
				return answer(cmd)
			}
		}, "no reply"},
		{"control: corrected", func(*fakeCallcenter) {}, ""},
		// The tier they are to have waits for their sign-in, whatever else changed.
		{"signed out, with a stale tier", func(f *fakeCallcenter) {
			f.rows, f.isAgentUnknown = []Tier{{Queue: "sales", Agent: "agent-ben", Level: 1, Position: 1}}, true
		}, ""},
		{"control: signed out", func(f *fakeCallcenter) { f.rows, f.isAgentUnknown = nil, true }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sw := newFakeCallcenter(benAt(1, 1))
			tc.change(sw)
			store := &tierStaffingStore{queue: catalog.Queue{ID: uuid.New(), Name: "support-zh", IsEnabled: true},
				members: []catalog.QueueAgent{{AgentID: uuid.New(), Level: 3, Position: 5}}}
			svc := catalog.NewService(store, NewAdapter(sw, "aicc.demo"), tierStaffingNames{})
			failed, err := svc.SyncTiers(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			got, isFailed := failed["agent-ben"]
			if isFailed != (tc.want != "") || isFailed && !strings.Contains(got.Error(), tc.want) {
				t.Errorf("failed = %v, want agent-ben with %q", failed, tc.want)
			}
		})
	}
}

// The module goes away in the middle of a pass over the tiers: it is given up
// at once, whichever command meets it.
//
// Not parallel: it reads the default logger.
func TestATierPassIsGivenUpWhenTheSwitchIsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rows  []Tier
		until string // the command that is refused, and every one after it
	}{
		{"the list", nil, "tier list"},
		{"an add", nil, "tier add"},
		{"a correction", []Tier{benAt(1, 1)}, "tier set"},
		{"a removal", []Tier{benAt(3, 5), {Queue: "sales", Agent: "agent-ben", Level: 1, Position: 1}}, "tier del"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sw := newFakeCallcenter(tc.rows...)
			answer, refused := sw.replyFor, 0
			sw.replyFor = func(cmd string) (string, error) {
				if refused > 0 || strings.Contains(cmd, tc.until) {
					refused++
					return moduleGone, nil
				}
				return answer(cmd)
			}
			store := &tierStaffingStore{queue: catalog.Queue{ID: uuid.New(), Name: "support-zh", IsEnabled: true},
				members: []catalog.QueueAgent{{AgentID: uuid.New(), Level: 3, Position: 5}}}
			svc := catalog.NewService(store, NewAdapter(sw, "aicc.demo"), tierStaffingNames{})
			logs := captureLogs(t)
			_, err := svc.SyncTiers(context.Background(), nil)
			var notReady *NotReadyError
			if !errors.As(err, &notReady) || refused != 1 {
				t.Errorf("SyncTiers() error = %v after %d refusals, want not ready after 1", err, refused)
			}
			if logs.String() != "" {
				t.Errorf("logged %s, want it left to the caller", logs)
			}
		})
	}
}
