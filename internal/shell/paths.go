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
	for _, base := range c.bases(t) {
		if c.isSecret(c.canon(base)) {
			return true
		}
		if w.glob {
			matches, _ := filepath.Glob(base)
			for _, m := range matches {
				if c.isSecret(c.canon(m)) {
					return true
				}
			}
		}
	}
	return false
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

// canon cleans a path and resolves the symlinks of its existing part, so
// an alias of a credential directory is recognized as well.
func canon(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p
	}
	return filepath.Join(canon(dir), filepath.Base(p))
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
	// the environment of a process holds its API keys
	if rest, ok := strings.CutPrefix(p, "/proc/"); ok {
		parts := strings.Split(rest, "/")
		if len(parts) == 2 && parts[1] == "environ" &&
			(parts[0] == "self" || parts[0] == "thread-self" || isDigits(parts[0])) {
			return true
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
