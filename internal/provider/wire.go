// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"encoding/json"
	"fmt"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/provider/wsconn"
)

// errSessionClosed is returned by every send once the session has ended. The
// socket owns it; this is the name the client has always known it by.
var errSessionClosed = wsconn.ErrSessionClosed

// wireEvent is the provider protocol's event shape.
//
// It is decoded into a struct rather than a map because audio deltas arrive
// tens of times a second per call, and decoding those into maps was measurable
// allocation churn in the reference implementation.
type wireEvent struct {
	Type string `json:"type"`

	Delta      string `json:"delta"`
	Transcript string `json:"transcript"`
	ItemID     string `json:"item_id"`
	// ResponseID names the response a delta belongs to, on the vendors that
	// say (qwen). Read only to drop the late audio of an abandoned response.
	ResponseID string `json:"response_id"`
	// Status is on input-transcription events of vendors that repeat
	// .completed while the text is still settling ("in_progress", then
	// "completed"). Absent means final, which is what OpenAI sends.
	Status string `json:"status"`

	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`

	// Session is on session.created and session.updated. Only its id is read:
	// it is the provider's own name for this session, the key to its logs.
	Session *wireSession `json:"session"`

	Item     *wireItem     `json:"item"`
	Response *wireResponse `json:"response"`
	Error    *wireError    `json:"error"`
}

type wireSession struct {
	ID string `json:"id"`
}

type wireItem struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	// Role and Content are a message's, as conversation.item.created (or
	// .added) reports one: what lets the client recognise an item it put in
	// the conversation itself (askForLineAgain).
	Role    string            `json:"role"`
	Content []wireItemContent `json:"content"`
}

type wireItemContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type wireResponse struct {
	ID     string     `json:"id"`
	Status string     `json:"status"`
	Output []wireItem `json:"output"`
	// Usage is on response.done: what the response cost, which is what the
	// vendor's tokens-per-minute quota counts. OpenAI and qwen both report
	// input_tokens, output_tokens and total_tokens at this level (with
	// per-modality details below them, not read); any of them may be absent.
	Usage *wireUsage `json:"usage"`
}

type wireUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type wireError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

func (e *wireError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return e.Message
}

// EventCode and EventMessage make a decoded error event an EventError, which
// is what a start failure is classified by (quota.go).
func (e *wireError) EventCode() string    { return e.Code }
func (e *wireError) EventMessage() string { return e.Message }

// sendEvent encodes one outbound event and writes it.
func (r *Realtime) sendEvent(payload any) error {
	if frame, ok := payload.(map[string]any); ok && frame["type"] == "conversation.item.delete" {
		// Gone from the conversation as far as the next request is concerned,
		// before the provider's acknowledgement arrives.
		if id, _ := frame["item_id"].(string); id != "" {
			r.forgetUserItem(id)
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode outbound event: %w", err)
	}
	return r.conn.Send(data)
}

// receive reads and decodes the next event.
func (r *Realtime) receive() (*wireEvent, []byte, error) {
	messageType, data, err := r.conn.Receive()
	if err != nil {
		return nil, nil, err
	}
	if messageType != websocket.TextMessage {
		return nil, data, nil
	}

	var event wireEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, data, fmt.Errorf("decode inbound event: %w", err)
	}
	return &event, data, nil
}
