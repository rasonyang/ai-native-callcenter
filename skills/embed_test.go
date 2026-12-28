// SPDX-License-Identifier: Apache-2.0

package skills

import (
	"strings"
	"testing"
)

// Check the instructions shipped by aicc skill without starting a deployment.
func TestAICCDeploymentGuidance(t *testing.T) {
	skill := string(AICC)
	t.Run("API base settings", func(t *testing.T) {
		text := strings.Join(strings.Fields(skill), " ")
		for _, want := range []string{
			"grep '^HTTP_BIND=' .env",
			"grep '^HTTP_PORT=' .env",
			"unset, empty or `0.0.0.0`",
			"use `127.0.0.1`",
			"use that address even on the host itself",
			"default 8080",
			"API_BASE=http://192.0.2.11:8080/api/v1",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("API base guidance is missing %q", want)
			}
		}
	})
	t.Run("contract commands", func(t *testing.T) {
		_, contract, ok := strings.Cut(skill, "## Look an operation up in the contract\n")
		if !ok {
			t.Fatal("missing contract lookup section")
		}
		contract, _, _ = strings.Cut(contract, "\n## ")
		if !strings.Contains(contract, "API_BASE=") {
			t.Error("contract commands must explain how to set API_BASE first")
		}
		var commands int
		for _, line := range strings.Split(contract, "\n") {
			if strings.HasPrefix(line, "curl ") {
				commands++
				if !strings.Contains(line, `curl -fsS "$API_BASE/openapi.json"`) {
					t.Errorf("contract command does not use the resolved API base: %s", line)
				}
			}
		}
		if commands != 2 {
			t.Errorf("got %d contract commands, want both lookup examples", commands)
		}
	})
	t.Run("container inputs", func(t *testing.T) {
		text := strings.Join(strings.Fields(skill), " ")
		for _, want := range []string{"no shell or `rm`", "files copied to `/tmp` can stay until the container is recreated"} {
			if !strings.Contains(text, want) {
				t.Errorf("container input guidance is missing %q", want)
			}
		}
	})
}
