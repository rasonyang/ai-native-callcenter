// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// subcommandNames is written out here rather than read from the table, so a
// subcommand that drops out of the table or of the printed list fails.
var subcommandNames = []string{
	"useradd", "passwd", "apikey", "flowadd", "flowsim",
	"transcribe-recordings", "doctor", "skill", "version",
}

func TestNoArgumentAsksForTheServer(t *testing.T) {
	var stdout, stderr bytes.Buffer
	isServer, err := dispatch(nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !isServer {
		t.Fatal("no argument did not ask for the server")
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("printed stdout %q, stderr %q; want nothing", stdout.String(), stderr.String())
	}
}

func TestHelpListsEverySubcommand(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			isServer, err := dispatch([]string{arg}, &stdout, &stderr)
			if err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if isServer {
				t.Fatal("asked for the server")
			}
			for _, name := range subcommandNames {
				if !strings.Contains(stdout.String(), "\n  "+name+" ") {
					t.Errorf("the list does not hold %q:\n%s", name, stdout.String())
				}
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}
		})
	}
}

func TestUnknownSubcommandIsRefusedBeforeConfiguration(t *testing.T) {
	// config.Load reads .env from the working directory into the environment,
	// so this variable appears if anything loads the configuration.
	const marker = "AICC_TEST_DOTENV_WAS_LOADED"
	t.Setenv(marker, "")
	if err := os.Unsetenv(marker); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(marker+"=yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	var help bytes.Buffer
	printCommands(&help)

	for _, arg := range []string{"doctr", "testcall", "-wait", ""} {
		t.Run(strconv.Quote(arg), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			isServer, err := dispatch([]string{arg}, &stdout, &stderr)
			if isServer {
				t.Fatal("asked for the server")
			}
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(arg)) {
				t.Errorf("error = %v, want one that names %q", err, arg)
			}
			if stderr.String() != help.String() {
				t.Errorf("stderr = %q, want the list of subcommands", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", stdout.String())
			}
			if _, isLoaded := os.LookupEnv(marker); isLoaded {
				t.Error("the configuration was loaded")
			}
		})
	}
}

func TestVersionSpellingsPrintTheVersion(t *testing.T) {
	for _, arg := range []string{"version", "-version", "--version"} {
		t.Run(arg, func(t *testing.T) {
			output, err := runWithStdin(t, os.DevNull, arg)
			if err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if !strings.HasPrefix(output, "aicc "+describeVersion()+" ") {
				t.Errorf("output = %q, want the version line", output)
			}
		})
	}
}

// TestStrayArgumentIsRefusedBeforeConfiguration also runs each line without the
// stray argument, as a control: it gets past the check.
func TestStrayArgumentIsRefusedBeforeConfiguration(t *testing.T) {
	const marker = "AICC_TEST_DOTENV_WAS_LOADED"
	const scenario = "silence at the greeting closes the call"
	seed, err := filepath.Abs("../../internal/seed")
	if err != nil {
		t.Fatal(err)
	}
	flowFile := filepath.Join(seed, "flows", "plan_change.json")
	scenarioFile := filepath.Join(seed, "scenarios", "plan_change.json")

	// run also reports whether the configuration was loaded. Loading always
	// fails, so that no command goes on to a database, a switch or a provider.
	run := func(t *testing.T, args []string) (output string, isLoaded bool, err error) {
		t.Setenv("AICC_TIME_ZONE", "not a time zone")
		t.Setenv(marker, "")
		if err := os.Unsetenv(marker); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(marker+"=yes\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		output, err = runWithStdin(t, os.DevNull, args...)
		_, isLoaded = os.LookupEnv(marker)
		return output, isLoaded, err
	}

	cases := []struct {
		name   string
		before []string
		stray  string
		after  []string
	}{
		{"transcribe-recordings", []string{"transcribe-recordings", "-run"}, "false", []string{"-limit", "1"}},
		{"flowadd", []string{"flowadd", "-file", flowFile}, "extra", []string{"-did", "95001"}},
		{"doctor", []string{"doctor"}, "extra", []string{"-skip-provider"}},
		{"flowsim before a required flag", []string{"flowsim", "-flow", flowFile}, "extra", []string{"-scenario", scenarioFile}},
		{"flowsim after the required flags", []string{"flowsim", "-flow", flowFile, "-scenario", scenarioFile}, "extra", []string{"-only", scenario}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			output, isLoaded, err := run(t, slices.Concat(c.before, []string{c.stray}, c.after))
			if err == nil || !strings.Contains(err.Error(), "unexpected argument "+strconv.Quote(c.stray)) {
				t.Errorf("error = %v, want one that names %q", err, c.stray)
			}
			if err != nil && strings.Contains(err.Error(), "-password-stdin") {
				t.Errorf("error = %v, want nothing about -password-stdin", err)
			}
			if output != "" {
				t.Errorf("output = %q, want nothing", output)
			}
			if isLoaded {
				t.Error("the configuration was loaded")
			}
		})
		t.Run(c.name+"/control", func(t *testing.T) {
			output, isLoaded, err := run(t, slices.Concat(c.before, c.after))
			if c.before[0] == "flowsim" {
				if err != nil || !strings.Contains(output, "PASS  "+scenario) {
					t.Errorf("error = %v, output = %q; want the scenarios run", err, output)
				}
				return
			}
			if !isLoaded || err == nil || !strings.HasPrefix(err.Error(), "load config:") {
				t.Errorf("error = %v, configuration loaded = %t; want the refusal of the configuration", err, isLoaded)
			}
		})
	}

	t.Run("flowadd before the flow file is read", func(t *testing.T) {
		_, _, err := run(t, []string{"flowadd", "-file", "missing.json", "extra"})
		if err == nil || !strings.Contains(err.Error(), `unexpected argument "extra"`) {
			t.Errorf("error = %v, want one that names \"extra\"", err)
		}
	})
}
