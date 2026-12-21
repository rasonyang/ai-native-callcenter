// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestQwenVoice(t *testing.T) {
	q := NewQwen(QwenConfig{})
	if got, ok := q.Voice("zh", ""); !ok || got != "Cherry" {
		t.Errorf("zh default voice = %q, %v; want Cherry, true", got, ok)
	}
	if got, ok := q.Voice("zh", "Serena"); !ok || got != "Serena" {
		t.Errorf("zh Serena = %q, %v; want Serena, true", got, ok)
	}
	if _, ok := q.Voice("en", ""); ok {
		t.Error("qwen accepted en")
	}
}

func TestQwenRequestAndConversion(t *testing.T) {
	const key = "test-key-853-secret"
	var (
		mu                                          sync.Mutex
		gotMethod, gotPath, gotAuth, gotContentType string
		gotBody                                     []byte
		downloadAuth                                string
	)
	const text = "不需要，谢谢。"
	audioSamples := make([]int16, 4800) // 0.2 s at 24 kHz
	audioWAV := testWAV(audioSamples, 24000)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/services/aigc/multimodal-generation/generation":
			gotMethod, gotPath = r.Method, r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotContentType = r.Header.Get("Content-Type")
			gotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"output":{"audio":{"url":"%s/audio.wav","expires_at":1797842385,"id":"a1","data":""},"finish_reason":"stop"},"request_id":"req1","usage":{"characters":7}}`, srv.URL)
		case "/audio.wav":
			downloadAuth = r.Header.Get("Authorization")
			w.Write(audioWAV)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	eng := NewQwen(QwenConfig{BaseURL: srv.URL, Key: key})
	res, err := Render(context.Background(), []Engine{eng}, dir, []Text{{Text: text, Language: "zh", Voice: "Cherry"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 || res.Cached != 0 {
		t.Fatalf("render = %+v, want 1 rendered", res)
	}

	mu.Lock()
	method, path, auth, contentType, body, dlAuth := gotMethod, gotPath, gotAuth, gotContentType, gotBody, downloadAuth
	mu.Unlock()
	if method != http.MethodPost || path != "/api/v1/services/aigc/multimodal-generation/generation" {
		t.Errorf("request = %s %s, want POST /api/v1/services/aigc/multimodal-generation/generation", method, path)
	}
	if auth != "Bearer "+key {
		t.Errorf("Authorization = %q, want Bearer <key>", auth)
	}
	if contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", contentType)
	}
	var sent map[string]any
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("request body is not JSON: %v (%s)", err, body)
	}
	want := map[string]any{
		"model": "qwen3-tts-flash",
		"input": map[string]any{
			"text":          text,
			"voice":         "Cherry",
			"language_type": "Chinese",
		},
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("request body = %#v, want %#v", sent, want)
	}
	if dlAuth != "" {
		t.Errorf("the download carried Authorization %q; the signed URL needs no key", dlAuth)
	}

	out, err := os.ReadFile(filepath.Join(dir, CacheFileName("qwen", "qwen3-tts-flash", "Cherry", "zh", text)))
	if err != nil {
		t.Fatal(err)
	}
	samples, rate, err := readWAVSamples(out)
	if err != nil {
		t.Fatalf("written WAV does not load: %v", err)
	}
	if rate != 8000 {
		t.Errorf("written WAV rate = %d Hz, want 8000", rate)
	}
	if len(samples) != len(audioSamples)/3 {
		t.Errorf("written WAV has %d samples, want %d (the 24 kHz answer converted to 8 kHz)", len(samples), len(audioSamples)/3)
	}
}

func TestQwenErrorCarriesTheVendorCodeAndNeverTheKey(t *testing.T) {
	const key = "sk-secret-853-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"code":"InvalidApiKey","message":"Invalid API-key provided.","request_id":"req1"}`)
	}))
	defer srv.Close()
	eng := NewQwen(QwenConfig{BaseURL: srv.URL, Key: key})
	_, err := Render(context.Background(), []Engine{eng}, t.TempDir(), []Text{{Text: "喂？", Language: "zh"}})
	if err == nil {
		t.Fatal("an error answer was accepted")
	}
	if !strings.Contains(err.Error(), "InvalidApiKey") {
		t.Errorf("error %q does not carry the vendor's code InvalidApiKey", err.Error())
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("error %q carries the key", err.Error())
	}
}
