package main

import (
	"strings"
	"testing"

	"github.com/alecthomas/kong"

	"github.com/rcy/yrc/internal/core"
)

func TestSortMembers(t *testing.T) {
	in := []core.Member{
		{Nick: "zed"}, {Nick: "Bob", Prefix: "+"}, {Nick: "carol", Prefix: "@+"},
		{Nick: "alice"}, {Nick: "dave", Prefix: "@"}, {Nick: "eve", Prefix: "%"},
	}
	got := strings.Join(memberNames(sortMembers(in)), " ")
	// ops (by nick), halfop, voiced, then everyone else; only the top prefix shows
	if want := "@carol @dave %eve +Bob alice zed"; got != want {
		t.Fatalf("names = %q, want %q", got, want)
	}
	if in[0].Nick != "zed" {
		t.Fatal("sortMembers modified its input")
	}
}

func TestColumns(t *testing.T) {
	names := []string{"@a", "bb", "ccc", "d", "eeeee", "f", "g"}
	// widest is 5 chars, +2 gap = 7 per column; 21 wide fits 3 columns, 3 rows,
	// filled down each column first.
	got := strings.Join(columns(names, 21), "\n")
	want := "@a     d      g\nbb     eeeee\nccc    f"
	if got != want {
		t.Fatalf("columns =\n%s\nwant\n%s", got, want)
	}
	if got := columns(names, 3); len(got) != len(names) { // too narrow: one column
		t.Fatalf("narrow: %d lines, want %d", len(got), len(names))
	}
	if columns(nil, 80) != nil {
		t.Fatal("no names should give no lines")
	}
}

func TestNamesGrammar(t *testing.T) {
	t.Setenv("YRC_TOKEN", "tok")
	var c cli
	k := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL})
	ctx, err := k.Parse([]string{"names", "emb", "--json"})
	if err != nil || ctx.Command() != "names <channel>" || c.Names.Channel != "emb" || !c.Names.JSON {
		t.Fatalf("parse: %v %q %+v", err, ctx.Command(), c.Names)
	}
}
