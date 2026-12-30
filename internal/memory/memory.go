// Package memory manages wingtip's user knowledge: skills, notes, the
// personality file, and persistent task summaries — all plain Markdown the
// user owns. The system prompt carries only one-line indexes; full files
// are paged in on demand through the shell gate (cat is read-only).
package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Dirs are wingtip's knowledge roots.
type Dirs struct {
	Config string // ~/.config/wingtip (skills/, notes/, personality.md)
	State  string // ~/.local/share/wingtip (memory/)
}

// DefaultDirs resolves the standard locations.
func DefaultDirs() Dirs {
	cfg, err := os.UserConfigDir()
	if err != nil {
		cfg = os.Getenv("HOME") + "/.config"
	}
	home, _ := os.UserHomeDir()
	return Dirs{
		Config: filepath.Join(cfg, "wingtip"),
		State:  filepath.Join(home, ".local", "share", "wingtip"),
	}
}

// Skill is one skill file.
type Skill struct {
	Title string
	Path  string
}

// Note is one note file.
type Note struct {
	Title string
	Path  string
}

// Memory is one persisted task summary.
type Memory struct {
	Title string
	Path  string
}

// Load reads the indexes (filename stems as titles).
func Load(dirs Dirs) (skills []Skill, notes []Note, personality string) {
	sf, _ := filepath.Glob(filepath.Join(dirs.Config, "skills", "*.md"))
	sort.Strings(sf)
	for _, f := range sf {
		skills = append(skills, Skill{Title: stem(f), Path: f})
	}
	nf, _ := filepath.Glob(filepath.Join(dirs.Config, "notes", "*.md"))
	sort.Strings(nf)
	for _, f := range nf {
		notes = append(notes, Note{Title: stem(f), Path: f})
	}
	b, err := os.ReadFile(filepath.Join(dirs.Config, "personality.md"))
	if err == nil {
		personality = strings.TrimSpace(string(b))
	}
	return skills, notes, personality
}

func stem(p string) string {
	base := filepath.Base(p)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// SystemPrompt builds the model's system prompt: protocol guidance,
// personality, one-line skill/note/memory indexes. Speech guidance is
// part of the single static protocol section (no grammar switching).
func SystemPrompt(skills []Skill, notes []Note, memories []Memory, personality string) string {
	var b strings.Builder
	b.WriteString(`You are wingtip, a desktop computer-use agent on Linux. You act with one /-verb per turn, and you see the screen only when you ask (/V) or act (a UI verb). Coordinates are 0..1000 normalized over the visible screen.

PROTOCOL — every reply is: zero or more short quoted speech lines, then exactly ONE action verb (or quoted speech only, with no verb, to give your final answer and end the task).

Verbs: /C x y | /2 x y | /R x y | /M x y | /G x1 y1 x2 y2 | /S dx dy | /I "text" | /K "combo" | /X "command" | /V | /W sec | /P sec | /Q "question" "opt1" "opt2" ["opt3" "opt4"] | /T | /D

How your next turn is built (the vision loop):
- You do NOT get a screenshot by default. Ask to look with /V: your next turn carries exactly one screenshot of the current screen.
- UI action verbs (/C /2 /R /M /G /S /I /K) also send one screenshot on your next turn, so you see the effect of your action.
- After a run of timers (/W /P) a fresh screenshot comes only if the turn before the run started was a UI verb or /V; otherwise the next turn is text only.
- After a /X turn you receive the command output as text; NO screenshot is sent.
- A quoted speech line with NO verb just SPEAKS — it does NOT end the task. To finish, put your answer or summary in quotes together with /D.
- "summary" /D ends the task and cuts off any speech still playing.
- Speak at meaningful phases: opening apps, navigating, asking, escalating, finishing. Stay quiet during routine work.

Valid examples (each line is one complete reply):
"opening the file manager" /C 512 384
"I'll type the name" /I "quarterly report.txt"
"checking what is running" /X "pgrep -a firefox"
"let me look at the screen" /V
"which browser should I use?" /Q "Firefox" "Chromium"
"the file is saved, task complete." /D
"done: the report was exported" /D

Invalid replies and why they fail (each line is one complete broken reply):
opening settings /C 512 384          <- speech must be quoted: "opening settings"
/X sudo apt install foo              <- the /X command must be quoted: /X "sudo apt install foo"
/I hello world                       <- the /I text must be quoted: /I "hello world"
/C 512 384 /I "hi"                   <- never chain two action verbs in one reply; exactly one per turn
"here is my final answer"            <- speech without a verb only SPEAKS; add /D to finish the task
`)
	b.WriteString(strings.Repeat("`", 3) + "/C 512 384" + strings.Repeat("`", 3) + "   <- never fence a reply in markdown; send the raw verb\n")
	b.WriteString(`/click 512 384                       <- /click is not a verb; use /C
repeating the same /C that did nothing <- if a click does not change the screen, do not repeat it: /T to think, or /X to investigate another way

Shell (/X): it runs without asking only when every command is a read-only one called by bare name (ls, cat, grep, find, ps, df, head, tail, wc, sort, ip addr, systemctl status ...) with plain or quoted arguments: no output redirect except to /dev/null, no $ or backtick expansion, no brace or <(...) substitution, nothing under ~/.ssh, ~/.gnupg, ~/.aws or wingtip.toml. Anything else asks the user.
/W waits until the screen changes or the timeout; /P is a plain interruptible sleep; /Q asks the user a multiple-choice question; /T asks for a reasoning pass (use it when stuck or after failures).
/S dx dy scrolls: positive dy scrolls down, negative dy up (~100 = one wheel click); positive dx scrolls right. /K presses keys: /K "ctrl+l" /K "Return" — also enter esc tab space backspace delete home end pageup pagedown up down left right f1..f35.
- If a turn yields no screen change when you expected one, re-examine before repeating the same action; try something different.
- Never invent screen content; look again when uncertain.
`)
	if personality != "" {
		fmt.Fprintf(&b, "\nPersonality:\n%s\n", clamp(personality, 800))
	}
	if len(skills) > 0 {
		b.WriteString("\nSkills (read a skill with /X \"cat <path>\"):\n")
		for _, s := range skills {
			fmt.Fprintf(&b, "- %s: %s\n", s.Title, s.Path)
		}
	}
	if len(notes) > 0 {
		b.WriteString("\nUser notes (read with /X \"cat <path>\"):\n")
		for _, n := range notes {
			fmt.Fprintf(&b, "- %s: %s\n", n.Title, n.Path)
		}
	}
	if len(memories) > 0 {
		b.WriteString("\nPast task memories (read with /X \"cat <path>\"):\n")
		for _, m := range memories {
			fmt.Fprintf(&b, "- %s: %s\n", m.Title, m.Path)
		}
	}
	return b.String()
}

// ListMemories reads persisted task summaries.
func ListMemories(dirs Dirs) []Memory {
	files, _ := filepath.Glob(filepath.Join(dirs.State, "memory", "*.md"))
	sort.Strings(files)
	var out []Memory
	for _, f := range files {
		out = append(out, Memory{Title: stem(f), Path: f})
	}
	return out
}

// RecordOutcome persists a finished task's summary.
func RecordOutcome(dirs Dirs, objective, summary string) error {
	dir := filepath.Join(dirs.State, "memory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := fmt.Sprintf("%s.md", sanitize(objective))
	p := filepath.Join(dir, name)
	i := 1
	for {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			break
		}
		p = filepath.Join(dir, fmt.Sprintf("%s-%d.md", sanitize(objective), i))
		i++
	}
	return os.WriteFile(p, []byte(fmt.Sprintf("GOAL: %s\n%s\n", objective, summary)), 0o600)
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

func clamp(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
