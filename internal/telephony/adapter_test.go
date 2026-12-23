// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type fakeCommander struct {
	sent  []string
	reply string
	// replyFor answers per command, for the callers that ask the switch more
	// than one question in a row. An empty result falls through to reply.
	replyFor func(cmd string) (string, error)
	err      error
	up       bool
}

func (f *fakeCommander) API(cmd string) (string, error) {
	f.sent = append(f.sent, cmd)
	if f.replyFor != nil {
		if out, err := f.replyFor(cmd); out != "" || err != nil {
			return out, err
		}
	}
	if f.err != nil {
		return "", f.err
	}
	if f.reply == "" {
		return "+OK", nil
	}
	return f.reply, nil
}

func (f *fakeCommander) BgAPI(cmd string) (string, error) {
	f.sent = append(f.sent, cmd)
	if f.err != nil {
		return "", f.err
	}
	return "job-1", nil
}

func (f *fakeCommander) IsUp() bool { return f.up }

func (f *fakeCommander) last() string {
	if len(f.sent) == 0 {
		return ""
	}
	return f.sent[len(f.sent)-1]
}

func newTestAdapter() (*Adapter, *fakeCommander) {
	c := &fakeCommander{up: true}
	return NewAdapter(c, "aicc.test"), c
}

// The exact command strings are the contract with FreeSWITCH: several of them
// encode failures that are silent at runtime, so they are asserted literally.
// Every dynamic value entering an originate's {…} block goes through
// escapeOriginateValue, and nothing is concatenated raw. The rules are the
// switch's own, read from separate_string_char_delim.
func TestEscapeOriginateValue(t *testing.T) {
	t.Parallel()
	// The switch's escape character, spelled once so the table below reads.
	const BS = "\\"

	tests := []struct {
		name, in, want string
	}{
		{
			// The ordinary case pays nothing. Quoting everything would work
			// and would make every command harder to read at 3am.
			name: "a plain value is left alone",
			in:   "agent-wei", want: "agent-wei",
		},
		{
			// The one that took production down: unquoted, the space ends the
			// block and the call dies before it routes.
			name: "a space is quoted",
			in:   "callcenter_track agent-wei", want: "'callcenter_track agent-wei'",
		},
		{
			// A comma is the separator between pairs, so an unquoted one
			// splits a value into a pair that means nothing.
			name: "a comma is quoted",
			in:   "PCMU,PCMA", want: "'PCMU,PCMA'",
		},
		{
			// Escaped, not wrapped: a lone quote with a partner later opens a
			// quoted run and swallows the comma that ends the pair. A
			// backslash makes the switch copy it verbatim instead.
			name: "a quote is escaped rather than quoted around",
			in:   "O'Brien", want: "O" + BS + "'Brien",
		},
		{
			name: "a value with both is quoted and its quote escaped",
			in:   "Sean O'Brien", want: "'Sean O" + BS + "'Brien'",
		},
		{
			// Bare, the pair has no "=" half to split on and the switch drops
			// the key without a word. Empty and present beats absent.
			name: "an empty value still arrives",
			in:   "", want: "''",
		},
		{
			// Removed, not escaped: the block's extent is found by counting
			// braces before any of this is consulted, so no escape helps.
			name: "braces are removed because nothing can escape them",
			in:   "a{b}c", want: "abc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := escapeOriginateValue(tt.in); got != tt.want {
				t.Errorf("escapeOriginateValue(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCommandStrings(t *testing.T) {
	t.Parallel()
	partyID := uuid.MustParse("019ffa1d-0dc1-7b9e-b124-cffb41e90a3d")

	tests := []struct {
		name string
		act  func(a *Adapter) error
		want string
	}{
		{
			name: "queue names are the queue name, with no domain",
			act:  func(a *Adapter) error { return a.AddCallcenterTier("support-en", "agent-1001", 1, 1) },
			want: "callcenter_config tier add support-en agent-1001 1 1",
		},
		{
			name: "agents are added as callback so the switch originates to them",
			act:  func(a *Adapter) error { return a.AddCallcenterAgent("agent-1001") },
			want: "callcenter_config agent add agent-1001 callback",
		},
		{
			name: "removing an agent names it exactly as mod_callcenter knows it",
			act:  func(a *Adapter) error { return a.DeleteCallcenterAgent("agent-1001") },
			want: "callcenter_config agent del agent-1001",
		},
		{
			name: "contact is a registered endpoint",
			act:  func(a *Adapter) error { return a.SetCallcenterAgentContact("agent-1001", "1001", false) },
			// The ring is bounded on the agent's own dial string: the queue's
			// own setting for it does not work on this module (C41).
			want: "callcenter_config agent set contact agent-1001 '{leg_timeout=30}user/1001@aicc.test'",
		},
		{
			name: "auto answer rides as a channel variable on the contact",
			act:  func(a *Adapter) error { return a.SetCallcenterAgentContact("agent-1001", "1001", true) },
			want: "callcenter_config agent set contact agent-1001 '{leg_timeout=30,sip_auto_answer=true}user/1001@aicc.test'",
		},
		{
			name: "status mirrors our presence",
			act:  func(a *Adapter) error { return a.SetCallcenterAgentStatus("agent-1001", "Available") },
			want: "callcenter_config agent set status agent-1001 'Available'",
		},
		{
			// uuid_answer reports success while a browser phone does nothing;
			// remote control is the only thing that actually rings it.
			name: "answering an agent uses remote phone control",
			act:  func(a *Adapter) error { return a.Answer("chan-1") },
			want: "uuid_phone_event chan-1 talk",
		},
		{
			name: "hold uses remote phone control too",
			act:  func(a *Adapter) error { return a.Hold("chan-1") },
			want: "uuid_phone_event chan-1 hold",
		},
		{
			// An empty context means aicc's own, not the stock one: every
			// extension this switch transfers to is one aicc defines
			// (design 01 §7 D6a).
			name: "transfer to a queue extension goes through aicc's dialplan",
			act:  func(a *Adapter) error { return a.TransferToExtension("chan-1", "7001", "") },
			want: "uuid_transfer chan-1 7001 XML aicc",
		},
		{
			// Never originate plus uuid_bridge: bridging needs media up on one
			// leg, which a caller hearing ringback does not have, and the
			// failure is silent.
			name: "bridging is a transfer into an inline bridge",
			act: func(a *Adapter) error {
				return a.BridgeToEndpoint("chan-1", partyID, "user/1001@aicc.test", nil)
			},
			want: "uuid_transfer chan-1 'm:^:bridge:{origination_uuid=019ffa1d-0dc1-7b9e-b124-cffb41e90a3d}user/1001@aicc.test' inline",
		},
		{
			// The m:^: delimiter prefix is what lets a comma-joined variable
			// list survive the inline parser: with the default delimiter the
			// action list splits inside {…} and bridge receives a truncated
			// argument (found live).
			name: "bridge variables are sorted so the command is reproducible",
			act: func(a *Adapter) error {
				return a.BridgeToEndpoint("chan-1", partyID, "sofia/gateway/aicc_bot/95011",
					map[string]string{"sip_h_X-AICC-Call-ID": "abc", "absolute_codec_string": "PCMU"})
			},
			want: "uuid_transfer chan-1 'm:^:bridge:{absolute_codec_string=PCMU,origination_uuid=019ffa1d-0dc1-7b9e-b124-cffb41e90a3d,sip_h_X-AICC-Call-ID=abc}sofia/gateway/aicc_bot/95011' inline",
		},
		{
			// A value with a space is single-quoted, or the space ends the
			// block: the switch answers Parse Error and the call dies with
			// DESTINATION_OUT_OF_ORDER before it routes. Shipped once,
			// exactly like this, and every unit test passed because they
			// asserted the map and not the line.
			name: "an originate value holding a space is quoted",
			act: func(a *Adapter) error {
				_, err := a.Originate(partyID, "user/1008@aicc.test",
					map[string]string{"execute_on_ring": "callcenter_track agent-wei"})
				return err
			},
			want: "originate {execute_on_ring='callcenter_track agent-wei'," +
				"ignore_early_media=true,origination_uuid=019ffa1d-0dc1-7b9e-b124-cffb41e90a3d}" +
				"user/1008@aicc.test &park()",
		},
		{
			// The click-to-dial's own auto-answer header is dropped at answer
			// (#266); the application and its argument stay one value.
			name: "an execute_on_answer with an argument survives the block",
			act: func(a *Adapter) error {
				_, err := a.Originate(partyID, "user/1008@aicc.test",
					map[string]string{"execute_on_answer": "unset sip_h_Call-Info", "sip_auto_answer": "true"})
				return err
			},
			want: "originate {execute_on_answer='unset sip_h_Call-Info'," +
				"ignore_early_media=true,origination_uuid=019ffa1d-0dc1-7b9e-b124-cffb41e90a3d,sip_auto_answer=true}" +
				"user/1008@aicc.test &park()",
		},
		{
			name: "hangup defaults to a normal cause",
			act:  func(a *Adapter) error { return a.Hangup("chan-1", "") },
			want: "uuid_kill chan-1 NORMAL_CLEARING",
		},
		{
			name: "queue reload names the queue the switch knows",
			act:  func(a *Adapter) error { return a.ReloadQueue("support-en") },
			want: "callcenter_config queue reload support-en",
		},
		{
			// The switch's own spelling, domain and all: it holds what it was told.
			name: "queue unload names the queue as the switch holds it",
			act:  func(a *Adapter) error { return a.UnloadQueue("support-en@192.0.2.10") },
			want: "callcenter_config queue unload support-en@192.0.2.10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, c := newTestAdapter()
			if err := tt.act(a); err != nil {
				t.Fatalf("command error = %v", err)
			}
			if got := c.last(); got != tt.want {
				t.Errorf("command =\n  %s\nwant\n  %s", got, tt.want)
			}
		})
	}
}

func TestEavesdropModes(t *testing.T) {
	t.Parallel()
	partyID := uuid.MustParse("019ffa1d-0dc1-7b9e-b124-cffb41e90a3d")

	tests := []struct {
		mode     string
		contains string
	}{
		{"LISTEN", "&eavesdrop(chan-target)"},
		// Heard by the agent whose leg is eavesdropped: bleg is the audio
		// written towards the target leg.
		{"WHISPER", "eavesdrop_whisper_bleg=true"},
		// Heard by both: what the target hears and what it says.
		{"BARGE", "eavesdrop_whisper_aleg=true"},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()
			a, c := newTestAdapter()
			callID := uuid.MustParse("019ffa1d-0dc1-7b9e-b124-cffb41e90a3e")
			if _, err := a.Eavesdrop(partyID, "1099", "chan-target", tt.mode, callID, "1001"); err != nil {
				t.Fatalf("Eavesdrop() error = %v", err)
			}
			if !strings.Contains(c.last(), tt.contains) {
				t.Errorf("command %q does not contain %q", c.last(), tt.contains)
			}
			if tt.mode == "LISTEN" && strings.Contains(c.last(), "eavesdrop_whisper") {
				t.Errorf("a silent listener must not be heard: %q", c.last())
			}
			if tt.mode == "BARGE" && !strings.Contains(c.last(), "eavesdrop_whisper_bleg=true") {
				t.Errorf("barge must reach the agent too: %q", c.last())
			}
			if strings.Contains(c.last(), "eavesdrop_bridge_") {
				t.Errorf("eavesdrop_bridge_* only picks what the supervisor hears and must not be set: %q", c.last())
			}
			if strings.Contains(c.last(), "aicc_call_id") {
				t.Errorf("the supervisor's leg must never carry the call id, or it becomes a party: %q", c.last())
			}
			for _, want := range []string{ObserverVar + "=" + tt.mode, "sip_h_X-AICC-Call-Id=" + callID.String(), "origination_caller_id_number=1001", "user/1099@"} {
				if !strings.Contains(c.last(), want) {
					t.Errorf("command %q does not contain %q", c.last(), want)
				}
			}
			if !strings.Contains(c.last(), "sip_auto_answer=true") {
				t.Error("a supervisor's own phone must answer without them picking up")
			}
		})
	}
}

func TestSwitchErrorRepliesBecomeErrors(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()
	c.reply = "-ERR No such channel!"

	err := a.Hangup("chan-gone", "NORMAL_CLEARING")
	if err == nil {
		t.Fatal("a -ERR reply was reported as success")
	}
	if !strings.Contains(err.Error(), "No such channel") {
		t.Errorf("error = %v, want the switch's own message", err)
	}
}

func TestTransportErrorsPropagate(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()
	c.err = errors.New("esl link down")

	if err := a.SetCallcenterAgentStatus("agent-1001", "Available"); err == nil {
		t.Fatal("a transport failure was reported as success")
	}
}

// Flushing a registration is the only thing that ends a binding the switch has
// already accepted, so the command string is the contract and is asserted
// literally. The address is qualified with the adapter's domain: sofia stores
// a registration under user@domain and flush_inbound_reg matches it there.
func TestFlushRegistrationNamesTheProfileAndTheDomain(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()

	if err := a.FlushRegistration("external", "1001"); err != nil {
		t.Fatalf("FlushRegistration: %v", err)
	}
	if want := "sofia profile external flush_inbound_reg 1001@aicc.test"; c.last() != want {
		t.Errorf("command = %q, want %q", c.last(), want)
	}

	// No profile named falls back to the one agent phones register to, which
	// is the same default AICC_SIP_PROFILE carries.
	if err := a.FlushRegistration("", "1002"); err != nil {
		t.Fatalf("FlushRegistration: %v", err)
	}
	if want := "sofia profile internal flush_inbound_reg 1002@aicc.test"; c.last() != want {
		t.Errorf("command = %q, want %q", c.last(), want)
	}
}

// A header value with a comma, a space and a quote must stay one variable in
// the rendered originate line: a comma split here cancels the whole originate.
func TestOriginateKeepsAHeaderValueWithCommaSpaceAndQuoteAsOneVariable(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()
	party := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	if _, err := a.Originate(party, "sofia/gateway/pstn/13912345678", map[string]string{
		"sip_h_X-Note": "a,b c'd",
		"sip_h_X-Site": "bj",
	}); err != nil {
		t.Fatalf("Originate: %v", err)
	}
	const want = `originate {ignore_early_media=true,origination_uuid=11111111-2222-3333-4444-555555555555,` +
		`sip_h_X-Note='a,b c\'d',sip_h_X-Site=bj}sofia/gateway/pstn/13912345678 &park()`
	if c.last() != want {
		t.Errorf("command = %q, want %q", c.last(), want)
	}
}

// A "+" is not special in an originate line: neither the variable block nor the
// endpoint escapes it, so a canonical E.164 destination reaches the carrier
// gateway as written.
func TestOriginateKeepsAPlusInTheEndpointAndInVariables(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()
	party := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	if _, err := a.Originate(party, "sofia/gateway/pstn_gateway/+8613800138000", map[string]string{
		"aicc_destination": "+8613800138000",
	}); err != nil {
		t.Fatalf("Originate: %v", err)
	}
	const want = `originate {aicc_destination=+8613800138000,ignore_early_media=true,` +
		`origination_uuid=11111111-2222-3333-4444-555555555555}` +
		`sofia/gateway/pstn_gateway/+8613800138000 &park()`
	if c.last() != want {
		t.Errorf("command = %q, want %q", c.last(), want)
	}
}

// The AI outbound path starts its recording with the variables the Lua
// dialplan sets, then uuid_record to the switch's recordings directory.
func TestStartCallRecordingSetsTheStereoVariablesThenRecords(t *testing.T) {
	cmd := &fakeCommander{up: true, replyFor: func(c string) (string, error) {
		if c == "global_getvar aicc_recordings_dir" {
			return "http://filer:8888/aicc/", nil
		}
		return "", nil
	}}
	a := NewAdapter(cmd, "aicc")
	if err := a.StartCallRecording("leg-1", "2026/10/12/call-1.wav"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"global_getvar aicc_recordings_dir",
		"uuid_setvar_multi leg-1 RECORD_STEREO=true;recording_follow_transfer=true;media_bug_answer_req=true;aicc_recording_started=true",
		"uuid_record leg-1 start http://filer:8888/aicc/2026/10/12/call-1.wav",
	}
	if strings.Join(cmd.sent, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent\n%s\nwant\n%s", strings.Join(cmd.sent, "\n"), strings.Join(want, "\n"))
	}
}

func TestRecordingsDirFallsBackAndRefusesWhenNoneIsSet(t *testing.T) {
	cmd := &fakeCommander{up: true, replyFor: func(c string) (string, error) {
		if c == "global_getvar recordings_dir" {
			return "/var/lib/freeswitch/recordings\n", nil
		}
		return "\n", nil // an unset global variable answers with nothing
	}}
	a := NewAdapter(cmd, "aicc")
	if dir, err := a.RecordingsDir(); err != nil || dir != "/var/lib/freeswitch/recordings" {
		t.Errorf("RecordingsDir() = %q, %v", dir, err)
	}
	none := NewAdapter(&fakeCommander{up: true, reply: "\n"}, "aicc")
	if err := none.StartCallRecording("leg-1", "k.wav"); err == nil {
		t.Error("a switch with no recordings directory started a recording")
	}
}

func TestUUIDVersionReadsTheVersionTheSwitchMints(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		reply   string
		err     error
		want    int
		wantErr bool
	}{
		{name: "v7", reply: "01a194aa-7013-7351-baff-08e95de7603b", want: 7},
		{name: "v7 with a trailing newline", reply: "01a194aa-7013-7351-baff-08e95de7603b\n", want: 7},
		{name: "v4", reply: "3f1c1e0e-5c6d-4a3b-9a55-0d6f1b2c7e11", want: 4},
		{name: "garbage", reply: "-ERR no such command", wantErr: true},
		{name: "command error", err: errors.New("timeout"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, c := newTestAdapter()
			c.replyFor = func(string) (string, error) { return tc.reply, tc.err }
			got, err := a.UUIDVersion()
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("UUIDVersion() = %d, %v; want %d, error=%v", got, err, tc.want, tc.wantErr)
			}
			if c.last() != "create_uuid" {
				t.Errorf("sent %q, want create_uuid", c.last())
			}
		})
	}
}

func TestSpoolCommandsAndReplies(t *testing.T) {
	t.Parallel()
	const key = "2026/11/10/0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.wav"
	const token = "0123456789abcdef"
	for name, tc := range map[string]struct {
		call func(a *Adapter) error
		want string
	}{
		"release":      {func(a *Adapter) error { return a.ReleaseSpoolFile(key) }, "lua aicc_spool.lua release " + key},
		"probe write":  {func(a *Adapter) error { return a.SpoolProbeWrite(token) }, "lua aicc_spool.lua probe-write " + token},
		"probe remove": {func(a *Adapter) error { return a.SpoolProbeRemove(token) }, "lua aicc_spool.lua probe-remove " + token},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, c := newTestAdapter()
			c.reply = "+OK\n"
			if err := tc.call(a); err != nil {
				t.Fatal(err)
			}
			if len(c.sent) != 1 || c.sent[0] != tc.want {
				t.Errorf("sent %q, want %q", c.sent, tc.want)
			}
		})
	}

	for name, tc := range map[string]struct {
		reply     string
		isMissing bool
	}{
		"refusal":             {"-ERR REMOVE_FAILED Permission denied\n", false},
		"empty reply":         {"\n", true},
		"missing script":      {"-ERR Cannot execute script\n", true}, // mod_lua's own, found live
		"something else":      {"huh", true},
		"success with a tail": {"+OK done", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, c := newTestAdapter()
			c.reply = tc.reply
			c.replyFor = func(string) (string, error) { return tc.reply, nil }
			err := a.ReleaseSpoolFile(key)
			if err == nil {
				t.Fatalf("reply %q was taken as success", tc.reply)
			}
			if got := errors.Is(err, ErrSpoolScriptMissing); got != tc.isMissing {
				t.Errorf("errors.Is(ErrSpoolScriptMissing) = %v, want %v: %v", got, tc.isMissing, err)
			}
			if name == "refusal" && !strings.Contains(err.Error(), "REMOVE_FAILED") {
				t.Errorf("the cause is lost: %v", err)
			}
		})
	}

	t.Run("link error", func(t *testing.T) {
		t.Parallel()
		a, c := newTestAdapter()
		c.err = errors.New("link down")
		if err := a.ReleaseSpoolFile(key); err == nil || !strings.Contains(err.Error(), "link down") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("nothing unsafe reaches the switch", func(t *testing.T) {
		t.Parallel()
		a, c := newTestAdapter()
		for _, bad := range []string{"", "../" + key, "2026/11/10/x.wav", key + " ; hupall", key + "\nhupall", "/" + key} {
			if err := a.ReleaseSpoolFile(bad); err == nil {
				t.Errorf("key %q accepted", bad)
			}
		}
		for _, bad := range []string{"", "ABCDEF0123456789", "0123456789abcde", "../../etc/passwd", token + "0"} {
			if a.SpoolProbeWrite(bad) == nil || a.SpoolProbeRemove(bad) == nil {
				t.Errorf("token %q accepted", bad)
			}
		}
		if len(c.sent) != 0 {
			t.Errorf("sent %q", c.sent)
		}
	})

	t.Run("token", func(t *testing.T) {
		t.Parallel()
		tok, err := NewSpoolProbeToken()
		if err != nil || !spoolProbeToken.MatchString(tok) {
			t.Errorf("token %q, %v", tok, err)
		}
	})
}

func TestLoadedQueues(t *testing.T) {
	t.Parallel()
	const header = "name|strategy|moh_sound|time_base_score\n"

	a, c := newTestAdapter()
	c.reply = header +
		"support-en|longest-idle-agent|$${hold_music}|queue\n" +
		"sales_de@192.0.2.10|ring-all|$${hold_music}|queue\n" +
		"+OK\n"
	got, err := a.LoadedQueues()
	if err != nil {
		t.Fatalf("LoadedQueues() error = %v", err)
	}
	if want := []string{"support-en", "sales_de@192.0.2.10"}; !slices.Equal(got, want) {
		t.Errorf("LoadedQueues() = %q, want %q", got, want)
	}
	if c.last() != "callcenter_config queue list" {
		t.Errorf("command = %q", c.last())
	}

	// A listing that could not be read is not an empty one.
	c.reply = "-ERR Invalid!\n"
	if got, err := a.LoadedQueues(); err == nil {
		t.Errorf("a refused listing read as %q", got)
	}
	c.err = errors.New("link lost")
	if _, err := a.LoadedQueues(); !errors.Is(err, c.err) {
		t.Errorf("error = %v, want the link's", err)
	}
}

func TestHasWaitingCallers(t *testing.T) {
	t.Parallel()
	const header = "queue|instance_id|uuid|session_uuid|cid_number|cid_name|system_epoch|joined_epoch|" +
		"rejoined_epoch|bridge_epoch|abandoned_epoch|base_score|skill_score|serving_agent|serving_system|state|score\n"
	named := func(queue, name, state string) string {
		return queue + "|sw1|member|chan|1001|" + name + "|1797900000|1797900000|0|0|0|0|0|||" + state + "|1\n"
	}
	row := func(state string) string { return named("support-en", "Caller", state) }
	for _, tt := range []struct {
		rows string
		want bool
	}{
		{"", false},
		{row("Waiting"), true},
		// Being rung for an agent is still waiting.
		{row("Trying"), true},
		{row("Answered") + row("Abandoned"), false},
		{row("Abandoned") + row("Waiting"), true},
		// The switch prints a caller's name as it is, separator and all.
		{named("support-en", "ACME | Sales", "Waiting"), true},
		{named("support-en", "a|b|c", "Abandoned"), false},
		// A queue's rows start the way the header does.
		{named("queue", "Caller", "Waiting"), true},
		// The switch empties the channel of a caller who gave up.
		{"support-en|sw1|member||1001|Caller|1797900000|1797900000|0|0|1797900045|0|0|||Abandoned|4\n", false},
	} {
		a, c := newTestAdapter()
		c.reply = header + tt.rows + "+OK\n"
		got, err := a.HasWaitingCallers("support-en")
		if err != nil || got != tt.want {
			t.Errorf("HasWaitingCallers over %q = %v, %v, want %v", tt.rows, got, err, tt.want)
		}
	}
}

// A row that cannot be read may be a waiting caller, so it is never "nobody".
func TestHasWaitingCallersRefusesAListingItCannotRead(t *testing.T) {
	t.Parallel()
	for name, reply := range map[string]string{
		"a row broken by a line end": "support-en|sw1|member|chan|1001|Call\ner|1797900000|1797900000" +
			"|0|0|0|0|0|||Waiting|1\n+OK\n",
		"waiting with no join time": "support-en|sw1|member|chan|1001|Caller|0|0|0|0|0|0|0|||Waiting|1\n+OK\n",
		"waiting with no channel": "support-en|sw1|member||1001|Caller|1797900000|1797900000" +
			"|0|0|0|0|0|||Waiting|1\n+OK\n",
		"the switch says no": "-ERR Invalid!\n",
	} {
		a, c := newTestAdapter()
		c.reply = reply

		isWaiting, err := a.HasWaitingCallers("support-en")
		if err == nil {
			t.Errorf("%s: HasWaitingCallers() = %v, nil, want an error", name, isWaiting)
		}
	}
}

// The listing as mod_callcenter prints it. The columns are read by their
// header's names, and an agent's status is not their state.
func TestTheAgentListingSaysWhoIsWaiting(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()
	c.reply = "name|instance_id|uuid|type|contact|status|state|max_no_answer\n" +
		"waiting|single_box||callback|user/1001@aicc.test|Available|Waiting|3\n" +
		"onbreak|single_box||callback|user/1002@aicc.test|On Break|Waiting|3\n" +
		"talking|single_box|leg-1|callback|user/1003@aicc.test|Available|In a queue call|3\n" +
		"+OK\n"

	agents, err := a.CallcenterAgentStates()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]CallcenterAgent{
		"waiting": {State: "Waiting"},
		"onbreak": {State: "Waiting"},
		"talking": {State: "In a queue call", UUID: "leg-1"},
	}
	if !maps.Equal(agents, want) {
		t.Errorf("agents = %v, want %v", agents, want)
	}
	if c.last() != "callcenter_config agent list" {
		t.Errorf("sent %q", c.last())
	}

	c.reply = "-ERR no"
	if _, err := a.CallcenterAgentStates(); err == nil {
		t.Error("a refused listing was read as nobody waiting")
	}
}

// The two state writes, literally: the conditional one that puts a talking
// agent back, and the unconditional one that undoes it.
func TestTheQueueCallStateWrites(t *testing.T) {
	t.Parallel()
	a, c := newTestAdapter()

	isPut, err := a.ResumeCallcenterQueueCall("agent-1")
	if !isPut || err != nil {
		t.Errorf("a write that took effect = %v, %v", isPut, err)
	}
	if want := "callcenter_config agent set state_if_waiting agent-1 'In a queue call'"; c.last() != want {
		t.Errorf("sent %q, want %q", c.last(), want)
	}

	// The row was not Waiting, or the agent is not Available.
	c.reply = "-ERR Agent not found!\n"
	if isPut, err := a.ResumeCallcenterQueueCall("agent-1"); isPut || err != nil {
		t.Errorf("a write that changed nothing = %v, %v; want false and no error", isPut, err)
	}
	c.reply = "-ERR Invalid Agent State!\n"
	if isPut, err := a.ResumeCallcenterQueueCall("agent-1"); isPut || err == nil {
		t.Errorf("a refused write = %v, %v; want false and an error", isPut, err)
	}

	c.reply = ""
	if err := a.SetCallcenterAgentWaiting("agent-1"); err != nil {
		t.Fatal(err)
	}
	if want := "callcenter_config agent set state agent-1 Waiting"; c.last() != want {
		t.Errorf("sent %q, want %q", c.last(), want)
	}
}
