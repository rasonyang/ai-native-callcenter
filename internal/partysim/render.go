// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Text is one text turn to render.
type Text struct {
	Text     string
	Language string
	Voice    string
}

// RenderResult is how many texts a render wrote and how many the cache
// already held.
type RenderResult struct {
	Rendered int
	Cached   int
}

// DefaultEngines returns the engines built into this package: their names,
// models and voices resolve cache paths; they reach the network only when
// configured and asked to synthesize.
func DefaultEngines() []Engine {
	return []Engine{NewQwen(QwenConfig{})}
}

// Render renders every distinct text the cache lacks and writes it as an
// 8 kHz mono 16-bit WAV. A text in a language no engine renders is an error
// that names the language.
func Render(ctx context.Context, engines []Engine, cacheDir string, texts []Text) (RenderResult, error) {
	type task struct {
		engine      Engine
		text        Text
		voice, path string
	}
	var tasks []task
	seen := map[string]bool{}
	for _, text := range texts {
		engine, voice, ok := EngineFor(engines, text.Language, text.Voice)
		if !ok {
			return RenderResult{}, fmt.Errorf("no speech synthesis engine renders language %q", text.Language)
		}
		path := filepath.Join(cacheDir, CacheFileName(engine.Name(), engine.Model(), voice, text.Language, text.Text))
		if seen[path] {
			continue
		}
		seen[path] = true
		tasks = append(tasks, task{engine: engine, text: text, voice: voice, path: path})
	}

	var res RenderResult
	for _, tk := range tasks {
		if _, err := os.Stat(tk.path); err == nil {
			res.Cached++
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		wav, err := tk.engine.Synthesize(ctx, tk.text.Text, tk.text.Language, tk.voice)
		if err != nil {
			return res, err
		}
		out, err := convertTo8k(wav)
		if err != nil {
			return res, fmt.Errorf("text %q: %w", tk.text.Text, err)
		}
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return res, err
		}
		if err := os.WriteFile(tk.path, out, 0o644); err != nil {
			return res, err
		}
		res.Rendered++
	}
	return res, nil
}
