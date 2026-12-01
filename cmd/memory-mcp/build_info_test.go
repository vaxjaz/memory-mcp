package main

import (
	"strings"
	"testing"
)

// A build from an uncommitted tree shares its commit with every other such
// build of that commit. build-info says so and names the tree that was built.
func TestBuildInfoTellsBuildsOfOneCommitApart(t *testing.T) {
	commit, first := strings.Repeat("c", 40), strings.Repeat("a", 40)
	version, buildCommit, buildTree, buildDirty = "", commit, first, "true"
	t.Cleanup(func() { buildCommit, buildTree, buildDirty = "", "", "" })
	one := buildInfo("0.6.4-test")
	if one["source_commit"] != commit || one["source_tree"] != first || one["source_dirty"] != true || one["version"] != "0.6.4-test" {
		t.Fatal("a build from an uncommitted tree is not described", one)
	}
	buildTree = strings.Repeat("b", 40)
	two := buildInfo("0.6.4-test")
	if two["source_commit"] != one["source_commit"] || two["source_tree"] == one["source_tree"] {
		t.Fatal("two trees of one commit are not told apart", one, two)
	}
	// A source build reports what it does not know and is not called dirty.
	buildCommit, buildTree, buildDirty = "", "", ""
	source := buildInfo("0.6.4")
	if source["source_commit"] != unknownSource || source["source_tree"] != unknownSource || source["source_dirty"] != false {
		t.Fatal("a source build is not described", source)
	}
}
