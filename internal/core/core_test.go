package core

import "testing"

func TestMentions(t *testing.T) {
	tests := []struct {
		text, nick string
		want       bool
	}{
		{"hey bob", "bob", true},
		{"bob: hi", "bob", true},
		{"BOB, hi", "bob", true},          // case-insensitive
		{"(bob)", "bob", true},            // punctuation is a boundary
		{"@bob look", "bob", true},        // @ can't be in a nick
		{"bobby is here", "bob", false},   // prefix of a longer word
		{"jimbob is here", "bob", false},  // suffix of a longer word
		{"bob_ is my alt", "bob", false},  // _ is a nick character
		{"bob- dash", "bob", false},       // so is -
		{"ask bobby or bob", "bob", true}, // later whole-word match
		{"hi [m]", "{m}", true},           // rfc1459: [] fold to {}
		{"nothing here", "bob", false},
		{"bob", "", false},
	}
	for _, tt := range tests {
		if got := mentions("rfc1459", tt.text, tt.nick); got != tt.want {
			t.Errorf("mentions(%q, %q) = %v, want %v", tt.text, tt.nick, got, tt.want)
		}
	}
}
