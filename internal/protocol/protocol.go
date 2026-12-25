// Package protocol implements the wingtip @-verb action language: the
// strict parser (for grammar-constrained llama.cpp servers) and a lenient
// fallback parser (for cloud endpoints without grammar support).
//
// The wire form is:   ("speech ")* (action | "speech"\n)
// Speech lines are quoted; the parser is tolerant of stray newlines the
// model might emit between the closing quote and the verb when no
// server-side grammar enforcement exists.
package protocol

import (
        "fmt"
        "strconv"
        "strings"
)

// Kind enumerates the @-verbs.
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
        KDone
)

func (k Kind) String() string {
        switch k {
        case KClick:
                return "@C"
        case KDblClick:
                return "@2"
        case KRightClick:
                return "@R"
        case KMove:
                return "@M"
        case KDrag:
                return "@G"
        case KScroll:
                return "@S"
        case KType:
                return "@I"
        case KKey:
                return "@K"
        case KShell:
                return "@X"
        case KWatch:
                return "@W"
        case KPause:
                return "@P"
        case KAsk:
                return "@Q"
        case KThink:
                return "@T"
        case KDone:
                return "@D"
        }
        return "?"
}

// Action is one parsed @-verb with normalized coordinates (0..1000).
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

// Parse parses one assistant turn in strict (canonical) mode. It accepts
// the grammar form plus minor leniency: optional newlines between the
// speech quote and the verb, and trailing whitespace after the action.
// Anything else is an error; callers should then try ParseFallback.
func Parse(raw string) (Message, error) {
        s := strings.TrimLeft(raw, " \t\r\n")
        var speech []string

        // Consume speech lines: `"text"` followed by a separator.
        // Canonical separator is a single space; a newline is accepted
        // leniently. A speech followed by newline+EOF is a "close"
        // (pure-speech turn, nil action).
        for {
                rest, line, ok := readSay(s)
                if !ok {
                        break
                }
                switch {
                case rest == "" || strings.HasPrefix(rest, " \t"[0:1]) || strings.HasPrefix(rest, "\t"):
                        // space separator (canonical) or end of input
                        tail := strings.TrimLeft(rest, " \t")
                        speech = append(speech, line)
                        if tail == "" {
                                return Message{Speech: speech, Raw: raw}, nil
                        }
                        s = tail
                case strings.HasPrefix(rest, "\n"):
                        tail := strings.TrimLeft(rest, " \t\r\n")
                        speech = append(speech, line)
                        if tail == "" {
                                return Message{Speech: speech, Raw: raw}, nil // close
                        }
                        s = tail
                default:
                        return Message{}, fmt.Errorf("unexpected %q after speech", rest[0])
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

func runeAt(s string) byte {
        if len(s) == 0 {
                return 0
        }
        return s[0]
}

func clamp(s string, n int) string {
        if len(s) <= n {
                return s
        }
        return s[:n] + "..."
}

// readSay reads one `"speech"` at the front of s; ok=false if s does not
// start a say line. The speech text may not contain quotes, newlines or @
// (matching the grammar class [^"\n@]+).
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
        if strings.ContainsAny(line, "\n\r@") {
                return s, "", false
        }
        if line == "" {
                return s, "", false // grammar requires at least one char
        }
        return rest, line, true
}

// parseAction parses exactly one @-verb from the front of s.
func parseAction(s string) (*Action, string, error) {
        if !strings.HasPrefix(s, "@") {
                return nil, "", fmt.Errorf("expected an @verb, found %q", clamp(s, 30))
        }
        verb := verb2(s)
        var err error
        var act *Action
        switch verb {
        case "@C", "@2", "@R", "@M":
                var x, y int
                x, y, s, err = twoNums(s[2:])
                if err != nil {
                        return nil, "", err
                }
                act = &Action{X: x, Y: y}
                switch verb {
                case "@C":
                        act.Kind = KClick
                case "@2":
                        act.Kind = KDblClick
                case "@R":
                        act.Kind = KRightClick
                case "@M":
                        act.Kind = KMove
                }
        case "@G":
                var x, y, x2, y2 int
                x, y, x2, y2, s, err = fourNums(s[2:])
                if err != nil {
                        return nil, "", err
                }
                act = &Action{Kind: KDrag, X: x, Y: y, X2: x2, Y2: y2}
        case "@S":
                var dx, dy int
                dx, dy, s, err = twoSDeltas(s[2:])
                if err != nil {
                        return nil, "", err
                }
                act = &Action{Kind: KScroll, DX: dx, DY: dy}
        case "@I", "@K", "@X":
                var arg string
                arg, s, err = readArg(s[2:])
                if err != nil {
                        return nil, "", err
                }
                switch verb {
                case "@I":
                        act = &Action{Kind: KType, Text: arg}
                case "@K":
                        act = &Action{Kind: KKey, Text: arg}
                case "@X":
                        act = &Action{Kind: KShell, Text: arg}
                }
        case "@W", "@P":
                var sec int
                sec, s, err = oneSec(s[2:])
                if err != nil {
                        return nil, "", err
                }
                if verb == "@W" {
                        act = &Action{Kind: KWatch, Seconds: sec}
                } else {
                        act = &Action{Kind: KPause, Seconds: sec}
                }
        case "@Q":
                var q string
                var opts []string
                q, opts, s, err = readAsk(s[2:])
                if err != nil {
                        return nil, "", err
                }
                act = &Action{Kind: KAsk, Question: q, Options: opts}
        case "@T":
                act = &Action{Kind: KThink}
                s = s[2:]
        case "@D":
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
        for len(opts) < 5 { // read at most 5 to detect over-limit
                var o string
                var e error
                o, s, e = readArg(s)
                if e != nil {
                        break
                }
                opts = append(opts, o)
        }
        if len(opts) < 2 {
                return "", nil, "", fmt.Errorf("@Q needs 2..4 options, got %d", len(opts))
        }
        if len(opts) > 4 {
                opts = opts[:4] // grammar's star can emit more; clamp to 4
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
	case KThink, KDone:
		return a.Kind.String()
	}
	return "?"
}
