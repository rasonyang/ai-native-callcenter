// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"strings"
	"testing"
)

const mod = "example.com/m"

var pkgs = []string{
	mod + "/cmd/app",
	mod + "/internal/dialer",
	mod + "/internal/dialer/sub",
	mod + "/internal/store",
	mod + "/internal/store/queries",
	mod + "/internal/other",
	mod + "/scripts/tool",
}

var testShards = []shard{
	{name: "dialer", packages: []string{"internal/dialer"}},
	{name: "database", packages: []string{"internal/store"}},
	{name: "rest", rest: true},
}

func TestTheShardsPartitionThePackages(t *testing.T) {
	if problems := Check(testShards, mod, pkgs, nil); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	var all []string
	for _, s := range testShards {
		all = append(all, Assign(s, testShards, mod, pkgs)...)
	}
	slices.Sort(all)
	want := slices.Clone(pkgs)
	slices.Sort(want)
	if !slices.Equal(all, want) {
		t.Errorf("the union is %v, want %v", all, want)
	}
}

func TestANameMatchesOnePackageNotItsSubPackages(t *testing.T) {
	got := Assign(testShards[0], testShards, mod, pkgs)
	if !slices.Equal(got, []string{mod + "/internal/dialer"}) {
		t.Errorf("dialer shard = %v", got)
	}
	rest := Assign(testShards[2], testShards, mod, pkgs)
	for _, p := range []string{"/internal/dialer/sub", "/internal/store/queries", "/internal/other", "/cmd/app", "/scripts/tool"} {
		if !slices.Contains(rest, mod+p) {
			t.Errorf("rest shard lacks %s: %v", p, rest)
		}
	}
}

func TestANewPackageLandsInTheCatchAllShard(t *testing.T) {
	more := append(slices.Clone(pkgs), mod+"/internal/brandnew")
	if problems := Check(testShards, mod, more, nil); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	if !slices.Contains(Assign(testShards[2], testShards, mod, more), mod+"/internal/brandnew") {
		t.Error("the new package is not in the catch-all shard")
	}
}

func TestCheckReportsWhatIsWrong(t *testing.T) {
	cases := []struct {
		name   string
		shards []shard
		want   string
	}{
		{"a named package that is gone", []shard{
			{name: "a", packages: []string{"internal/removed"}}, {name: "rest", rest: true}}, "not a package of the module"},
		{"no catch-all shard", []shard{
			{name: "a", packages: []string{"internal/dialer"}}}, "exactly one catch-all"},
		{"two catch-all shards", []shard{
			{name: "a", rest: true}, {name: "b", rest: true}}, "in 2 shards"},
		{"a package in two shards", []shard{
			{name: "a", packages: []string{"internal/dialer"}}, {name: "b", packages: []string{"internal/dialer"}},
			{name: "rest", rest: true}}, "internal/dialer is in 2 shards"},
		{"a shard declared twice", []shard{
			{name: "a", packages: []string{"internal/dialer"}}, {name: "a", packages: []string{"internal/store"}},
			{name: "rest", rest: true}}, "declared twice"},
	}
	for _, c := range cases {
		problems := Check(c.shards, mod, pkgs, nil)
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: problems %v, want one containing %q", c.name, problems, c.want)
		}
	}
}

func TestCheckComparesTheShardNamesWithTheWorkflows(t *testing.T) {
	if problems := Check(testShards, mod, pkgs, []string{"rest", "dialer", "database"}); len(problems) != 0 {
		t.Errorf("the same names in another order: %v", problems)
	}
	problems := Check(testShards, mod, pkgs, []string{"dialer", "rest"})
	if len(problems) != 1 || !strings.Contains(problems[0], "keep ci.yml's matrix") {
		t.Errorf("a shard the workflow does not run: %v", problems)
	}
}

func TestTheRealShardsPartitionTheRealPackages(t *testing.T) {
	module, list, err := load("")
	if err != nil {
		t.Skipf("go list is unavailable: %v", err)
	}
	if problems := Check(shards, module, list, nil); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
}
