// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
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
