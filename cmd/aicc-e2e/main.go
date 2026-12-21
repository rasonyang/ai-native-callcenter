// SPDX-License-Identifier: Apache-2.0

// Command aicc-e2e drives the end-to-end environment of deploy/e2e.
//
//	aicc-e2e guard -compose-config resolved.json
//	aicc-e2e smoke -api http://10.1.2.10:8080 -compose-config /run/compose.json ...
//	aicc-e2e hear -record report.json -call '<callId>' -language zh -line '<text>'
//	aicc-e2e hear -wav kept.wav -language en -line '<text>' -out heard.json
//
// guard checks a resolved compose configuration (docker compose config
// --format json) and refuses one that is not the isolated environment. smoke
// runs inside the environment's network: it repeats the guard, checks the
// switch's gateways, places one AI outbound call through the public API and
// checks what the callee simulator and the call ledger saw. hear recognises
// what a simulated party heard in a dialog's kept WAV (or any 8 kHz mono
// 16-bit WAV) after the call, one request per stretch, and judges the given
// lines against the text. See deploy/e2e/README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/e2e"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	switch os.Args[1] {
	case "guard":
		err = guard(os.Args[2:])
	case "smoke":
		err = smoke(ctx, os.Args[2:])
	case "hear":
		err = hear(ctx, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "aicc-e2e:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: aicc-e2e guard|smoke|hear [flags]")
	os.Exit(2)
}

// linesFlag collects the repeatable -line values of hear.
type linesFlag []string

func (l *linesFlag) String() string { return strings.Join(*l, "; ") }

func (l *linesFlag) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// hear recognises what a simulated party heard in one dialog's kept WAV, or
// in any 8 kHz mono 16-bit WAV, after the call. It uses the product's batch
// recogniser and the environment's provider host and key, and never prints the
// key, the endpoint or a URL.
func hear(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hear", flag.ExitOnError)
	var opts e2e.HearOptions
	fs.StringVar(&opts.RecordPath, "record", "", "saved simulator report (JSON) holding the dialog")
	fs.StringVar(&opts.CallID, "call", "", "the dialog's callId in the record")
	fs.StringVar(&opts.WAVPath, "wav", "", "an 8 kHz mono 16-bit WAV whose runs are measured by the simulator's rule")
	fs.StringVar(&opts.Language, "language", "", "language hint for the recogniser (required)")
	lines := linesFlag{}
	fs.Var(&lines, "line", "a line to judge the heard text against; repeatable")
	fs.StringVar(&opts.OutPath, "out", "", "file to write the same result to as JSON")
	_ = fs.Parse(args)
	opts.Lines = lines
	if opts.Language == "" {
		return fmt.Errorf("-language is required")
	}
	key := os.Getenv("ALIYUN_API_KEY")
	if key == "" {
		return fmt.Errorf("hear needs ALIYUN_API_KEY")
	}
	endpoint, host, err := hearEndpoint()
	if err != nil {
		return err
	}
	rec, err := transcribe.NewDashScopeBatch(endpoint, key, transcribe.DefaultBatchModel, nil)
	if err != nil {
		return fmt.Errorf("hear: cannot build the batch recogniser")
	}
	if err := e2e.Hear(ctx, opts, rec, os.Stdout); err != nil {
		return redactHearError(err, key, endpoint, host)
	}
	return nil
}

// hearEndpoint builds the batch recognition endpoint from the host of
// AICC_PROVIDER_ENDPOINT, as aicc-calleesim render takes it.
func hearEndpoint() (endpoint, host string, err error) {
	raw := os.Getenv("AICC_PROVIDER_ENDPOINT")
	if raw == "" {
		return "", "", fmt.Errorf("hear needs AICC_PROVIDER_ENDPOINT")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("hear: AICC_PROVIDER_ENDPOINT has no host")
	}
	host = u.Host
	return "https://" + host + "/api/v1/services/aigc/multimodal-generation/generation", host, nil
}

var urlPattern = regexp.MustCompile(`https?://[^\s"']+`)

// redactHearError removes the key, the endpoint, its host and any URL from an
// error hear returns.
func redactHearError(err error, key, endpoint, host string) error {
	s := err.Error()
	for _, secret := range []string{key, endpoint, host} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "<redacted>")
		}
	}
	s = urlPattern.ReplaceAllString(s, "<url>")
	return errors.New(s)
}

func guard(args []string) error {
	fs := flag.NewFlagSet("guard", flag.ExitOnError)
	path := fs.String("compose-config", "", "resolved compose configuration (JSON)")
	_ = fs.Parse(args)
	if *path == "" {
		return fmt.Errorf("-compose-config is required")
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	if err := e2e.CheckComposeConfig(data); err != nil {
		return err
	}
	fmt.Println("compose configuration is the isolated environment")
	return nil
}

func smoke(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("smoke", flag.ExitOnError)
	var cfg e2e.SmokeConfig
	fs.StringVar(&cfg.API, "api", "", "application REST base, e.g. http://10.1.2.10:8080")
	fs.StringVar(&cfg.ReadyURL, "ready", "", "application readiness URL")
	fs.StringVar(&cfg.CalleeSim, "calleesim", "", "callee simulator report base, e.g. http://10.1.2.13:8771")
	fs.StringVar(&cfg.ESLAddr, "esl", "", "switch event socket address")
	fs.StringVar(&cfg.ESLPassword, "esl-password", os.Getenv("ESL_PASSWORD"), "event socket password")
	fs.StringVar(&cfg.ComposeConfig, "compose-config", "", "resolved compose configuration (JSON)")
	fs.StringVar(&cfg.Username, "username", "", "administrator login")
	fs.StringVar(&cfg.Password, "password", os.Getenv("E2E_PASSWORD"), "administrator password")
	fs.StringVar(&cfg.FlowFile, "flow", "", "flow spec file")
	fs.StringVar(&cfg.DID, "did", "", "the DID the call goes out from (default: a random one)")
	fs.StringVar(&cfg.To, "to", "", "the number the simulator answers")
	fs.StringVar(&cfg.CalledPrefix, "called-prefix", os.Getenv("E2E_CALLED_PREFIX"), "the gateway's destination-prefix, which must reach the wire and no record")
	fs.StringVar(&cfg.OutDir, "out", "", "run directory")
	fs.DurationVar(&cfg.Wait, "wait", 90*time.Second, "bound for each wait")
	_ = fs.Parse(args)
	for name, v := range map[string]string{"api": cfg.API, "ready": cfg.ReadyURL, "calleesim": cfg.CalleeSim,
		"esl": cfg.ESLAddr, "compose-config": cfg.ComposeConfig, "username": cfg.Username, "password": cfg.Password,
		"flow": cfg.FlowFile, "to": cfg.To, "called-prefix": cfg.CalledPrefix, "out": cfg.OutDir} {
		if v == "" {
			return fmt.Errorf("-%s is required", name)
		}
	}
	return e2e.Smoke(ctx, cfg)
}
