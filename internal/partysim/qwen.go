// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// QwenConfig configures qwen's speech synthesis. BaseURL is the provider's
// scheme and host, Key its bearer key.
type QwenConfig struct {
	BaseURL string
	Key     string
	Client  *http.Client
}

// QwenEngine speaks zh through qwen's speech synthesis.
type QwenEngine struct {
	baseURL string
	key     string
	client  *http.Client
}

// NewQwen prepares the qwen engine.
func NewQwen(cfg QwenConfig) *QwenEngine {
	return &QwenEngine{baseURL: strings.TrimRight(cfg.BaseURL, "/"), key: cfg.Key, client: cfg.Client}
}

func (q *QwenEngine) Name() string  { return "qwen" }
func (q *QwenEngine) Model() string { return "qwen3-tts-flash" }

func (q *QwenEngine) Voice(language, voice string) (string, bool) {
	if language != "zh" {
		return "", false
	}
	if voice == "" {
		voice = "Cherry"
	}
	return voice, true
}

type qwenInput struct {
	Text         string `json:"text"`
	Voice        string `json:"voice"`
	LanguageType string `json:"language_type"`
}

type qwenRequest struct {
	Model string    `json:"model"`
	Input qwenInput `json:"input"`
}

type qwenAnswer struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Output  struct {
		Audio struct {
			URL string `json:"url"`
		} `json:"audio"`
	} `json:"output"`
}

// Synthesize asks qwen for a WAV of text and downloads it. Errors carry the
// vendor's code, never the key or an audio URL.
func (q *QwenEngine) Synthesize(ctx context.Context, text, language, voice string) ([]byte, error) {
	resolved, ok := q.Voice(language, voice)
	if !ok {
		return nil, fmt.Errorf("qwen: language %q is not rendered", language)
	}
	if n := utf8.RuneCountInString(text); n > 600 {
		return nil, fmt.Errorf("qwen: text is %d characters, over the 600 limit", n)
	}
	if q.baseURL == "" {
		return nil, errors.New("qwen: AICC_PROVIDER_ENDPOINT host is not set")
	}
	if q.key == "" {
		return nil, errors.New("qwen: ALIYUN_API_KEY is not set")
	}
	payload, err := json.Marshal(qwenRequest{
		Model: q.Model(),
		Input: qwenInput{Text: text, Voice: resolved, LanguageType: "Chinese"},
	})
	if err != nil {
		return nil, err
	}
	endpoint := q.baseURL + "/api/v1/services/aigc/multimodal-generation/generation"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("qwen: request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+q.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("qwen: request failed: %v", transportCause(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.New("qwen: response could not be read")
	}
	var answer qwenAnswer
	if err := json.Unmarshal(body, &answer); err != nil && resp.StatusCode == http.StatusOK {
		return nil, errors.New("qwen: response is not JSON")
	}
	if resp.StatusCode != http.StatusOK || answer.Code != "" {
		if answer.Code != "" {
			if answer.Message != "" {
				return nil, fmt.Errorf("qwen: %s: %s", answer.Code, answer.Message)
			}
			return nil, fmt.Errorf("qwen: %s", answer.Code)
		}
		return nil, fmt.Errorf("qwen: HTTP %d", resp.StatusCode)
	}
	audioURL := answer.Output.Audio.URL
	if audioURL == "" {
		return nil, errors.New("qwen: response has no output.audio.url")
	}
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, audioURL, nil)
	if err != nil {
		return nil, errors.New("qwen: audio download request could not be built")
	}
	dlResp, err := q.httpClient().Do(dlReq)
	if err != nil {
		return nil, fmt.Errorf("qwen: audio download failed: %v", transportCause(err))
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qwen: audio download: HTTP %d", dlResp.StatusCode)
	}
	audio, err := io.ReadAll(dlResp.Body)
	if err != nil {
		return nil, errors.New("qwen: audio download failed")
	}
	return audio, nil
}

func (q *QwenEngine) httpClient() *http.Client {
	if q.client != nil {
		return q.client
	}
	return http.DefaultClient
}

// transportCause drops the *url.Error wrapper, whose message names the URL.
func transportCause(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
