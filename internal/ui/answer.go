package ui

import "strconv"

// MatchOption resolves a typed answer against a choice prompt's
// options: an exact option text or its 1-based number. Both the
// terminal and the GTK front ends use it.
func MatchOption(line string, options []string) (int, bool) {
	for i, o := range options {
		if line == o || line == strconv.Itoa(i+1) {
			return i, true
		}
	}
	return -1, false
}
