package protocol

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestParseCanonical(t *testing.T) {
	cases := []struct {
		in       string
		speech   []string
		kind     Kind
		x, y     int
		x2, y2   int
		dx, dy   int
		text     string
		sec      int
		q        string
		opts     []string
		noAction bool
	}{
		{in: "\"opening chrome\" /C 500 250\n", speech: []string{"opening chrome"}, kind: KClick, x: 500, y: 250},
		{in: "/C 0 0\n", kind: KClick},
		{in: "/2 1000 1000\n", kind: KDblClick, x: 1000, y: 1000},
		{in: "\"hi\" /R 1 2\n", speech: []string{"hi"}, kind: KRightClick, x: 1, y: 2},
		{in: "/M 50 60\n", kind: KMove, x: 50, y: 60},
		{in: "/G 10 20 30 40\n", kind: KDrag, x: 10, y: 20, x2: 30, y2: 40},
		{in: "/S 0 100\n", kind: KScroll, dy: 100},
		{in: "/S -300 0\n", kind: KScroll, dx: -300},
		{in: "/I \"hello world @foo it's fine\"\n", kind: KType, text: "hello world @foo it's fine"},
		{in: "\"typing\" /K \"ctrl+alt+t\"\n", speech: []string{"typing"}, kind: KKey, text: "ctrl+alt+t"},
		{in: "/X \"df -h\"\n", kind: KShell, text: "df -h"},
		{in: "/W 5\n", kind: KWatch, sec: 5},
		{in: "/P 2\n", kind: KPause, sec: 2},
		{in: "/T\n", kind: KThink},
		{in: "/D\n", kind: KDone},
		{in: "\"all done\" /D\n", speech: []string{"all done"}, kind: KDone},
		{in: "\"a\" \"b\" /C 5 5\n", speech: []string{"a", "b"}, kind: KClick, x: 5, y: 5},
		{in: "\"just talking\"\n", speech: []string{"just talking"}, noAction: true},
	}
	for _, c := range cases {
		m, err := Parse(c.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		if len(c.speech) > 0 && strings.Join(m.Speech, "|") != strings.Join(c.speech, "|") {
			t.Errorf("Parse(%q): speech %v want %v", c.in, m.Speech, c.speech)
		}
		if c.noAction {
			if m.Action != nil {
				t.Errorf("Parse(%q): expected nil action, got %v", c.in, m.Action)
			}
			continue
		}
		if m.Action == nil {
			t.Fatalf("Parse(%q): nil action, want %v", c.in, c.kind)
		}
		a := m.Action
		if a.Kind != c.kind {
			t.Errorf("Parse(%q): kind %v want %v", c.in, a.Kind, c.kind)
		}
		if a.X != c.x || a.Y != c.y || a.X2 != c.x2 || a.Y2 != c.y2 || a.DX != c.dx || a.DY != c.dy {
			t.Errorf("Parse(%q): coords %+v", c.in, a)
		}
		if a.Text != c.text {
			t.Errorf("Parse(%q): text %q want %q", c.in, a.Text, c.text)
		}
		if a.Seconds != c.sec {
			t.Errorf("Parse(%q): sec %d want %d", c.in, a.Seconds, c.sec)
		}
		if c.q != "" || c.opts != nil {
			if a.Question != c.q {
				t.Errorf("Parse(%q): q %q want %q", c.in, a.Question, c.q)
			}
			if strings.Join(a.Options, "|") != strings.Join(c.opts, "|") {
				t.Errorf("Parse(%q): opts %v want %v", c.in, a.Options, c.opts)
			}
		}
	}
}

// A newline between speech and verb is not in the grammar; a
// grammar-constrained server can never produce it, and the parser must not
// paper over a broken turn.
func TestParseRejectsNewlineAfterSpeech(t *testing.T) {
	if _, err := Parse("\"opening chrome\"\n/C 512 300\n"); err == nil {
		t.Fatal("a newline between speech and verb must not parse")
	}
	// CRLF line endings and trailing whitespace are tolerated
	m, err := Parse("\"opening chrome\" /C 512 300\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action == nil || m.Action.Kind != KClick || m.Action.X != 512 {
		t.Fatalf("action: %+v", m.Action)
	}
	// a speech line must be closed by a newline
	if _, err := Parse("\"just talking\""); err == nil {
		t.Fatal("an unterminated speech turn must not parse")
	}
	if _, err := Parse("\"dangling\" "); err == nil {
		t.Fatal("speech without a following action must not parse")
	}
}

func TestParseQ(t *testing.T) {
	m, err := Parse("/Q \"Which site?\" \"Reddit\" \"Hacker News\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.Kind != KAsk || m.Action.Question != "Which site?" || len(m.Action.Options) != 2 {
		t.Fatalf("%+v", m.Action)
	}
	for n := 3; n <= 4; n++ {
		in := "/Q \"q?\""
		for i := 0; i < n; i++ {
			in += fmt.Sprintf(" \"opt %d\"", i)
		}
		m, err = Parse(in + "\n")
		if err != nil {
			t.Fatalf("%d options: %v", n, err)
		}
		if len(m.Action.Options) != n {
			t.Fatalf("want %d opts, got %v", n, m.Action.Options)
		}
	}
	// the grammar allows 2..4 options; more (or fewer) is a broken turn
	for _, in := range []string{
		"/Q \"q?\" \"a\"\n",
		"/Q \"q?\" \"a\" \"b\" \"c\" \"d\" \"e\"\n",
	} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q): expected error", in)
		}
	}
}

func TestParseClamps(t *testing.T) {
	m, err := Parse("/C 2000 9999\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.X != 1000 || m.Action.Y != 1000 {
		t.Fatalf("clamp: %+v", m.Action)
	}
	m, err = Parse("/W 99999\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.Seconds != MaxSeconds {
		t.Fatalf("sec clamp: %d", m.Action.Seconds)
	}
	m, err = Parse("/S -2000 0\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.DX != -1000 {
		t.Fatalf("scroll clamp: %+v", m.Action)
	}
}

func TestParseErrors(t *testing.T) {
	bad := []string{
		"",
		"/C 100\n/R 5 5\n",
		"@Z 1 2\n",
		"/C 5\n",
		"/I \"unterminated\n",
		"\"speech with \"nested\" quotes\" /C 1 1\n",
		"/Q \"only one\" \"opt\"\n/C 1 1\n",
		"/C 5 5 trailing junk\n",
	}
	for _, s := range bad {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q): expected error", s)
		}
	}
}

// Prose, fences and commentary are not the protocol. There is no lenient
// parser any more: a grammar-constrained server cannot emit these, and an
// endpoint that does is refused before it ever gets a task.
func TestParseRejectsProse(t *testing.T) {
	for _, in := range []string{
		"I'll open Firefox for you.\n\n```/C 100 200\n```\nDone!",
		"\"Opening Chrome.\" /C 55 66\n(ignore this)",
		"\"I'm still looking at the page.\"",
		"/W 3 (waiting for the page to load)",
		"Sure! /C 1 2",
	} {
		if _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q): expected error", in)
		}
	}
}

func TestCanonical(t *testing.T) {
	cases := [][2]string{
		{"\"opening chrome\" /C 500 250\n", "\"opening chrome\" /C 500 250\n"},
		{"/T\n", "/T\n"},
		{"/Q \"which?\" \"a\" \"b\"\n", "/Q \"which?\" \"a\" \"b\"\n"},
		{"\"just talking\"\n", "\"just talking\"\n"},
		{"\"a\" \"b\"\n", "\"a\" \"b\"\n"},
		{"\"a\" \"b\" /D\n", "\"a\" \"b\" /D\n"},
	}
	for _, c := range cases {
		m, err := Parse(c[0])
		if err != nil {
			t.Fatalf("Parse(%q): %v", c[0], err)
		}
		if got := m.Canonical(); got != c[1] {
			t.Errorf("Canonical(%q) = %q, want %q", c[0], got, c[1])
		}
		// the canonical form is itself a valid turn
		if _, err := Parse(m.Canonical()); err != nil {
			t.Errorf("Canonical(%q) does not re-parse: %v", c[0], err)
		}
	}
	// text that cannot appear inside a quoted argument is rewritten so the
	// echoed turn stays parseable
	m := Message{Action: &Action{Kind: KType, Text: "a\"b\nc"}}
	if got, want := m.Canonical(), "/I \"a'b c\"\n"; got != want {
		t.Errorf("Canonical escapes: got %q, want %q", got, want)
	}
}

func TestCanonicalRoundTrip(t *testing.T) {
	for _, in := range []string{
		"\"opening chrome\" /C 500 250\n",
		"/S -300 100\n",
		"/G 10 20 30 40\n",
		"/I \"text with 'quotes' inside\"\n",
		"/Q \"which?\" \"a\" \"b\"\n",
		"/T\n",
		"/D\n",
		"/W 12\n",
		"\"line\" /X \"ls -la\"\n",
	} {
		m, err := Parse(in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", in, err)
		}
		canon := m.Canonical()
		m2, err := Parse(canon)
		if err != nil {
			t.Fatalf("Parse(canon %q): %v", canon, err)
		}
		if m2.Action != nil && m.Action != nil {
			if m2.Action.Kind != m.Action.Kind ||
				m2.Action.X != m.Action.X || m2.Action.Y != m.Action.Y ||
				m2.Action.X2 != m.Action.X2 || m2.Action.Y2 != m.Action.Y2 ||
				m2.Action.DX != m.Action.DX || m2.Action.DY != m.Action.DY ||
				m2.Action.Seconds != m.Action.Seconds {
				t.Errorf("round trip %q -> %q: %+v vs %+v", in, canon, m2.Action, m.Action)
			}
			if m2.Action.Text != m.Action.Text {
				t.Errorf("round trip %q: text %q want %q", in, m2.Action.Text, m.Action.Text)
			}
		} else if (m2.Action == nil) != (m.Action == nil) {
			t.Errorf("round trip %q: action nil mismatch", in)
		}
	}
}

func TestGrammarEmbedded(t *testing.T) {
	b, err := os.ReadFile("../../build/grammar/wingtip.gbnf")
	if err != nil {
		t.Fatal(err)
	}
	g := string(b)
	if !strings.Contains(g, "root     ::= message") {
		t.Fatal("grammar missing root rule")
	}
	for _, verb := range []string{"act-c", "act-2", "act-r", "act-m", "act-i", "act-k", "act-s", "act-g", "act-x", "act-v", "act-w", "act-p", "act-q", "act-t", "act-d"} {
		if !strings.Contains(g, verb+"    ::=") {
			t.Errorf("grammar missing rule %s", verb)
		}
	}
	// the parser and the grammar agree on the limits
	for _, rule := range []string{
		`close    ::= say "\n"`,
		`act-q    ::= "/Q " arg " " arg (" " arg)? (" " arg)? "\n"`,
		`num      ::= [0-9]{1,4}`,
		`sec      ::= [0-9]{1,4}`,
		`speech   ::= [^"\n\r]+`,
	} {
		if !strings.Contains(g, rule) {
			t.Errorf("grammar missing rule %q", rule)
		}
	}
	if strings.Contains(g, "fallback") {
		t.Error("grammar header still describes a fallback mode")
	}
	// llama.cpp's GBNF parser ends a rule at the newline, has only "#"
	// comments, and the file stays plain ASCII: both parser rules were
	// learned the hard way against a real llama-server.
	for _, line := range strings.Split(g, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#"):
			// comment
		case strings.HasPrefix(trimmed, "//"):
			t.Errorf("grammar uses a // comment, which llama.cpp rejects: %q", line)
		case strings.HasPrefix(trimmed, "|"):
			t.Errorf("rule wraps onto a second line, which llama.cpp rejects: %q", line)
		case strings.Contains(trimmed, "\"/") && !strings.HasSuffix(trimmed, "\\n\""):
			t.Errorf("action rule must end the turn with a newline literal: %q", line)
		}
	}
	for i := 0; i < len(g); i++ {
		if g[i] > 0x7e || (g[i] < 0x20 && g[i] != '\n') {
			t.Errorf("grammar must stay plain ASCII, found byte 0x%02x", g[i])
			break
		}
	}
	if !strings.HasPrefix(strings.TrimSpace(strings.SplitN(g, "\n", 2)[0]), "# wingtip") {
		t.Error("grammar must open with a # header comment")
	}
}

func TestParseLenient(t *testing.T) {
	ok := []struct {
		name, raw string
		want      *Action
		speech    []string
	}{
		{"unquoted speech before the verb", `opening settings /C 512 384`, &Action{Kind: KClick, X: 512, Y: 384}, []string{"opening settings"}},
		{"unquoted speech on its own line", "let me open the terminal\n/C 300 300", &Action{Kind: KClick, X: 300, Y: 300}, []string{"let me open the terminal"}},
		{"fenced verb", "```\n/C 500 500\n```", &Action{Kind: KClick, X: 500, Y: 500}, nil},
		{"unquoted /X argument", `/X pgrep -a firefox`, &Action{Kind: KShell, Text: "pgrep -a firefox"}, nil},
		{"unquoted /I argument", `/I quarterly report.txt`, &Action{Kind: KType, Text: "quarterly report.txt"}, nil},
		{"quoted speech and unquoted /X", `"checking" /X ls -la /tmp`, &Action{Kind: KShell, Text: "ls -la /tmp"}, []string{"checking"}},
		{"/Q quoted question unquoted options", `/Q "which browser?" Firefox Chromium`, &Action{Kind: KAsk, Question: "which browser?", Options: []string{"Firefox", "Chromium"}}, nil},
		{"bare /V", `/V`, &Action{Kind: KPeek}, nil},
		{"speech only quoted is final (strict path)", `"all done, the file is in ~/Documents."`, nil, nil},
	}
	for _, tc := range ok {
		m, err := ParseLenient(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if tc.want == nil {
			if m.Action != nil {
				t.Errorf("%s: expected no action, got %v", tc.name, m.Action.Wire())
			}
			continue
		}
		if m.Action == nil || m.Action.Wire() != tc.want.Wire() {
			t.Errorf("%s: action = %v, want %v", tc.name, m.Action, tc.want.Wire())
		}
		if len(m.Speech) != len(tc.speech) {
			t.Errorf("%s: speech = %v, want %v", tc.name, m.Speech, tc.speech)
		}
		// the recovered message must round-trip through the strict
		// parser: the transcript only ever sees grammar-shaped turns
		if _, err := Parse(m.Canonical()); err != nil {
			t.Errorf("%s: canonical %q does not re-parse: %v", tc.name, m.Canonical(), err)
		}
	}
	bad := []struct{ name, raw string }{
		{"two verbs in one reply", `/C 512 384 /I "hi"`},
		{"two verbs on two lines", "/C 512 384\n/I \"hi\""},
		{"invented verb", "/click 512 384"},
		{"prose only, no verb", "Sure, I'll click there for you."},
		{"quotes inside an unquoted /X argument", `/X sh -c "rm -rf /"`},
		{"trailing commentary after the verb", `/C 500 500 trailing commentary`},
	}
	for _, tc := range bad {
		if _, err := ParseLenient(tc.raw); err == nil {
			t.Errorf("%s: lenient parser must reject %q", tc.name, tc.raw)
		}
	}
}
