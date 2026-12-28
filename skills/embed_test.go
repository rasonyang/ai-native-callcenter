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
		blocks := strings.Split(contract, "```sh\n")[1:]
		if len(blocks) != 2 {
			t.Fatalf("got %d shell blocks, want both lookup examples", len(blocks))
		}
		for i, fenced := range blocks {
			block, _, ok := strings.Cut(fenced, "\n```")
			if !ok {
				t.Fatalf("contract block %d is not closed", i+1)
			}
			assignment, command, _ := strings.Cut(block, "\n")
			if assignment != "API_BASE=http://127.0.0.1:8080/api/v1" {
				t.Errorf("contract block %d must set its own default API_BASE on the first line", i+1)
			}
			if !strings.HasPrefix(command, `curl -fsS "$API_BASE/openapi.json"`) {
				t.Errorf("contract block %d must use its API_BASE in the lookup command", i+1)
			}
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
