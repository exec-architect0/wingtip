package shell

import (
	"errors"
	"strings"
)

// A command line is lexed into commands separated by |, ||, &&, ; or a
// newline, each made of words. A word records which expansions the shell
// would still apply when it runs: their results cannot be inspected
// beforehand, so a word that has one is never auto-run unless the gate
// can evaluate it itself (a tilde, a glob).
type word struct {
	text   string // with quotes removed
	quoted bool   // contains quote characters
	dollar bool   // an unquoted $…: parameter, arithmetic or command expansion
	glob   bool   // an unquoted * ? or [
	brace  bool   // an unquoted { or }
	tilde  bool   // starts with an unquoted ~
}

type command struct {
	words []word
}

type script struct {
	cmds     []command
	redirect bool // an input redirection or a here-document
	write    bool // an output redirection to anything but /dev/null
	other    bool // a background job, a subshell or a process substitution
}

var errSyntax = errors.New("unterminated quote, escape or redirection")

// meta are the characters that end a word when they are unquoted.
const meta = "|&;()<> \t\n"

// lex splits a command line the way sh would. It does not expand
// anything; it only reports where an expansion would happen.
func lex(s string) (script, error) {
	var sc script
	var cur command
	flush := func() {
		if len(cur.words) > 0 {
			sc.cmds = append(sc.cmds, cur)
			cur = command{}
		}
	}
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			i++
		case c == '#':
			// a comment starts a word, never the middle of one: "a#b" is
			// a word, "a #b" is a comment
			if i == 0 || strings.IndexByte(meta, s[i-1]) >= 0 {
				// a comment ends at the NEWLINE, not at the end of the
				// string: sh still runs every later line, so the gate
				// must keep lexing (returning here once made it blind
				// to everything after a comment on multi-line input)
				for i < len(s) && s[i] != '\n' {
					i++
				}
				continue
			}
			w, next, err := readWord(s, i)
			if err != nil {
				return sc, err
			}
			i = next
			cur.words = append(cur.words, w)
			continue
		case c == '\n' || c == ';':
			flush()
			i++
		case c == '|':
			flush()
			i++
			if i < len(s) && (s[i] == '|' || s[i] == '&') {
				i++
			}
		case c == '&' && i+1 < len(s) && s[i+1] == '>':
			i++ // &> and &>>: an output redirection
			var err error
			if i, err = lexRedirect(s, i, &sc); err != nil {
				return sc, err
			}
		case c == '&':
			if i+1 < len(s) && s[i+1] == '&' {
				i++
			} else {
				sc.other = true
			}
			flush()
			i++
		case c == '(' || c == ')':
			sc.other = true
			i++
		case c == '<' || c == '>':
			var err error
			if i, err = lexRedirect(s, i, &sc); err != nil {
				return sc, err
			}
		default:
			w, next, err := readWord(s, i)
			if err != nil {
				return sc, err
			}
			i = next
			// 2>/dev/null: digits glued to a redirection are its file
			// descriptor, not an argument
			if !w.quoted && isDigits(w.text) && i < len(s) && (s[i] == '<' || s[i] == '>') {
				continue
			}
			cur.words = append(cur.words, w)
		}
	}
	flush()
	return sc, nil
}

// lexRedirect consumes the redirection that starts at s[i] ('<' or '>').
func lexRedirect(s string, i int, sc *script) (int, error) {
	c := s[i]
	op := s[i : i+1]
	i++
	if i < len(s) {
		switch s[i] {
		case c: // >> or <<
			op += s[i : i+1]
			i++
		case '&': // >& or <&: a file-descriptor copy, or a file in bash
			op += "&"
			i++
		case '<', '>': // <>: opened for reading and writing
			op += s[i : i+1]
			i++
		case '|': // >|: clobber
			op += "|"
			i++
		case '(':
			sc.other = true // <( or >(: process substitution
			return i, nil
		}
	}
	j := i
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= len(s) {
		return i, errSyntax
	}
	w, next, err := readWord(s, j)
	if err != nil || next == j {
		return j, errSyntax
	}
	plain := !w.dollar && !w.glob && !w.brace && !w.tilde
	switch op {
	case ">", ">>", "<>", ">|":
		if !(plain && w.text == "/dev/null") {
			sc.write = true
		}
	case ">&":
		if !(plain && (w.text == "-" || isDigits(w.text))) {
			sc.write = true
		}
	case "<", "<<":
		sc.redirect = true
	case "<&":
		if !(plain && (w.text == "-" || isDigits(w.text))) {
			sc.redirect = true
		}
	default: // <| and the like: not something the gate can reason about
		sc.other = true
	}
	return next, nil
}

// readWord reads one word starting at s[i], which must not be blank.
func readWord(s string, i int) (word, int, error) {
	var w word
	var b []byte
	began := false
	for i < len(s) {
		c := s[i]
		if strings.IndexByte(meta, c) >= 0 {
			break
		}
		switch c {
		case '\\':
			if i+1 >= len(s) {
				return w, i, errSyntax
			}
			if s[i+1] != '\n' { // backslash-newline continues the line
				b = append(b, s[i+1])
			}
			i += 2
		case '\'':
			w.quoted = true
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return w, i, errSyntax
			}
			b = append(b, s[i+1:i+1+end]...)
			i += end + 2
		case '"':
			w.quoted = true
			i++
			closed := false
			for i < len(s) {
				if s[i] == '"' {
					closed = true
					i++
					break
				}
				switch s[i] {
				case '\\':
					if i+1 >= len(s) {
						return w, i, errSyntax
					}
					switch s[i+1] {
					case '$', '`', '"', '\\':
						b = append(b, s[i+1])
					case '\n':
					default:
						b = append(b, '\\', s[i+1])
					}
					i += 2
				case '$', '`':
					w.dollar = true
					b = append(b, s[i])
					i++
				default:
					b = append(b, s[i])
					i++
				}
			}
			if !closed {
				return w, i, errSyntax
			}
		case '$', '`':
			// a dollar with nothing to expand is literal text in sh
			if c == '$' && (i+1 >= len(s) || !dollarStarts(s[i+1])) {
				b = append(b, c)
				i++
				break
			}
			w.dollar = true
			b = append(b, c)
			i++
		case '{', '}':
			w.brace = true
			b = append(b, c)
			i++
		case '*', '?', '[':
			w.glob = true
			b = append(b, c)
			i++
		case '~':
			if !began { // only a tilde that starts the word is expanded
				w.tilde = true
			}
			b = append(b, c)
			i++
		default:
			b = append(b, c)
			i++
		}
		began = true
	}
	w.text = string(b)
	return w, i, nil
}

// dollarStarts reports whether the character after a "$" begins an
// expansion (a name, a brace, a parenthesis or a special parameter).
func dollarStarts(c byte) bool {
	switch {
	case c == '{', c == '(', c == '?', c == '#', c == '$', c == '!', c == '@', c == '*', c == '-', c == '\'':
		return true
	}
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}
