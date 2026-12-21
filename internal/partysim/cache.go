// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultCacheDir is the audio cache directory: aicc-partysim under the user's
// cache directory.
func DefaultCacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "aicc-partysim"), nil
}

// CacheFileName is the name of one rendered text's file in the cache: the
// SHA-256 of engine, model, voice, language and text.
func CacheFileName(engine, model, voice, language, text string) string {
	h := sha256.New()
	for _, field := range []string{engine, model, voice, language, text} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)) + ".wav"
}

// EngineFor returns the first engine that renders language, with the voice it
// resolved (the engine's default when voice is empty).
func EngineFor(engines []Engine, language, voice string) (Engine, string, bool) {
	for _, engine := range engines {
		if resolved, ok := engine.Voice(language, voice); ok {
			return engine, resolved, true
		}
	}
	return nil, "", false
}

// TextAudioPath resolves the engine and voice for a text turn and returns the
// cache path its rendered audio has. An error says no engine renders the
// language.
func TextAudioPath(engines []Engine, cacheDir, language, voice, text string) (path, resolvedVoice string, err error) {
	engine, resolved, ok := EngineFor(engines, language, voice)
	if !ok {
		return "", "", fmt.Errorf("no speech synthesis engine renders language %q", language)
	}
	name := CacheFileName(engine.Name(), engine.Model(), resolved, language, text)
	return filepath.Join(cacheDir, name), resolved, nil
}
