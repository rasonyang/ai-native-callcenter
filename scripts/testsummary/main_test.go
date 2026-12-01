// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"
)

const stream = `{"Action":"start","Package":"x/internal/a"}
{"Action":"run","Package":"x/internal/a","Test":"TestFast"}
{"Action":"output","Package":"x/internal/a","Test":"TestFast","Output":"=== RUN   TestFast\n"}
{"Action":"output","Package":"x/internal/a","Test":"TestFast","Output":"    noisy log of a passing test\n"}
{"Action":"pass","Package":"x/internal/a","Test":"TestFast","Elapsed":0.1}
{"Action":"run","Package":"x/internal/a","Test":"TestSlow"}
{"Action":"output","Package":"x/internal/a","Test":"TestSlow","Output":"=== RUN   TestSlow\n"}
{"Action":"pass","Package":"x/internal/a","Test":"TestSlow","Elapsed":4.5}
{"Action":"run","Package":"x/internal/a","Test":"TestSkipped"}
{"Action":"skip","Package":"x/internal/a","Test":"TestSkipped","Elapsed":0}
{"Action":"output","Package":"x/internal/a","Output":"PASS\n"}
{"Action":"output","Package":"x/internal/a","Output":"ok  \tx/internal/a\t4.700s\n"}
{"Action":"pass","Package":"x/internal/a","Elapsed":4.7}
{"Action":"run","Package":"x/internal/b","Test":"TestBad"}
{"Action":"output","Package":"x/internal/b","Test":"TestBad","Output":"=== RUN   TestBad\n"}
{"Action":"output","Package":"x/internal/b","Test":"TestBad","Output":"    b_test.go:9: want 1, got 2\n"}
{"Action":"output","Package":"x/internal/b","Test":"TestBad","Output":"--- FAIL: TestBad (0.30s)\n"}
{"Action":"fail","Package":"x/internal/b","Test":"TestBad","Elapsed":0.3}
{"Action":"run","Package":"x/internal/b","Test":"TestGood"}
{"Action":"output","Package":"x/internal/b","Test":"TestGood","Output":"    chatter of a passing test\n"}
{"Action":"pass","Package":"x/internal/b","Test":"TestGood","Elapsed":0.2}
{"Action":"output","Package":"x/internal/b","Output":"FAIL\n"}
{"Action":"output","Package":"x/internal/b","Output":"FAIL\tx/internal/b\t0.600s\n"}
{"Action":"fail","Package":"x/internal/b","Elapsed":0.6}
{"Action":"output","Package":"x/internal/c","Output":"?   \tx/internal/c\t[no test files]\n"}
{"Action":"skip","Package":"x/internal/c","Elapsed":0}
`

func TestLogKeepsWhatPlainGoTestPrints(t *testing.T) {
	var out bytes.Buffer
	if err := logStream(strings.NewReader("go: downloading something\n"+stream), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"go: downloading something\n",
		"ok  \tx/internal/a\t4.700s\n",
		"    b_test.go:9: want 1, got 2\n",
		"--- FAIL: TestBad (0.30s)\n",
		"FAIL\tx/internal/b\t0.600s\n",
		"?   \tx/internal/c\t[no test files]\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"noisy log", "chatter", "=== RUN"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("log holds %q:\n%s", unwanted, got)
		}
	}
}

func TestLogShowsAPackageThatNeverFinished(t *testing.T) {
	var out bytes.Buffer
	cut := `{"Action":"output","Package":"x/internal/d","Test":"TestHang","Output":"panic: test timed out\n"}` + "\n"
	if err := logStream(strings.NewReader(cut), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "panic: test timed out") {
		t.Fatalf("the output of an unfinished package is lost:\n%s", out.String())
	}
}

func TestSummaryOrdersTestsAndCountsPackages(t *testing.T) {
	st, err := collect(strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	st.write(&out, 2)
	got := out.String()
	slow := strings.Index(got, "TestSlow")
	bad := strings.Index(got, "TestBad")
	if slow < 0 || bad < 0 || slow > bad {
		t.Errorf("the slowest tests are not listed slowest first, two of them:\n%s", got)
	}
	if strings.Contains(got, "TestFast") {
		t.Errorf("-n 2 lists more than two tests:\n%s", got)
	}
	for _, want := range []string{
		"| `internal/a` | 4.7 | 3 | 1 | 0 |",
		"| `internal/b` | 0.6 | 2 | 0 | 1 |",
		"| **3 packages** | **5.3** | **5** | **1** | **1** |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
}
