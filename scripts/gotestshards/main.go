// SPDX-License-Identifier: Apache-2.0

// Command gotestshards splits the module's Go packages into the shards the ci
// workflow runs as parallel jobs (#755).
//
//	gotestshards NAME            print the packages of shard NAME, one per line
//	gotestshards -names          print the shard names
//	gotestshards -check [-expect a,b,c]
//	                             fail unless the shards together hold exactly
//	                             the packages of `go list ./...`, each once;
//	                             with -expect, also unless the shards are
//	                             exactly those names (the workflow's matrix)
//
// Packages come from `go list ./...` in the current directory, or, with
// -packages FILE ("-" is standard input), from a list of import paths.
//
// The named shards below hold the packages that take long enough to want a job
// of their own; the last shard holds every package they do not name, so a new
// package is tested without anyone editing the workflow. A name matches one
// package exactly, never its sub-packages, and must be a package of the
// module: a name that matches nothing (a renamed or removed package) fails the
// check instead of quietly emptying a shard.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// shard is one job's packages, as paths relative to the module root.
type shard struct {
	name     string
	packages []string
	// rest: the shard holds whatever no other shard names.
	rest bool
}

// shards balances the jobs by measured time (the go job of #774: dialer 380 s,
// httpapi 172 s, store 168 s, aicall 131 s, provider 99 s, echoprobe 96 s) and
// by what needs the database. The dialer's in-memory simulations run in
// parallel subtests, so that shard is far shorter than the package's old time.
// Move a package between the lists when the job summaries show one shard
// slower than the others by a wide margin.
var shards = []shard{
	{name: "dialer", packages: []string{"internal/dialer"}},
	{name: "database", packages: []string{"internal/store", "internal/httpapi", "internal/seed"}},
	{name: "rest", rest: true},
}

func main() {
	names := flag.Bool("names", false, "print the shard names")
	check := flag.Bool("check", false, "check that the shards partition the packages")
	expect := flag.String("expect", "", "with -check: the comma-separated shard names the workflow runs")
	list := flag.String("packages", "", "read the import paths from this file (- for standard input) instead of running go list ./...")
	flag.Parse()

	if *names {
		for _, s := range shards {
			fmt.Println(s.name)
		}
		return
	}

	module, pkgs, err := load(*list)
	if err != nil {
		fatal(err)
	}
	if *check {
		var want []string
		if *expect != "" {
			want = strings.Split(*expect, ",")
		}
		if problems := Check(shards, module, pkgs, want); len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintln(os.Stderr, "gotestshards:", p)
			}
			os.Exit(1)
		}
		for _, s := range shards {
			fmt.Printf("%s: %d packages\n", s.name, len(Assign(s, shards, module, pkgs)))
		}
		fmt.Printf("%d packages in %d shards, each exactly once\n", len(pkgs), len(shards))
		return
	}

	if flag.NArg() != 1 {
		fatal(fmt.Errorf("usage: gotestshards NAME | -names | -check [-expect a,b]"))
	}
	for _, s := range shards {
		if s.name == flag.Arg(0) {
			for _, p := range Assign(s, shards, module, pkgs) {
				fmt.Println(p)
			}
			return
		}
	}
	fatal(fmt.Errorf("unknown shard %q; the shards are %s", flag.Arg(0), strings.Join(shardNames(shards), ", ")))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "gotestshards:", err)
	os.Exit(1)
}

func shardNames(all []shard) []string {
	out := make([]string, len(all))
	for i, s := range all {
		out[i] = s.name
	}
	return out
}

// load returns the module path and the import paths of its packages.
func load(file string) (module string, pkgs []string, err error) {
	var r io.Reader
	switch file {
	case "":
		// From the module's root, wherever the command runs (its test runs in
		// its own directory).
		out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
		if err != nil {
			return "", nil, fmt.Errorf("go list -m: %w", err)
		}
		list := exec.Command("go", "list", "./...")
		list.Dir = strings.TrimSpace(string(out))
		out, err = list.Output()
		if err != nil {
			return "", nil, fmt.Errorf("go list ./...: %w", err)
		}
		r = strings.NewReader(string(out))
	case "-":
		r = os.Stdin
	default:
		f, err := os.Open(file)
		if err != nil {
			return "", nil, err
		}
		defer f.Close()
		r = f
	}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			pkgs = append(pkgs, line)
		}
	}
	if err := sc.Err(); err != nil {
		return "", nil, err
	}
	if len(pkgs) == 0 {
		return "", nil, fmt.Errorf("no packages")
	}
	if file == "" {
		out, err := exec.Command("go", "list", "-m").Output()
		if err != nil {
			return "", nil, fmt.Errorf("go list -m: %w", err)
		}
		module = strings.TrimSpace(string(out))
	} else {
		module = commonModule(pkgs)
	}
	return module, pkgs, nil
}

// commonModule is the module path of a package list read from a file: the
// first package's path up to its first "/internal/", "/cmd/" or "/scripts/",
// else the shortest path in the list.
func commonModule(pkgs []string) string {
	for _, p := range pkgs {
		for _, marker := range []string{"/internal/", "/cmd/", "/scripts/"} {
			if i := strings.Index(p, marker); i > 0 {
				return p[:i]
			}
		}
	}
	short := pkgs[0]
	for _, p := range pkgs {
		if len(p) < len(short) {
			short = p
		}
	}
	return short
}

// relative is a package's path below the module root ("." for the root).
func relative(module, pkg string) string {
	if pkg == module {
		return "."
	}
	return strings.TrimPrefix(pkg, module+"/")
}

// Assign returns the import paths of shard s, in the order of pkgs.
func Assign(s shard, all []shard, module string, pkgs []string) []string {
	named := map[string]bool{}
	for _, o := range all {
		for _, p := range o.packages {
			named[p] = true
		}
	}
	var out []string
	for _, p := range pkgs {
		rel := relative(module, p)
		if slices.Contains(s.packages, rel) || (s.rest && !named[rel]) {
			out = append(out, p)
		}
	}
	return out
}

// Check returns what is wrong with the shards: a package in none or in two, a
// named package that does not exist, a duplicate shard name or no single
// catch-all shard, and, when wantNames is given, a shard set that differs from
// it.
func Check(all []shard, module string, pkgs, wantNames []string) []string {
	var problems []string
	exists := map[string]bool{}
	for _, p := range pkgs {
		exists[relative(module, p)] = true
	}
	seenName := map[string]bool{}
	rests := 0
	for _, s := range all {
		if seenName[s.name] {
			problems = append(problems, fmt.Sprintf("shard %q is declared twice", s.name))
		}
		seenName[s.name] = true
		if s.rest {
			rests++
		}
		for _, p := range s.packages {
			if !exists[p] {
				problems = append(problems, fmt.Sprintf("shard %q names %q, which is not a package of the module", s.name, p))
			}
		}
	}
	if rests != 1 {
		problems = append(problems, fmt.Sprintf("want exactly one catch-all shard, have %d", rests))
	}
	count := map[string][]string{}
	for _, s := range all {
		for _, p := range Assign(s, all, module, pkgs) {
			count[p] = append(count[p], s.name)
		}
	}
	for _, p := range pkgs {
		switch in := count[p]; len(in) {
		case 0:
			problems = append(problems, fmt.Sprintf("package %s is in no shard", p))
		case 1:
		default:
			problems = append(problems, fmt.Sprintf("package %s is in %d shards: %s", p, len(in), strings.Join(in, ", ")))
		}
	}
	if wantNames != nil {
		got := shardNames(all)
		a, b := slices.Clone(got), slices.Clone(wantNames)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			problems = append(problems, fmt.Sprintf("the shards are %s but the workflow runs %s: keep ci.yml's matrix and -expect in step",
				strings.Join(got, ","), strings.Join(wantNames, ",")))
		}
	}
	return problems
}
