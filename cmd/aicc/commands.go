// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"io"
)

// commands holds every subcommand. The dispatch and the printed list both read
// it, so they cannot drift apart.
var commands = []struct {
	name    string
	summary string
	run     func(args []string) error
}{
	{"useradd", "create a login", runUserAdd},
	{"passwd", "set the password of a login", runPasswd},
	{"apikey", "create an API key", runAPIKey},
	{"flowadd", "publish a flow file, optionally on a number", runFlowAdd},
	{"flowsim", "run the scenarios of a flow without a database or a switch", runFlowSim},
	{"transcribe-recordings", "plan or run the transcription of existing recordings", runTranscribeRecordings},
	{"doctor", "check this deployment", runDoctor},
	{"skill", "print the agent skill of this build", runSkill},
	{"version", "print the version of this build", runVersion},
}

// dispatch decides what the arguments ask for and, unless that is the server,
// does it. Only no argument at all asks for the server: anything it does not
// know is refused here, before any configuration is loaded.
func dispatch(args []string, stdout, stderr io.Writer) (isServer bool, err error) {
	if len(args) == 0 {
		return true, nil
	}
	name := args[0]
	switch name {
	case "help", "-h", "--help":
		printCommands(stdout)
		return false, nil
	case "-version", "--version":
		name = "version"
	}
	for _, c := range commands {
		if c.name == name {
			return false, c.run(args[1:])
		}
	}
	printCommands(stderr)
	return false, fmt.Errorf("unknown subcommand %q", name)
}

func printCommands(w io.Writer) {
	fmt.Fprintln(w, "usage: aicc [subcommand] [flags]")
	fmt.Fprintln(w, "With no subcommand, aicc runs the server. The subcommands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-22s %s\n", c.name, c.summary)
	}
}

// refuseStrayArgument refuses, by name, an argument that belongs to no flag.
// Parsing stops at it, so every flag after it would be ignored. A command that
// takes a password uses refuseArguments, which does not repeat the argument.
func refuseStrayArgument(fs *flag.FlagSet) error {
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q that belongs to no flag", fs.Arg(0))
	}
	return nil
}
