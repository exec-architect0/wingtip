package protocol

import (
        "fmt"
        "regexp"
        "strings"
)

// Fallback parsing for cloud endpoints without grammar enforcement.
// Strategy: strip markdown fences, collect quoted speech runs, find the
// first line that matches a verb; ignore surrounding prose.

var verbLine = regexp.MustCompile(`(?m)^\s*(@(?:C|2|R|M|G|S|I|K|X|W|P|Q|T|D)\b.*)$`)
var sayRe = regexp.MustCompile(`"([^"\n@]{1,300})"`)
var argRe = regexp.MustCompile(`"([^"\n]+)"`)
var spaces = regexp.MustCompile(`\s+`)

// ParseFallback parses a tolerant response: prose, fences, stray
// newlines and trailing commentary are ignored. If no verb is found but
// quoted speech exists, the result is a pure-speech message with nil
// action.
func ParseFallback(raw string) (Message, error) {
        clean := strings.ReplaceAll(raw, "```", "")
        // Speech lines: quoted runs appearing before the verb.
        verbLoc := verbLine.FindStringSubmatchIndex(clean)
        head := clean
        if verbLoc != nil {
                head = clean[:verbLoc[0]]
        }
        var speech []string
        for _, m := range sayRe.FindAllStringSubmatchIndex(head, -1) {
                if t := clean[m[2]:m[3]]; t != "" {
                        speech = append(speech, t)
                }
        }

        if verbLoc == nil {
                if len(speech) > 0 {
                        return Message{Speech: speech, Raw: raw}, nil
                }
                return Message{}, fmt.Errorf("no action or speech in response")
        }

        line := strings.TrimSpace(clean[verbLoc[2]:verbLoc[3]])
        line = spaces.ReplaceAllString(line, " ")
        act, _, err := parseAction(line)
        if err != nil {
                return Message{}, err
        }
        return Message{Speech: speech, Action: act, Raw: raw}, nil
}

// Canonical renders a Message back to canonical wire form (speech lines
// joined by spaces, then the verb). Used when wingtip echoes an assistant
// turn into the transcript — minimal tokens, cache-friendly.
func (m Message) Canonical() string {
	var b strings.Builder
	for _, sp := range m.Speech {
		b.WriteString(`"`)
		b.WriteString(sp)
		b.WriteString(`" `)
	}
	if a := m.Action; a != nil {
		b.WriteString(a.Wire())
		b.WriteString("\n")
	} else {
		b.WriteString("\n") // pure speech turn
	}
	return b.String()
}

func sanitize(s string) string {
	r := strings.NewReplacer(`"`, "'", "\n", " ", "\r", "")
	return r.Replace(s)
}
