// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"testing"
)

var (
	serviceRe   = regexp.MustCompile(`(?m)^  ([a-z][a-z0-9-]*):\n((?:(?:    [^\n]*)?\n)*)`)
	imageRe     = regexp.MustCompile(`(?m)^    image: `)
	pullMissing = regexp.MustCompile(`(?m)^    pull_policy: missing$`)
)

// services maps each service of a compose file to its body.
func services(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range serviceRe.FindAllStringSubmatch(string(b), -1) {
		out[m[1]] += m[2]
	}
	return out
}

// Every service that names an image must skip the registry when the image is on
// the host, so a plain `docker compose pull` of a release works during a rollback
// with the registry out of reach. The release overlay or the service's own file
// may say so. `make stack-config` checks the same on each rendered config.
func TestReleasePullsOnlyMissingImages(t *testing.T) {
	release := services(t, "../../deploy/compose.release.yml.in")
	checked := 0
	for _, file := range []string{"../../deploy/docker-compose.yml", "../../deploy/compose.macos.yml"} {
		for name, body := range services(t, file) {
			if !imageRe.MatchString(body) {
				continue
			}
			checked++
			if !pullMissing.MatchString(body) && !pullMissing.MatchString(release[name]) {
				t.Errorf("%s in %s lacks pull_policy: missing", name, file)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("found %d services with an image, want at least 5: the parser no longer reads the compose files", checked)
	}
}
