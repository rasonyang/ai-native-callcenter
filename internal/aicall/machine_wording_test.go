// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #409: the classifier of a machine's wording. Every fixture is synthetic.
func TestTheMachineWordingClassifier(t *testing.T) {
	for _, tc := range []struct {
		text, want string
	}{
		// Voicemail prompts.
		{"请在提示音后录制留言", obs.MachineVoicemail},
		{"请在提示音后，录制留言。", obs.MachineVoicemail},
		{"请在 提示音 后 录制留言", obs.MachineVoicemail},
		{"您好，机器暂时无人接听，请在嘀一声后留言。", obs.MachineVoicemail},
		{"please leave a message after the tone", obs.MachineVoicemail},
		{"Please leave a message, after the tone.", obs.MachineVoicemail},
		{"PLEASE LEAVE A MESSAGE AFTER THE BEEP", obs.MachineVoicemail},
		{"ＰＬＥＡＳＥ　ＬＥＡＶＥ　Ａ　ＭＥＳＳＡＧＥ", obs.MachineVoicemail},
		{"You have reached the voice mail of extension 2201.", obs.MachineVoicemail},
		// A voicemail's prompts after the tone.
		{"录音超时", obs.MachineVoicemail},
		{"录音超时。", obs.MachineVoicemail},
		{"重新录制请按1", obs.MachineVoicemail},
		{"重新录制请按１。", obs.MachineVoicemail},
		{"录音超时，重新录制请按1，结束请按井号键", obs.MachineVoicemail},
		{"留言录音完成后，挂断即可。", obs.MachineVoicemail},
		// Call assistants.
		{"我是机主的智能助理，机主现在不方便接听", obs.MachineCallAssistant},
		{"我是机主的智能助理,机主现在不方便接听。", obs.MachineCallAssistant},
		{"我稍后会将您的来电情况转到机主", obs.MachineCallAssistant},
		{"我稍后会将您的来电情况，转到机主。", obs.MachineCallAssistant},
		{"您好，我是他的来电助理，请问您有什么事？", obs.MachineCallAssistant},
		{"我是AI助理，您可以告诉我您的来意。", obs.MachineCallAssistant},
		{"Hi, the person you're calling is using a screening service.", obs.MachineCallAssistant},
		// A screening assistant's lines, a transcript cut short included.
		{"好的，我会帮你确认此人是否方便接听", obs.MachineCallAssistant},
		{"我会帮你确认此人是否方便接听。", obs.MachineCallAssistant},
		{"此人是否方便接听？", obs.MachineCallAssistant},
		{"我会帮你确认此人是否。", obs.MachineCallAssistant},
		{"我会帮你确认此人方不方便接听。", obs.MachineCallAssistant},
		{"我 会 帮你 确认 此人 是否 方便接听", obs.MachineCallAssistant},
		{"请说出您的姓名和来电原因", obs.MachineCallAssistant},
		{"请说出您的姓名和来电原因，我会帮你确认此人是否方便接听。", obs.MachineCallAssistant},
		{"我会通知对方，感谢您的来电", obs.MachineCallAssistant},
		{"通知对方，感谢您的来电。", obs.MachineCallAssistant},
		{"跟我说，我帮您转达。", obs.MachineCallAssistant},
		{"您有什么事可以先跟我说，我帮您转达。", obs.MachineCallAssistant},
		{"有事尽管和我说呀，我都会替你转达的。", obs.MachineCallAssistant},
		{"你说的事情我会转到他看看的，还有别的事吗？", obs.MachineCallAssistant},
		// A call assistant that begins with the carrier's words is a call
		// assistant; a voicemail that does is a voicemail.
		{"您拨打的用户暂时无法接听，我是机主的语音助手。", obs.MachineCallAssistant},
		{"您拨打的用户暂时无法接通，请在提示音后留言。", obs.MachineVoicemail},
		// Carrier announcements.
		{"您拨打的用户已关机", obs.MachineCarrierAnnouncement},
		{"您拨打的用户已关机。Sorry, the subscriber you dialed is power off.", obs.MachineCarrierAnnouncement},
		{"您拨打的号码是空号", obs.MachineCarrierAnnouncement},
		{"您拨打的号码是空号，请查证后再拨。", obs.MachineCarrierAnnouncement},
		{"暂时无法接通", obs.MachineCarrierAnnouncement},
		{"对不起，您拨打的电话暂时无法接通，请稍后再拨。", obs.MachineCarrierAnnouncement},
		{"Sorry, the number you have dialled is not in service.", obs.MachineCarrierAnnouncement},
		{"The person you are calling cannot be reached.", obs.MachineCarrierAnnouncement},
		{"Your account balance is too low to complete this call. You can get an airtime loan.",
			obs.MachineCarrierAnnouncement},
		{"your account balance is too low to complete this call", obs.MachineCarrierAnnouncement},
		{"The number you calling from cannot be validated.", obs.MachineCarrierAnnouncement},
		{"Calling party cannot be validated.", obs.MachineCarrierAnnouncement},
		{"This call will not be connected.", obs.MachineCarrierAnnouncement},

		// People.
		{"喂？喂？", ""},
		{"您好，哪位？", ""},
		{"您好，这里是某某公司", ""},
		{"好的", ""},
		{"好的，我会转告他。", ""},
		{"不需要", ""},
		{"我在开会，晚点再说", ""},
		{"你是机器人吗", ""},
		{"你是语音助手吗？", ""},
		{"你是不是智能助理啊", ""},
		{"我是机主，现在不方便，晚点说。", ""},
		{"对，我就是机主本人。", ""},
		// What a callee says when a flow asks whether they own the line
		// (early_collections).
		{"我是机主,我不想聊这个。", ""},
		{"是我本人", ""},
		{"不好意思，我正在通话中，稍后打给你。", ""},
		{"这个号是空号吗？", ""},
		{"你可以给他留言。", ""},
		// A receptionist, a person asking why, a relative, a person
		// quoting a menu or talking about a recording.
		{"感谢您的来电", ""},
		{"您好，感谢您的来电，这里是某某公司", ""},
		{"你来电是什么原因", ""},
		{"什么来电原因", ""},
		{"来电原因。", ""},
		{"我方便接听，你说", ""},
		{"他现在不方便接听，你晚点打", ""},
		{"按1是吗", ""},
		{"我这边录音了啊", ""},
		{"我会通知他的", ""},
		{"我会转告他的", ""},
		{"你有事跟我说，我帮你转达", ""},
		{"我转给他看看", ""},
		{"是否方便接听？", ""},
		{"hello?", ""},
		{"who is this", ""},
		{"I'm in a meeting", ""},
		{"Are you a virtual assistant?", ""},
		{"Send it to my mailbox.", ""},
		{"My balance is too low", ""},
		{"I can't validate that", ""},
		{"", ""},
		{"。", ""},
	} {
		category, phrase, ok := classifyMachineWording(tc.text)
		if category != tc.want || ok != (tc.want != "") {
			t.Errorf("classifyMachineWording(%q) = %q (%q), %v; want %q", tc.text, category, phrase, ok, tc.want)
		}
		if ok && !strings.Contains(strings.Join(machineClauses(tc.text), "|"), phrase) {
			t.Errorf("classifyMachineWording(%q) names %q, which is not in it", tc.text, phrase)
		}
	}
}

// Every phrase of the list is in the compact form it is matched in, and no
// phrase is listed twice.
func TestEveryMachinePhraseIsCompact(t *testing.T) {
	seen := map[string]string{}
	for _, group := range machineWording {
		for _, p := range group.phrases {
			if p == "" || compactWording(p) != p {
				t.Errorf("%s phrase %q is not compact (%q)", group.category, p, compactWording(p))
			}
			if other, ok := seen[p]; ok {
				t.Errorf("phrase %q listed under %s and %s", p, other, group.category)
			}
			seen[p] = group.category
		}
	}
}

// Only a call placed to a customer is marked; the mark is the first match's,
// is never cleared, and is logged once.
func TestOnlyACallPlacedToACustomerIsMarkedAsAnsweredByAMachine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts *callFacts
		want  bool
	}{
		{"placed to a customer", &callFacts{callType: callTypeOutbound, isPlacedToCustomer: true}, true},
		{"inbound", &callFacts{callType: callTypeInbound}, false},
		{"internal", &callFacts{callType: callTypeInternal}, false},
		{"an agent's call to the bot's DID", &callFacts{callType: callTypeOutbound}, false},
		{"no facts", nil, false},
	} {
		if got := tc.facts.isOutboundToCustomer(); got != tc.want {
			t.Errorf("%s: isOutboundToCustomer = %v, want %v", tc.name, got, tc.want)
		}
	}

	logs := &syncBuffer{}
	s := &Session{cfg: Config{IsPlacedToCustomer: true}, log: slog.New(slog.NewTextHandler(logs, nil)),
		providerName: "qwen"}
	s.noteMachineWording("喂？")
	if _, isMarked := s.machineAnswered(); isMarked {
		t.Fatal("a person's greeting marked the call")
	}
	s.noteMachineWording("我是机主的智能助理，机主现在不方便接听。")
	s.noteMachineWording("请在提示音后录制留言。")
	s.noteMachineWording("好的。")
	if category, isMarked := s.machineAnswered(); !isMarked || category != obs.MachineCallAssistant {
		t.Errorf("mark = %q, %v; want %s, kept", category, isMarked, obs.MachineCallAssistant)
	}
	if got := strings.Count(logs.String(), "the call is marked as answered by a machine"); got != 1 {
		t.Errorf("%d mark lines, want one:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "category=CALL_ASSISTANT") {
		t.Errorf("the mark line lacks the category:\n%s", logs.String())
	}

	inbound := &Session{log: slog.New(slog.NewTextHandler(logs, nil)), providerName: "qwen"}
	inbound.noteMachineWording("请在提示音后录制留言。")
	if _, isMarked := inbound.machineAnswered(); isMarked {
		t.Error("an inbound call was marked")
	}
}

// machineRowCall is a call on declaredGuardFlow whose callee says a
// voicemail's prompt, then a call assistant's line; isPlaced makes it a call
// the platform placed to a customer, else one a caller dialled in.
func machineRowCall(t *testing.T, isPlaced bool) *quietHarness {
	t.Helper()
	cfg := quietConfig()
	cfg.IsPlacedToCustomer = isPlaced
	h := newGuardHarnessWith(t, provider.OpenAIProfile(), declaredGuardFlow, "en", true, cfg)
	h.callerSays("Please leave a message after the tone.")
	h.callerSays("Hi, the person you're calling is using a screening service.")
	return h
}

// machineRowModelHangsUp ends the call with the model's hangup, its closing
// line heard. The hangup's answer comes after the callee's finals on the one
// model pump, so they have been judged by the time it is answered.
func machineRowModelHangsUp(t *testing.T, h *quietHarness) {
	t.Helper()
	h.started()
	h.toolCall("fc_h", flow.ToolHangup, `{"reason":"`+flow.HangupFlowInstructed+`"}`)
	h.ended()
	h.awaitResults(t, 1)
	if !h.actions.isArmed() {
		t.Fatalf("the hangup was not armed; node %q", h.node())
	}
	h.started()
	h.audio()
	h.said(guardClosingLines["en"])
	h.ended()
}

// awaitMachineMark waits until the session has marked the call.
func awaitMachineMark(t *testing.T, s *Session) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, isMarked := s.machineAnswered(); isMarked {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the call was never marked as answered by a machine")
}

// The mark reaches the row the bot writes through drive (#664), the first
// kind marked, whichever way the call ends: a model's hangup keeps its reason
// beside it, and the callee hanging up right after the words that marked it
// loses nothing. An inbound caller who says the same words is never marked,
// and the row has no kind.
func TestTheMachineMarkReachesTheBotsRowHoweverTheCallEnds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		isPlaced bool
		end      func(t *testing.T, h *quietHarness)
		want     map[string]any
		status   string
	}{
		{"the model hangs up", true, machineRowModelHangsUp,
			map[string]any{"botReason": flow.HangupFlowInstructed, "botMachineKind": obs.MachineVoicemail},
			store.CDRStatusAnswered},
		{"the callee hangs up", true, func(t *testing.T, h *quietHarness) {
			awaitMachineMark(t, h.session)
			h.leg.Stop()
		}, map[string]any{"botMachineKind": obs.MachineVoicemail}, store.CDRStatusAnswered},
		{"the provider fails", true, func(_ *testing.T, h *quietHarness) {
			h.model.events <- provider.Event{Type: provider.EventTypeError, IsFatal: true,
				Text: "the provider went away"}
		}, map[string]any{"botMachineKind": obs.MachineVoicemail}, store.CDRStatusFailed},
		{"an inbound caller's call the model hangs up", false, machineRowModelHangsUp,
			map[string]any{"botReason": flow.HangupFlowInstructed}, store.CDRStatusAnswered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := machineRowCall(t, tc.isPlaced)
			tc.end(t, h)
			cdr := h.awaitEnd(t)
			if !maps.Equal(cdr.UserData, tc.want) {
				t.Errorf("userData = %v, want %v", cdr.UserData, tc.want)
			}
			if cdr.Status != tc.status {
				t.Errorf("status = %s, want %s", cdr.Status, tc.status)
			}
		})
	}
}
