// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"encoding/xml"
	"maps"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

type dialplanCondition struct {
	Field      string `xml:"field,attr"`
	Expression string `xml:"expression,attr"`
	Break      string `xml:"break,attr"`
	Actions    []struct {
		Application string `xml:"application,attr"`
		Data        string `xml:"data,attr"`
	} `xml:"action"`
}

// shippedRule reads one extension of the dialplan the switch image ships.
func shippedRule(t *testing.T, name string) []dialplanCondition {
	t.Helper()
	b, err := os.ReadFile("../../freeswitch/conf/dialplan/aicc.xml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Extensions []struct {
			Name       string              `xml:"name,attr"`
			Conditions []dialplanCondition `xml:"condition"`
		} `xml:"context>extension"`
	}
	if err := xml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for _, e := range doc.Extensions {
		if e.Name == name {
			return e.Conditions
		}
	}
	t.Fatalf("the dialplan has no extension %s", name)
	return nil
}

var dialplanExpansion = regexp.MustCompile(`\$\{([^}]*)\}`)

// runRule runs a rule on a channel as mod_dialplan_xml does: every condition is
// evaluated first, on the variables the channel came with, and the actions of
// those that matched run after that, in order. It changes vars as the actions
// do and returns the variables the leg raised by bridge inherits.
//
// Only what this dialplan uses is modelled; other applications do nothing.
func runRule(t *testing.T, rule []dialplanCondition, channelID, destination string, vars map[string]string) map[string]string {
	t.Helper()
	expand := func(s string) string {
		return dialplanExpansion.ReplaceAllStringFunc(s, func(m string) string {
			switch name := m[2 : len(m)-1]; name {
			case "create_uuid()":
				return uuid.NewString()
			case "uuid":
				return channelID
			default:
				return vars[name]
			}
		})
	}

	type action struct{ application, data string }
	var actions []action
hunt:
	for _, cond := range rule {
		field := destination
		if cond.Field != "destination_number" {
			if !strings.HasPrefix(cond.Field, "${") {
				t.Fatalf("condition field %q is not modelled", cond.Field)
			}
			field = expand(cond.Field)
		}
		groups := regexp.MustCompile(cond.Expression).FindStringSubmatch(field)
		if groups != nil {
			for _, a := range cond.Actions {
				data := a.Data
				if len(groups) > 1 {
					data = strings.ReplaceAll(data, "$1", groups[1])
				}
				actions = append(actions, action{a.Application, data})
			}
		}
		switch cond.Break {
		case "", "on-false":
			if groups == nil {
				break hunt
			}
		case "never":
		default:
			t.Fatalf("break=%q is not modelled", cond.Break)
		}
	}

	exported := map[string]bool{}
	for name := range strings.SplitSeq(vars["export_vars"], ",") {
		exported[name] = true
	}
	for _, a := range actions {
		switch a.application {
		case "set", "export":
			name, value, _ := strings.Cut(expand(a.data), "=")
			vars[name] = value
			if a.application == "export" {
				exported[name] = true
			}
		case "bridge":
			inherited := map[string]string{}
			for name := range exported {
				if value := vars[name]; value != "" {
					inherited[name] = value
				}
			}
			return inherited
		}
	}
	t.Fatalf("the rule bridges nothing for %s", destination)
	return nil
}

// channelVars is variables as an event or a dump carries them.
func channelVars(vars map[string]string) map[string]string {
	out := make(map[string]string, len(vars))
	for name, value := range vars {
		out["variable_"+name] = value
	}
	return out
}

// The internal rule gives a call dialled on the phone one aicc_call_id, on both
// legs, and keeps the one a leg already has (#1218). So the call has one id
// while it runs, the same one after a restart, and one record.
func TestAnInternalCallHasOneCallIDOnBothLegsAcrossARestart(t *testing.T) {
	t.Parallel()
	known := uuid.NewString()
	for _, tc := range []struct {
		name string
		// stamped is what the calling leg carries before the dialplan runs.
		stamped map[string]string
		want    string // "" for an id the rule mints
	}{
		{"dialled on the phone", map[string]string{}, ""},
		{"an empty id is none", map[string]string{"aicc_call_id": ""}, ""},
		{"an exported id is kept, as from click-to-dial",
			map[string]string{"aicc_call_id": known, "export_vars": "aicc_call_id"}, known},
		{"an id that was not exported is kept and exported",
			map[string]string{"aicc_call_id": known}, known},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			callerChan, calleeChan := uuid.NewString(), uuid.NewString()
			created := maps.Clone(tc.stamped)
			created["aicc_extension"] = otherExtension
			callerVars := maps.Clone(created)
			calleeVars := runRule(t, shippedRule(t, "aicc_internal"), callerChan, agentExtension, callerVars)

			callID, err := uuid.Parse(callerVars["aicc_call_id"])
			if err != nil {
				t.Fatalf("the calling leg has aicc_call_id %q after the rule: %v", callerVars["aicc_call_id"], err)
			}
			if got := calleeVars["aicc_call_id"]; got != callID.String() {
				t.Fatalf("the called leg inherits aicc_call_id %q, want the calling leg's %s", got, callID)
			}
			if tc.want != "" && callID.String() != tc.want {
				t.Fatalf("aicc_call_id is %s after the rule, want the %s the leg came with", callID, tc.want)
			}

			// The live call: the phone's leg is created before the rule runs.
			headers := map[string]string{"Caller-Context": "aicc", "Caller-ANI": otherExtension,
				"Caller-Caller-ID-Number": otherExtension, "Caller-Destination-Number": agentExtension}
			caller := merged(headers, channelVars(callerVars))
			callee := merged(headers, channelVars(calleeVars), map[string]string{"variable_dialed_user": agentExtension})

			registry := NewRegistry(nullPublisher{})
			t.Cleanup(registry.Shutdown)
			finished := make(chan Snapshot, 4)
			registry.OnCallFinished = func(s Snapshot) { finished <- s }
			c := NewCoordinator(registry, nil, &presenceCalls{}, nullPublisher{})
			ctx := t.Context()
			c.Handle(ctx, raw("CHANNEL_CREATE", callerChan, "inbound", merged(headers, channelVars(created))))
			// The switch names the leg a dialplan's bridge raised this one for.
			c.Handle(ctx, raw("CHANNEL_CREATE", calleeChan, "outbound",
				merged(callee, map[string]string{"Other-Leg-Unique-ID": callerChan})))
			// Already while it rings: one call, and the agent being rung is not
			// shown dialling the person calling them.
			for channelID, want := range map[string]struct {
				role  PartyRole
				state PartyState
			}{
				callerChan: {RoleOriginator, PartyDialing},
				calleeChan: {RoleTarget, PartyRinging},
			} {
				if got, _ := callTypeOfChannel(t, registry, channelID); got != callID {
					t.Fatalf("ringing: leg %s is on call %s, want %s", channelID, got, callID)
				}
				var role PartyRole
				var state PartyState
				if err := registry.Do(callID, func(call *Call) {
					if p := call.PartyByChannel(channelID); p != nil {
						role, state = p.Role, p.State
					}
				}); err != nil {
					t.Fatalf("ringing: reading call %s: %v", callID, err)
				}
				if role != want.role || state != want.state {
					t.Errorf("ringing: leg %s is %s %s, want %s %s", channelID, role, state, want.role, want.state)
				}
			}
			c.Handle(ctx, raw("CHANNEL_ANSWER", calleeChan, "outbound", callee))
			c.Handle(ctx, raw("CHANNEL_ANSWER", callerChan, "inbound", caller))
			c.Handle(ctx, raw("CHANNEL_BRIDGE", calleeChan, "outbound",
				merged(callee, map[string]string{"Other-Leg-Unique-ID": callerChan})))
			for _, channelID := range []string{callerChan, calleeChan} {
				got, callType := callTypeOfChannel(t, registry, channelID)
				if got != callID || callType != events.CallTypeInternal {
					t.Errorf("live: leg %s is on %s call %s, want INTERNAL call %s", channelID, callType, got, callID)
				}
			}

			// The application restarts: a new registry, and the switch's dumps.
			adopted, live := adoptDumpsWith(t, &presenceCalls{}, "bridge",
				merged(caller, map[string]string{"Unique-ID": callerChan, "Other-Leg-Unique-ID": calleeChan,
					"Call-Direction": "inbound", "Answer-State": "answered"}),
				merged(callee, map[string]string{"Unique-ID": calleeChan, "Other-Leg-Unique-ID": callerChan,
					"Call-Direction": "outbound", "Answer-State": "answered"}))
			if len(live) != 2 {
				t.Errorf("adoption reports %d channels of ours, want both legs", len(live))
			}
			for _, channelID := range []string{callerChan, calleeChan} {
				if got, callType := callTypeOfChannel(t, adopted, channelID); got != callID || callType != events.CallTypeInternal {
					t.Errorf("adopted: leg %s is on %s call %s, want INTERNAL call %s", channelID, callType, got, callID)
				}
			}

			// The call ends: one finished call, so one record, and no
			// provisional one beside it.
			c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", calleeChan, "outbound", callee))
			c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", callerChan, "inbound", caller))
			select {
			case s := <-finished:
				if s.CallID != callID {
					t.Errorf("the record is for call %s, want %s", s.CallID, callID)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the call left no record")
			}
			settle(t)
			select {
			case s := <-finished:
				t.Errorf("a second record, for call %s", s.CallID)
			default:
			}
		})
	}
}
