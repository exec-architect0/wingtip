package shell

import (
	"os"
	"path/filepath"
	"strings"
)

// Credential stores. No command runs automatically while one of its
// paths is among its arguments; everywhere else reads are approved,
// including wingtip's own skills, notes and memory files, which the model
// pages in without asking.
var secretDirs = []string{
	".ssh", ".gnupg", ".local/share/gnupg", ".aws", ".azure", ".config/gh",
	".config/gcloud", ".kube", ".docker", ".password-store",
	".local/share/keyrings",
}

var secretFiles = []string{".netrc", ".git-credentials", ".npmrc", ".pypirc"}

func (c Classifier) home() string {
	if c.Home != "" {
		return c.Home
	}
	home, _ := os.UserHomeDir()
	return home
}

func (c Classifier) configDir() string {
	if c.ConfigDir != "" {
		return c.ConfigDir
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "wingtip")
	}
	return filepath.Join(c.home(), ".config", "wingtip")
}

// secret reports whether a word names a credential store: directly,
// through a symlink, or through a glob that matches it.
func (c Classifier) secret(w word) bool {
	t := w.text
	if strings.HasPrefix(t, "--") { // an option's attached value: --file=~/…
		if eq := strings.IndexByte(t, '='); eq >= 0 {
			t = t[eq+1:]
		}
	}
	if t == "" {
		return false
	}
	if w.tilde {
		switch {
		case t == "~":
			t = c.home()
		case strings.HasPrefix(t, "~/"):
			t = filepath.Join(c.home(), t[2:])
		default:
			return true // ~user/…: another account's home
		}
	}
	// a value glued to a SHORT option (-f/home/x/.ssh/id_rsa) hides
	// the path from the plain form checks — GNU tools accept it, so
	// the gate must too: also test the path suffixes inside the token
	if strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") {
		for i := 1; i < len(t); i++ {
			if t[i] != '/' {
				continue
			}
			if c.secretPath(t[i:]) {
				return true
			}
		}
	}
	for _, base := range c.bases(t) {
		if c.secretPath(base) {
			return true
		}
		if w.glob {
			matches, _ := filepath.Glob(base)
			for _, m := range matches {
				if c.secretPath(m) {
					return true
				}
			}
		}
	}
	return false
}

// secretPath reports whether p — or any path it resolves through, one
// symlink hop at a time — names a credential store. A single
// EvalSymlinks pass sees only the first and last names of a chain: an
// alias (~/keys) pointing at a symlinked ~/.ssh hides the secret middle
// hop, so every hop's name is checked.
func (c Classifier) secretPath(p string) bool {
	p = filepath.Clean(p)
	for hop := 0; hop < 32; hop++ {
		if c.isSecret(p) {
			return true
		}
		next, resolved := resolveHop(p)
		if !resolved || next == p {
			return false
		}
		p = next
	}
	return false
}

// resolveHop resolves the leftmost symlink component of p and returns
// the result with the rest of the path appended; ok is false when no
// component is a symlink.
func resolveHop(p string) (next string, ok bool) {
	var prefix string
	rest := p
	if filepath.IsAbs(p) {
		prefix = "/"
		rest = strings.TrimPrefix(p, "/")
	}
	for rest != "" {
		var comp string
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			comp, rest = rest[:i], rest[i+1:]
		} else {
			comp, rest = rest, ""
		}
		candidate := filepath.Join(prefix, comp)
		if target, err := os.Readlink(candidate); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(prefix, target) // relative to the link's directory
			}
			return filepath.Join(target, rest), true
		}
		prefix = candidate
	}
	return p, false
}

// bases lists where a word could point: itself when absolute, otherwise
// the same relative path under the home directory and under the working
// directory.
func (c Classifier) bases(t string) []string {
	if filepath.IsAbs(t) {
		return []string{t}
	}
	bases := []string{filepath.Join(c.home(), t)}
	if cwd, err := os.Getwd(); err == nil {
		bases = append(bases, filepath.Join(cwd, t))
	}
	return bases
}

func (c Classifier) isSecret(p string) bool {
	home := c.home()
	for _, f := range secretFiles {
		if p == filepath.Join(home, f) {
			return true
		}
	}
	for _, d := range secretDirs {
		if under(p, filepath.Join(home, d)) {
			return true
		}
	}
	if p == filepath.Join(c.configDir(), "wingtip.toml") { // holds the api_key
		return true
	}
	// the environment of a process holds its API keys. Flag every form
	// that names an environ file: /proc/<pid>/environ, /proc/self/environ
	// and the thread aliases /proc/<pid>/task/<tid>/environ (which carry
	// the identical data and once slipped past an exact-shape check).
	if rest, ok := strings.CutPrefix(p, "/proc/"); ok {
		parts := strings.Split(rest, "/")
		if parts[len(parts)-1] == "environ" {
			platonic := true
			for _, part := range parts[:len(parts)-1] {
				if !isDigits(part) && part != "self" && part != "thread-self" && part != "task" {
					platonic = false
					break
				}
			}
			if platonic {
				return true
			}
		}
	}
	return false
}

func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
