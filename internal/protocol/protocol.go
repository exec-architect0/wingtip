// Package protocol implements the wingtip /-verb action language and its
// strict parser. The wire form is exactly what build/grammar/wingtip.gbnf
// allows a llama.cpp server to produce:
//
//	("speech ")* final
//
// where final is one /-verb or a bare speech line closed by a newline.
// There is no lenient second parser: every action request is grammar
// constrained on the server, so anything that does not parse is a broken
// turn and is reported as such.
package protocol

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Kind enumerates the /-verbs.
type Kind int

const (
	KClick Kind = iota
	KDblClick
	KRightClick
	KMove
	KDrag
	KScroll
	KType
	KKey
	KShell
	KWatch
	KPause
	KAsk
	KThink
	KPeek
	KDone
)

func (k Kind) String() string {
	switch k {
	case KClick:
		return "/C"
	case KDblClick:
		return "/2"
	case KRightClick:
		return "/R"
	case KMove:
		return "/M"
	case KDrag:
		return "/G"
	case KScroll:
		return "/S"
	case KType:
		return "/I"
	case KKey:
		return "/K"
	case KShell:
		return "/X"
	case KWatch:
		return "/W"
	case KPause:
		return "/P"
	case KAsk:
		return "/Q"
	case KThink:
		return "/T"
	case KPeek:
		return "/V"
	case KDone:
		return "/D"
	}
	return "?"
}

// Action is one parsed /-verb with normalized coordinates (0..1000).
type Action struct {
	Kind Kind
	// Coordinates for click/double/right/move and drag source+target.
	X, Y, X2, Y2 int
	// Scroll deltas (clamped to ±1000).
	DX, DY int
	// Text payload for @I (type), @K (combo), @X (command).
	Text string
	// Seconds for @W / @P.
	Seconds int
	// Question and 2..4 options for @Q.
	Question string
	Options  []string
}

// Message is a parsed assistant turn: zero or more speech lines plus
// exactly one action (nil action = pure-speech turn).
type Message struct {
	Speech []string
	Action *Action
	Raw    string
}

const (
	// MaxCoord is the inclusive upper bound for normalized coordinates.
	MaxCoord = 1000
	// MaxSeconds caps @W/@P durations.
	MaxSeconds = 3600
)

// coord validates and clamps a normalized coordinate.
func coord(s string) (int, error) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("bad coordinate %q", s)
	}
	if v < 0 {
		return 0, nil
	}
	if v > MaxCoord {
		return MaxCoord, nil
	}
	return v, nil
}

func seconds(s string) (int, error) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v < 0 {
		return 0, fmt.Errorf("bad seconds %q", s)
	}
	if v > MaxSeconds {
		v = MaxSeconds
	}
	return v, nil
}

func sdelta(s string) (int, error) {
	s = strings.TrimSpace(s)
	sign := 1
	if strings.HasPrefix(s, "-") {
		sign = -1
		s = s[1:]
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("bad scroll delta %q", s)
	}
	if v > MaxCoord {
		v = MaxCoord
	}
	return sign * v, nil
}

// Parse parses one assistant turn in canonical form. It accepts the
// grammar's wire form plus CRLF line endings and trailing whitespace;
// anything else is an error.
func Parse(raw string) (Message, error) {
	s := strings.TrimLeft(raw, " \t\r\n")
	var speech []string

	// Consume speech lines: `"text"` followed by a single space. A speech
	// line followed by a newline is the turn's close (pure speech).
	for {
		rest, line, ok := readSay(s)
		if !ok {
			break
		}
		speech = append(speech, line)
		switch {
		case strings.HasPrefix(rest, " "):
			s = strings.TrimLeft(rest[1:], " \t")
			if s == "" {
				return Message{}, errors.New("speech is not followed by an action")
			}
		case strings.HasPrefix(rest, "\n"), strings.HasPrefix(rest, "\r\n"):
			if strings.TrimSpace(rest) != "" {
				return Message{}, fmt.Errorf("unexpected content after a closing speech line")
			}
			return Message{Speech: speech, Raw: raw}, nil
		default:
			return Message{}, fmt.Errorf("unexpected %q after speech", firstRune(rest))
		}
	}

	act, rest, err := parseAction(s)
	if err != nil {
		return Message{}, err
	}
	if strings.TrimSpace(rest) != "" {
		return Message{}, fmt.Errorf("unexpected trailing content %q", clamp(rest, 40))
	}
	return Message{Speech: speech, Action: act, Raw: raw}, nil
}

func firstRune(s string) string {
	if s == "" {
		return ""
	}
	return s[:1]
}

func clamp(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// readSay reads one `"speech"` at the front of s; ok=false if s does not
// start a say line. The speech text may not contain quotes or newlines
// (the grammar class [^"\n\r]+); a "/" is allowed because speech is
// always quoted, so a slash inside it can never start a verb.
func readSay(s string) (rest, line string, ok bool) {
	if !strings.HasPrefix(s, "\"") {
		return s, "", false
	}
	end := strings.IndexByte(s[1:], '"')
	if end < 0 {
		return s, "", false
	}
	line = s[1 : 1+end]
	rest = s[1+end+1:]
	if strings.ContainsAny(line, "\n\r") {
		return s, "", false
	}
	if line == "" {
		return s, "", false // grammar requires at least one char
	}
	return rest, line, true
}

// parseAction parses exactly one /-verb from the front of s.
func parseAction(s string) (*Action, string, error) {
	if !strings.HasPrefix(s, "/") {
		return nil, "", fmt.Errorf("expected a /verb, found %q", clamp(s, 30))
	}
	verb := verb2(s)
	var err error
	var act *Action
	switch verb {
	case "/C", "/2", "/R", "/M":
		var x, y int
		x, y, s, err = twoNums(s[2:])
		if err != nil {
			return nil, "", err
		}
		act = &Action{X: x, Y: y}
		switch verb {
		case "/C":
			act.Kind = KClick
		case "/2":
			act.Kind = KDblClick
		case "/R":
			act.Kind = KRightClick
		case "/M":
			act.Kind = KMove
		}
	case "/G":
		var x, y, x2, y2 int
		x, y, x2, y2, s, err = fourNums(s[2:])
		if err != nil {
			return nil, "", err
		}
		act = &Action{Kind: KDrag, X: x, Y: y, X2: x2, Y2: y2}
	case "/S":
		var dx, dy int
		dx, dy, s, err = twoSDeltas(s[2:])
		if err != nil {
			return nil, "", err
		}
		act = &Action{Kind: KScroll, DX: dx, DY: dy}
	case "/I", "/K", "/X":
		var arg string
		arg, s, err = readArg(s[2:])
		if err != nil {
			return nil, "", err
		}
		switch verb {
		case "/I":
			act = &Action{Kind: KType, Text: arg}
		case "/K":
			act = &Action{Kind: KKey, Text: arg}
		case "/X":
			act = &Action{Kind: KShell, Text: arg}
		}
	case "/W", "/P":
		var sec int
		sec, s, err = oneSec(s[2:])
		if err != nil {
			return nil, "", err
		}
		if verb == "/W" {
			act = &Action{Kind: KWatch, Seconds: sec}
		} else {
			act = &Action{Kind: KPause, Seconds: sec}
		}
	case "/Q":
		var q string
		var opts []string
		q, opts, s, err = readAsk(s[2:])
		if err != nil {
			return nil, "", err
		}
		act = &Action{Kind: KAsk, Question: q, Options: opts}
	case "/T":
		act = &Action{Kind: KThink}
		s = s[2:]
	case "/V":
		act = &Action{Kind: KPeek}
		s = s[2:]
	case "/D":
		act = &Action{Kind: KDone}
		s = s[2:]
	default:
		return nil, "", fmt.Errorf("unknown verb %q", verb)
	}
	s = strings.TrimLeft(s, " \t\r\n")
	return act, s, nil
}

func verb2(s string) string {
	if len(s) >= 2 {
		return s[:2]
	}
	return s
}

func twoNums(s string) (x, y int, rest string, err error) {
	f := strings.Fields(strings.TrimLeft(s, " \t"))
	if len(f) < 2 {
		return 0, 0, s, fmt.Errorf("expected two coordinates")
	}
	x, err = coord(f[0])
	if err != nil {
		return 0, 0, s, err
	}
	y, err = coord(f[1])
	if err != nil {
		return 0, 0, s, err
	}
	return x, y, trimTo(s, 2), nil
}

func twoSDeltas(s string) (dx, dy int, rest string, err error) {
	f := strings.Fields(strings.TrimLeft(s, " \t"))
	if len(f) < 2 {
		return 0, 0, s, fmt.Errorf("expected two scroll deltas")
	}
	dx, err = sdelta(f[0])
	if err != nil {
		return 0, 0, s, err
	}
	dy, err = sdelta(f[1])
	if err != nil {
		return 0, 0, s, err
	}
	return dx, dy, trimTo(s, 2), nil
}

func fourNums(s string) (x, y, x2, y2 int, rest string, err error) {
	f := strings.Fields(strings.TrimLeft(s, " \t"))
	if len(f) < 4 {
		return 0, 0, 0, 0, s, fmt.Errorf("expected four coordinates")
	}
	nums := make([]int, 4)
	for i := 0; i < 4; i++ {
		nums[i], err = coord(f[i])
		if err != nil {
			return 0, 0, 0, 0, s, err
		}
	}
	return nums[0], nums[1], nums[2], nums[3], trimTo(s, 4), nil
}

func oneSec(s string) (sec int, rest string, err error) {
	f := strings.Fields(strings.TrimLeft(s, " \t"))
	if len(f) < 1 {
		return 0, s, fmt.Errorf("expected seconds")
	}
	sec, err = seconds(f[0])
	if err != nil {
		return 0, s, err
	}
	return sec, trimTo(s, 1), nil
}

// readArg reads one `"..."` argument (may contain @ and apostrophes, but
// not quotes or newlines).
func readArg(s string) (arg, rest string, err error) {
	s = strings.TrimLeft(s, " \t")
	if !strings.HasPrefix(s, "\"") {
		return "", "", fmt.Errorf("expected quoted argument")
	}
	end := strings.IndexByte(s[1:], '"')
	if end < 0 {
		return "", "", fmt.Errorf("unterminated argument")
	}
	arg = s[1 : 1+end]
	if strings.ContainsAny(arg, "\n\r") {
		return "", "", fmt.Errorf("newline in argument")
	}
	return arg, s[2+end:], nil
}

func readAsk(s string) (q string, opts []string, rest string, err error) {
	q, s, err = readArg(s)
	if err != nil {
		return "", nil, "", err
	}
	for len(opts) < 5 { // read one past the limit to report it
		var o string
		var e error
		o, s, e = readArg(s)
		if e != nil {
			break
		}
		opts = append(opts, o)
	}
	if len(opts) < 2 || len(opts) > 4 {
		return "", nil, "", fmt.Errorf("/Q needs 2..4 options, got %d", len(opts))
	}
	return q, opts, strings.TrimLeft(s, " \t"), nil
}

// trimTo consumes the first n whitespace-separated tokens of s and
// returns the remainder.
func trimTo(s string, n int) string {
	for i := 0; i < n; i++ {
		s = strings.TrimLeft(s, " \t")
		if len(s) > 0 && (s[0] == '\n' || s[0] == '\r') {
			return s
		}
		// consume one token
		j := 0
		for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\n' && s[j] != '\r' {
			j++
		}
		s = s[j:]
	}
	return s
}

// Wire renders the action's canonical wire form (used for logs, the
// anti-loop key, and echoing executed actions back into the transcript).
func (a *Action) Wire() string {
	switch a.Kind {
	case KClick, KDblClick, KRightClick, KMove:
		return fmt.Sprintf("%s %d %d", a.Kind, a.X, a.Y)
	case KDrag:
		return fmt.Sprintf("%s %d %d %d %d", a.Kind, a.X, a.Y, a.X2, a.Y2)
	case KScroll:
		return fmt.Sprintf("%s %d %d", a.Kind, a.DX, a.DY)
	case KType, KKey:
		return fmt.Sprintf("%s \"%s\"", a.Kind, sanitize(a.Text))
	case KShell:
		return fmt.Sprintf("%s \"%s\"", a.Kind, sanitize(a.Text))
	case KWatch, KPause:
		return fmt.Sprintf("%s %d", a.Kind, a.Seconds)
	case KAsk:
		var b strings.Builder
		fmt.Fprintf(&b, "%s \"%s\"", a.Kind, sanitize(a.Question))
		for _, o := range a.Options {
			fmt.Fprintf(&b, " \"%s\"", sanitize(o))
		}
		return b.String()
	case KThink, KPeek, KDone:
		return a.Kind.String()
	}
	return "?"
}

// Canonical renders a Message back to canonical wire form (speech lines
// joined by spaces, then the verb). Used when wingtip echoes an assistant
// turn into the transcript — minimal tokens, cache-friendly. The result
// always re-parses, so the model only ever sees grammar-shaped history.
func (m Message) Canonical() string {
	var b strings.Builder
	for i, sp := range m.Speech {
		b.WriteString(`"`)
		b.WriteString(sp)
		b.WriteString(`"`)
		if i < len(m.Speech)-1 || m.Action != nil {
			b.WriteString(" ")
		}
	}
	if a := m.Action; a != nil {
		b.WriteString(a.Wire())
	}
	b.WriteString("\n") // pure speech turns close on the newline
	return b.String()
}

// sanitize makes text safe to echo inside a quoted wire argument.
func sanitize(s string) string {
	r := strings.NewReplacer(`"`, "'", "\n", " ", "\r", "")
	return r.Replace(s)
}
