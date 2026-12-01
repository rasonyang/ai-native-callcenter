// SPDX-License-Identifier: Apache-2.0

// Command testsummary reads the stream of `go test -json` (#755).
//
//	go test -race -json ./... | tee test.json | testsummary log
//	testsummary summary [-n 40] test.json >> "$GITHUB_STEP_SUMMARY"
//
// log prints what plain `go test` prints: each package's result line when it
// finishes, and, for a package that did not pass, the output of its tests that
// did not pass (the "=== RUN" bookkeeping of -json left out). It never decides
// the job's outcome: the caller takes the exit status of go test (set -o
// pipefail), so log exits 0 whatever the stream holds.
//
// summary prints Markdown: the slowest tests and every package's time and test
// counts. A test that has subtests includes their time.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

type event struct {
	Time    time.Time
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: testsummary log | testsummary summary [-n N] FILE")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "log":
		if err := logStream(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "testsummary:", err)
		}
	case "summary":
		fs := flag.NewFlagSet("summary", flag.ExitOnError)
		n := fs.Int("n", 40, "how many of the slowest tests to list")
		_ = fs.Parse(os.Args[2:])
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: testsummary summary [-n N] FILE")
			os.Exit(2)
		}
		f, err := os.Open(fs.Arg(0))
		if err != nil {
			fmt.Fprintln(os.Stderr, "testsummary:", err)
			os.Exit(1)
		}
		defer f.Close()
		st, err := collect(f)
		if err != nil {
			fmt.Fprintln(os.Stderr, "testsummary:", err)
			os.Exit(1)
		}
		st.write(os.Stdout, *n)
	default:
		fmt.Fprintln(os.Stderr, "unknown command", os.Args[1])
		os.Exit(2)
	}
}

// forEachEvent calls fn for every line of r: the decoded event, or, for a line
// that is not one (go's own message), the raw line with a nil event.
func forEachEvent(r io.Reader, fn func(raw []byte, ev *event) error) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var ev event
			if jerr := json.Unmarshal(line, &ev); jerr != nil || ev.Action == "" {
				if ferr := fn(line, nil); ferr != nil {
					return ferr
				}
			} else if ferr := fn(line, &ev); ferr != nil {
				return ferr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type outLine struct {
	test string
	text string
}

type logPkg struct {
	lines []outLine
	final map[string]string // test -> pass, fail or skip
}

// logStream copies the human-readable half of the stream to w.
func logStream(r io.Reader, w io.Writer) error {
	pkgs := map[string]*logPkg{}
	err := forEachEvent(r, func(raw []byte, ev *event) error {
		if ev == nil {
			_, err := w.Write(raw)
			return err
		}
		if ev.Action == "build-output" {
			_, err := io.WriteString(w, ev.Output)
			return err
		}
		if ev.Package == "" {
			return nil
		}
		p := pkgs[ev.Package]
		if p == nil {
			p = &logPkg{final: map[string]string{}}
			pkgs[ev.Package] = p
		}
		switch ev.Action {
		case "output":
			p.lines = append(p.lines, outLine{ev.Test, ev.Output})
		case "pass", "fail", "skip":
			if ev.Test != "" {
				p.final[ev.Test] = ev.Action
				return nil
			}
			// The package is done: its result line, and what went wrong.
			delete(pkgs, ev.Package)
			return p.flush(w, ev.Action == "fail")
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A package that never reported its end (go test was killed): show what
	// there is, so the log is never poorer than the stream.
	names := make([]string, 0, len(pkgs))
	for n := range pkgs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "testsummary: %s did not report a result; its output:\n", n)
		if err := pkgs[n].flush(w, true); err != nil {
			return err
		}
	}
	return nil
}

// flush writes the package's own lines (its result line among them) and, when
// the package did not pass, the lines of every test that did not pass or never
// finished, in the order they came.
func (p *logPkg) flush(w io.Writer, showTests bool) error {
	for _, l := range p.lines {
		if l.test == "" {
			if l.text == "PASS\n" { // only -v prints it
				continue
			}
			if _, err := io.WriteString(w, l.text); err != nil {
				return err
			}
			continue
		}
		if !showTests || p.final[l.test] == "pass" || p.final[l.test] == "skip" || isBookkeeping(l.text) {
			continue
		}
		if _, err := io.WriteString(w, l.text); err != nil {
			return err
		}
	}
	return nil
}

// isBookkeeping reports the lines -json adds for every test.
func isBookkeeping(s string) bool {
	return strings.HasPrefix(s, "=== RUN") || strings.HasPrefix(s, "=== PAUSE") ||
		strings.HasPrefix(s, "=== CONT") || strings.HasPrefix(s, "=== NAME")
}

type testTime struct {
	pkg, name string
	sec       float64
}

type pkgTotal struct {
	name                  string
	sec                   float64
	tests, skipped, fails int
}

type stats struct {
	tests []testTime
	pkgs  map[string]*pkgTotal
}

func collect(r io.Reader) (*stats, error) {
	st := &stats{pkgs: map[string]*pkgTotal{}}
	err := forEachEvent(r, func(_ []byte, ev *event) error {
		if ev == nil || ev.Package == "" {
			return nil
		}
		p := st.pkgs[ev.Package]
		if p == nil {
			p = &pkgTotal{name: ev.Package}
			st.pkgs[ev.Package] = p
		}
		switch ev.Action {
		case "pass", "fail", "skip":
		default:
			return nil
		}
		if ev.Test == "" {
			p.sec = ev.Elapsed
			return nil
		}
		p.tests++
		switch ev.Action {
		case "skip":
			p.skipped++
		case "fail":
			p.fails++
		}
		st.tests = append(st.tests, testTime{ev.Package, ev.Test, ev.Elapsed})
		return nil
	})
	return st, err
}

func short(pkg string) string {
	if i := strings.Index(pkg, "/internal/"); i >= 0 {
		return pkg[i+1:]
	}
	if i := strings.Index(pkg, "/cmd/"); i >= 0 {
		return pkg[i+1:]
	}
	return pkg
}

func (st *stats) write(w io.Writer, n int) {
	sort.SliceStable(st.tests, func(i, j int) bool { return st.tests[i].sec > st.tests[j].sec })
	if n > len(st.tests) {
		n = len(st.tests)
	}
	fmt.Fprintf(w, "### Slowest %d tests\n\n| Seconds | Package | Test |\n|---:|---|---|\n", n)
	for _, t := range st.tests[:n] {
		fmt.Fprintf(w, "| %.2f | `%s` | `%s` |\n", t.sec, short(t.pkg), t.name)
	}

	pkgs := make([]*pkgTotal, 0, len(st.pkgs))
	var all pkgTotal
	for _, p := range st.pkgs {
		pkgs = append(pkgs, p)
		all.sec += p.sec
		all.tests += p.tests
		all.skipped += p.skipped
		all.fails += p.fails
	}
	sort.Slice(pkgs, func(i, j int) bool {
		if pkgs[i].sec != pkgs[j].sec {
			return pkgs[i].sec > pkgs[j].sec
		}
		return pkgs[i].name < pkgs[j].name
	})
	fmt.Fprintf(w, "\n### Packages\n\n| Package | Seconds | Tests | Skipped | Failed |\n|---|---:|---:|---:|---:|\n")
	for _, p := range pkgs {
		fmt.Fprintf(w, "| `%s` | %.1f | %d | %d | %d |\n", short(p.name), p.sec, p.tests, p.skipped, p.fails)
	}
	fmt.Fprintf(w, "| **%d packages** | **%.1f** | **%d** | **%d** | **%d** |\n", len(pkgs), all.sec, all.tests, all.skipped, all.fails)
	fmt.Fprintf(w, "\nTest counts include subtests. The seconds of a package are the time `go test` reports for it, so they add up to more than the job took: packages run side by side.\n")
}
