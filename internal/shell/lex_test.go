package shell

import (
	"strings"
	"testing"
)

func lexOK(t *testing.T, line string) script {
	t.Helper()
	sc, err := lex(line)
	if err != nil {
		t.Fatalf("lex(%q): %v", line, err)
	}
	return sc
}

// words returns the text of each command's words.
func words(sc script) [][]string {
	var out [][]string
	for _, c := range sc.cmds {
		out = append(out, argText(c.words))
	}
	return out
}

func TestLexCommandsAndWords(t *testing.T) {
	cases := []struct {
		line string
		want [][]string
	}{
		{"ls -la", [][]string{{"ls", "-la"}}},
		{"ls|wc -l||cat&&head;tail\npwd", [][]string{
			{"ls"}, {"wc", "-l"}, {"cat"}, {"head"}, {"tail"}, {"pwd"}}},
		{`echo 'a > b' | "grep" -c "x;y"`, [][]string{{"echo", "a > b"}, {"grep", "-c", "x;y"}}},
		{`echo a\;b`, [][]string{{"echo", "a;b"}}},
		{"ls\\\n -l", [][]string{{"ls", "-l"}}},
		{"echo a#b # a comment", [][]string{{"echo", "a#b"}}}, // the comment ends the line
		{"# only a comment", nil},
		{`echo ""`, [][]string{{"echo", ""}}},
		{`echo "say \"hi\""`, [][]string{{"echo", `say "hi"`}}},
		{`echo 'it''s'`, [][]string{{"echo", "its"}}},
		// an IO number belongs to the redirection, not to the command
		{"ls 2>/dev/null", [][]string{{"ls"}}},
		{"ls 2>&1", [][]string{{"ls"}}},
		{"ls > /dev/null", [][]string{{"ls"}}},
	}
	for _, c := range cases {
		if got := words(lexOK(t, c.line)); !equal(got, c.want) {
			t.Errorf("lex(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

func equal(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				return false
			}
		}
	}
	return true
}

func TestLexFlags(t *testing.T) {
	cases := []struct {
		line                  string
		write, redirect, side bool
	}{
		{"echo hi > file", true, false, false},
		{"echo hi >>file", true, false, false},
		{"echo hi 2> err.txt", true, false, false},
		{"echo hi &> file", true, false, false},
		{"echo hi >& file", true, false, false}, // bash: a file when not a descriptor
		{"echo hi >| file", true, false, false},
		{"echo hi <> file", true, false, false},
		{"echo hi > ~/out", true, false, false},
		{"echo hi > /dev/null", false, false, false},
		{"ls 2>>/dev/null", false, false, false},
		{"ls 2>&1", false, false, false},
		{"ls >&2", false, false, false},
		{"ls 2>&1 > /dev/null", false, false, false},
		{"wc -l < file", false, true, false},
		{"cat <<EOF", false, true, false},
		{"ls <&0", false, false, false},
		{"ls &", false, false, true},
		{"ls && pwd", false, false, false},
		{"ls |& cat", false, false, false},
		{"cat <(ls)", false, false, true},
		{"ls (x)", false, false, true},
	}
	for _, c := range cases {
		sc := lexOK(t, c.line)
		if sc.write != c.write || sc.redirect != c.redirect || sc.other != c.side {
			t.Errorf("lex(%q) = write %v redirect %v other %v, want %v %v %v",
				c.line, sc.write, sc.redirect, sc.other, c.write, c.redirect, c.side)
		}
	}
}

func TestLexWordExpansions(t *testing.T) {
	type want struct{ dollar, glob, brace, tilde bool }
	cases := []struct {
		text string
		want
	}{
		{"$HOME", want{dollar: true}},
		{"${HOME}", want{dollar: true, brace: true}},
		{"$(ls)", want{dollar: true}},
		{"`ls`", want{dollar: true}},
		{"$'\\x41'", want{dollar: true}},
		{`"$HOME"`, want{dollar: true}},
		{"\"`ls`\"", want{dollar: true}}, // a backtick is live inside double quotes
		{"main$", want{}},                // a $ that expands nothing is a literal
		{`\$HOME`, want{}},
		{`'$HOME'`, want{}},
		{"*.go", want{glob: true}},
		{"file[0-9]?", want{glob: true}},
		{`'*.go'`, want{}},
		{`"*.go"`, want{}},
		{"{a,b}", want{brace: true}},
		{"~/notes", want{tilde: true}},
		{"~", want{tilde: true}},
		{`"~"`, want{}},
		{`""~x`, want{}},
		{"a~b", want{}},
	}
	for _, c := range cases {
		sc := lexOK(t, "echo "+c.text)
		w := sc.cmds[0].words[1]
		if w.dollar != c.dollar || w.glob != c.glob || w.brace != c.brace || w.tilde != c.tilde {
			t.Errorf("lex(%q): dollar %v glob %v brace %v tilde %v, want %+v",
				c.text, w.dollar, w.glob, w.brace, w.tilde, c.want)
		}
	}
}

func TestLexQuoteRemoval(t *testing.T) {
	cases := map[string]string{
		`'$HOME'`:        "$HOME",
		`"it's"`:         "it's",
		`"a\"b"`:         `a"b`,
		`"a\\b"`:         `a\b`,
		`"a\qb"`:         `a\qb`,
		"a\\b":           "ab",  // sh removes the backslash
		"a\\\\b":         `a\b`, // two backslashes leave one
		`"x\<newline>y"`: "xy",
	}
	for in, want := range cases {
		in = strings.ReplaceAll(in, `<newline>`, "\n")
		sc := lexOK(t, "echo "+in)
		if got := sc.cmds[0].words[1].text; got != want {
			t.Errorf("lex(%q) word = %q, want %q", in, got, want)
		}
	}
}

func TestLexSyntaxErrors(t *testing.T) {
	for _, line := range []string{
		`echo 'open`, `echo "open`, `echo open\`, `echo >`, `echo 2>`, "cat > >(wc)",
	} {
		if _, err := lex(line); err == nil {
			t.Errorf("lex(%q) must fail", line)
		}
	}
}
