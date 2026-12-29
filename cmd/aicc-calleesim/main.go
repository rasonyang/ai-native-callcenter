// SPDX-License-Identifier: Apache-2.0

// Command aicc-calleesim plays the called party of outbound calls: a SIP UAS
// that answers as a scenario file says, and records every dialog.
//
//	aicc-calleesim -listen 192.168.31.55:5080 -scenario callees.json -out report.json
//
// The record is served as JSON at /report on -http while it runs, and written
// to -out on exit. A run with an unexpected dialog (a number the scenario does
// not know) exits 1. Like aicc-loadgen it is built from the repository and is
// not shipped in a release.
//
// With -called-prefix the numbers are the dialled numbers without it: the
// prefix a trunk's gateway adds to the Request-URI user is removed before the
// lookup, the record keeps the dialled number, and an INVITE that lacks the
// prefix gets 404 like an unknown number.
//
// A scenario keys a list of behaviours by the dialled number. Attempt n on a
// number uses entry n; attempts past the end use the last entry. A number not
// listed gets 404 and fails the run.
//
//	{"numbers": {
//	  "13800000001": [
//	    {"finalStatus": 486},
//	    {"provisionals": [{"status": 180}, {"status": 183, "atMs": 200, "earlyMedia": true}],
//	     "finalAfterMs": 3000, "byeAfterMs": 5000, "uplink": {"kind": "TONE"}}
//	  ]
//	}}
//
// A behaviour with a challenge authenticates the caller as a carrier does:
//
//	{"challenge": {"status": 401, "username": "trunk", "password": "x"}, "finalAfterMs": 300}
//
// answers the first INVITE with a 401 (or a 407) and its challenge header, and
// plays the behaviour to the INVITE that comes back with the right digest. Any
// other gets refusalStatus, or the same status again when it is not set.
//
// Uplink kinds are SILENCE (the default), TONE, WAV (8 kHz mono 16-bit PCM,
// played once), BURSTS and TURNS (a conversation of turns that follow what
// was heard, each a tone, a WAV file, synthesised text or a hang-up).
//
// A behaviour with isDownlinkKept keeps the dialog's received audio as one
// 8 kHz mono 16-bit WAV in the directory of the -out file, named on the
// dialog record as downlinkAudioFile once the file is complete; -out is then
// required when the scenario asks for it.
//
//	aicc-calleesim render -scenario callees.json [-audio dir]
//
// renders every text turn the audio cache lacks into an 8 kHz mono 16-bit
// WAV, then reports how many it rendered and how many were already cached.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "render" {
		os.Exit(runRender(os.Args[2:]))
	}
	runSimulator()
}

func runRender(args []string) int {
	flags := flag.NewFlagSet("render", flag.ExitOnError)
	scenarioPath := flags.String("scenario", "", "scenario file (JSON)")
	audioDir := flags.String("audio", "", "speech audio cache directory; empty uses aicc-partysim under the user's cache directory")
	_ = flags.Parse(args)
	if *scenarioPath == "" {
		fmt.Fprintln(os.Stderr, "aicc-calleesim render: -scenario is required")
		return 2
	}
	scenario, err := calleesim.LoadScenario(*scenarioPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "aicc-calleesim render:", err)
		return 2
	}
	dir := *audioDir
	if dir == "" {
		dir, err = partysim.DefaultCacheDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "aicc-calleesim render:", err)
			return 2
		}
	}
	host := ""
	if raw := os.Getenv("AICC_PROVIDER_ENDPOINT"); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			host = "https://" + u.Host
		}
	}
	engines := []partysim.Engine{partysim.NewQwen(partysim.QwenConfig{BaseURL: host, Key: os.Getenv("ALIYUN_API_KEY")})}
	numbers := make([]string, 0, len(scenario.Numbers))
	for number := range scenario.Numbers {
		numbers = append(numbers, number)
	}
	sort.Strings(numbers)
	var texts []partysim.Text
	for _, number := range numbers {
		for _, behaviour := range scenario.Numbers[number] {
			for _, turn := range behaviour.Uplink.Turns {
				if turn.Text != "" {
					texts = append(texts, partysim.Text{Text: turn.Text, Language: turn.Language, Voice: turn.Voice})
				}
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := partysim.Render(ctx, engines, dir, texts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "aicc-calleesim render:", err)
		return 1
	}
	fmt.Printf("rendered %d, already cached %d\n", res.Rendered, res.Cached)
	return 0
}

func runSimulator() {
	listen := flag.String("listen", "0.0.0.0:5080", "SIP UDP address to bind")
	advertise := flag.String("advertise", "", "IP to put in Contact and SDP; default is the bound host or the route to the caller")
	scenarioPath := flag.String("scenario", "", "scenario file (JSON)")
	httpAddr := flag.String("http", "127.0.0.1:8771", "address of the JSON report endpoint; empty disables it")
	out := flag.String("out", "", "file to write the report to on exit")
	rtpMin := flag.Int("rtp-min", 0, "lowest RTP port; 0 lets the system choose")
	rtpMax := flag.Int("rtp-max", 0, "highest RTP port")
	calledPrefix := flag.String("called-prefix", "", "string the gateway puts before the number in the Request-URI user (destination-prefix); it is removed before the scenario lookup, and an INVITE without it is unexpected; empty expects none")
	audioDir := flag.String("audio", "", "speech audio cache directory; empty uses aicc-partysim under the user's cache directory")
	flag.Parse()

	if *scenarioPath == "" {
		fmt.Fprintln(os.Stderr, "aicc-calleesim: -scenario is required")
		os.Exit(2)
	}
	scenario, err := calleesim.LoadScenario(*scenarioPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "aicc-calleesim:", err)
		os.Exit(2)
	}
	if *rtpMin > 0 && *rtpMax < *rtpMin {
		fmt.Fprintln(os.Stderr, "aicc-calleesim: -rtp-max must be at least -rtp-min")
		os.Exit(2)
	}

	outDir := ""
	if *out != "" {
		outDir = filepath.Dir(*out)
	}
	sim, err := calleesim.New(calleesim.Config{
		Addr: *listen, Advertise: *advertise, Scenario: scenario,
		RTPPortMin: *rtpMin, RTPPortMax: *rtpMax, CalledPrefix: *calledPrefix, AudioDir: *audioDir, OutDir: outDir, Log: slog.Default(),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "aicc-calleesim:", err)
		os.Exit(2)
	}
	fmt.Printf("callee simulator on %s, %d numbers\n", sim.Addr(), len(scenario.Numbers))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *httpAddr != "" {
		listener, err := net.Listen("tcp", *httpAddr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "aicc-calleesim:", err)
			os.Exit(2)
		}
		server := &http.Server{Handler: sim.Handler(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintln(os.Stderr, "aicc-calleesim: report endpoint:", err)
			}
		}()
		defer server.Close()
		fmt.Printf("report at http://%s/report\n", listener.Addr())
	}

	if err := sim.Serve(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "aicc-calleesim:", err)
	}

	report := sim.Report()
	if *out != "" {
		if err := report.WriteFile(*out); err != nil {
			fmt.Fprintln(os.Stderr, "aicc-calleesim: write report:", err)
			os.Exit(1)
		}
	}
	fmt.Printf("%d dialogs, %d unexpected\n", len(report.Dialogs), report.UnexpectedCount)
	if report.Failed {
		os.Exit(1)
	}
}
