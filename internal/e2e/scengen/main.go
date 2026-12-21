// SPDX-License-Identifier: Apache-2.0

// Command scengen writes the merged two-instance scenario for #982: the
// deterministic 5,000-number generator in internal/e2e, merged with
// deploy/e2e/scenario.json so the smoke numbers still answer.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/rasonyang/ai-native-callcenter/internal/e2e"
)

func main() {
	base := flag.String("base", "", "the plain scenario.json to merge")
	out := flag.String("out", "", "where to write the merged scenario")
	flag.Parse()
	if *base == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: scengen -base scenario.json -out merged.json")
		os.Exit(2)
	}
	if err := e2e.WriteMultiCampaignScenario(*base, *out); err != nil {
		fmt.Fprintln(os.Stderr, "scengen:", err)
		os.Exit(1)
	}
}
