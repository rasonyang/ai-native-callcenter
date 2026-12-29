// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"testing"
)

// A release tag never moves, so every service of the release overlay must skip
// the registry when its image is on the host: a plain `docker compose pull`
// then works during a rollback with the registry out of reach.
func TestReleaseOverlayPullsOnlyMissingImages(t *testing.T) {
	b, err := os.ReadFile("../../deploy/compose.release.yml.in")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, svc := range []string{"aicc", "freeswitch"} {
		re := regexp.MustCompile(`(?ms)^  ` + svc + `:\n(.*?)(?:^  \S|\z)`)
		m := re.FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("service %s not found in the release overlay", svc)
		}
		if !regexp.MustCompile(`(?m)^    pull_policy: missing$`).MatchString(m[1]) {
			t.Errorf("service %s lacks pull_policy: missing", svc)
		}
	}
}
