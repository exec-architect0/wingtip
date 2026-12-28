package ui

import "testing"

// TestMatchOption checks the typed-answer rules both front ends share:
// exact option text or its 1-based number.
func TestMatchOption(t *testing.T) {
	if i, ok := MatchOption("green", []string{"red", "green"}); !ok || i != 1 {
		t.Errorf("exact text must match, got %d %v", i, ok)
	}
	if i, ok := MatchOption("1", []string{"red", "green"}); !ok || i != 0 {
		t.Errorf("1-based number must match, got %d %v", i, ok)
	}
	if _, ok := MatchOption("silver", []string{"red", "green"}); ok {
		t.Error("an unknown answer must not match")
	}
	if _, ok := MatchOption("", []string{"red", "green"}); ok {
		t.Error("empty must not match")
	}
}
