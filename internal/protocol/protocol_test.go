package protocol

import (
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
		{in: "\"opening chrome\" @C 500 250\n", speech: []string{"opening chrome"}, kind: KClick, x: 500, y: 250},
		{in: "@C 0 0\n", kind: KClick},
		{in: "@2 1000 1000\n", kind: KDblClick, x: 1000, y: 1000},
		{in: "\"hi\" @R 1 2\n", speech: []string{"hi"}, kind: KRightClick, x: 1, y: 2},
		{in: "@M 50 60\n", kind: KMove, x: 50, y: 60},
		{in: "@G 10 20 30 40\n", kind: KDrag, x: 10, y: 20, x2: 30, y2: 40},
		{in: "@S 0 100\n", kind: KScroll, dy: 100},
		{in: "@S -300 0\n", kind: KScroll, dx: -300},
		{in: "@I \"hello world @foo it's fine\"\n", kind: KType, text: "hello world @foo it's fine"},
		{in: "\"typing\" @K \"ctrl+alt+t\"\n", speech: []string{"typing"}, kind: KKey, text: "ctrl+alt+t"},
		{in: "@X \"df -h\"\n", kind: KShell, text: "df -h"},
		{in: "@W 5\n", kind: KWatch, sec: 5},
		{in: "@P 2\n", kind: KPause, sec: 2},
		{in: "@T\n", kind: KThink},
		{in: "@D\n", kind: KDone},
		{in: "\"all done\" @D\n", speech: []string{"all done"}, kind: KDone},
		{in: "\"a\" \"b\" @C 5 5\n", speech: []string{"a", "b"}, kind: KClick, x: 5, y: 5},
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

func TestParseLenientNewlineAfterSpeech(t *testing.T) {
	m, err := Parse("\"opening chrome\"\n@C 512 300\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Speech) != 1 || m.Speech[0] != "opening chrome" {
		t.Fatalf("speech: %v", m.Speech)
	}
	if m.Action == nil || m.Action.Kind != KClick || m.Action.X != 512 {
		t.Fatalf("action: %+v", m.Action)
	}
}

func TestParseQ(t *testing.T) {
	m, err := Parse("@Q \"Which site?\" \"Reddit\" \"Hacker News\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.Kind != KAsk || m.Action.Question != "Which site?" || len(m.Action.Options) != 2 {
		t.Fatalf("%+v", m.Action)
	}
	m, err = Parse("@Q \"q?\" \"a\" \"b\" \"c\" \"d\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Action.Options) != 4 {
		t.Fatalf("want 4 opts, got %v", m.Action.Options)
	}
}

func TestParseClamps(t *testing.T) {
	m, err := Parse("@C 2000 9999\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.X != 1000 || m.Action.Y != 1000 {
		t.Fatalf("clamp: %+v", m.Action)
	}
	m, err = Parse("@W 99999\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.Seconds != MaxSeconds {
		t.Fatalf("sec clamp: %d", m.Action.Seconds)
	}
	m, err = Parse("@S -2000 0\n")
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
		"@C 100\n@R 5 5\n",
		"@Z 1 2\n",
		"@C 5\n",
		"@I \"unterminated\n",
		"\"speech with @verb\" @C 1 1\n",
		"@Q \"only one\" \"opt\"\n@C 1 1\n",
		"@C 5 5 trailing junk\n",
	}
	for _, s := range bad {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q): expected error", s)
		}
	}
}

func TestParseFallback(t *testing.T) {
	in := "I'll open Firefox for you.\n\n```@C 100 200\n```\nDone!"
	m, err := ParseFallback(in)
	if err != nil {
		t.Fatal(err)
	}
	if m.Action == nil || m.Action.Kind != KClick || m.Action.X != 100 || m.Action.Y != 200 {
		t.Fatalf("%+v", m.Action)
	}
	// prose speech recognized before the verb
	in = "\"Opening Chrome.\" @C 55 66\n(ignore this)"
	m, err = ParseFallback(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Speech) != 1 || m.Speech[0] != "Opening Chrome." {
		t.Fatalf("speech %v", m.Speech)
	}
	// no verb: pure speech
	m, err = ParseFallback("\"I'm still looking at the page.\"")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action != nil || len(m.Speech) != 1 {
		t.Fatalf("%+v", m)
	}
	// verb with prose after numbers
	m, err = ParseFallback("@W 3 (waiting for the page to load)")
	if err != nil {
		t.Fatal(err)
	}
	if m.Action.Kind != KWatch || m.Action.Seconds != 3 {
		t.Fatalf("%+v", m.Action)
	}
}

func TestCanonicalRoundTrip(t *testing.T) {
	for _, in := range []string{
		"\"opening chrome\" @C 500 250\n",
		"@S -300 100\n",
		"@G 10 20 30 40\n",
		"@I \"text with 'quotes' inside\"\n",
		"@Q \"which?\" \"a\" \"b\"\n",
		"@T\n",
		"@D\n",
		"@W 12\n",
		"\"line\" @X \"ls -la\"\n",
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
	for _, verb := range []string{"act-c", "act-2", "act-r", "act-m", "act-i", "act-k", "act-s", "act-g", "act-x", "act-w", "act-p", "act-q", "act-t", "act-d"} {
		if !strings.Contains(g, verb+"    ::=") {
			t.Errorf("grammar missing rule %s", verb)
		}
	}
}
