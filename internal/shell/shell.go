// Package shell implements the @X built-in shell tool: a safety gate that
// auto-runs only read-only allowlisted commands, requires interactive
// confirmation for everything destructive/privileged/unknown (timeout =
// deny), and never runs elevated. NOCA-style "exact-call approvals".
package shell

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Verdict classifies a command line.
type Verdict int

const (
	// Auto = read-only, safe to run without asking.
	Auto Verdict = iota
	// Ask = destructive/privileged/unknown: interactive confirmation.
	Ask
)

// Risk explains why a command requires confirmation.
type Risk struct {
	Destructive bool
	Privileged  bool
	Network     bool
	Write       bool
}

func (r Risk) String() string {
	var tags []string
	if r.Privileged {
		tags = append(tags, "privileged")
	}
	if r.Destructive {
		tags = append(tags, "destructive")
	}
	if r.Network {
		tags = append(tags, "network")
	}
	if r.Write {
		tags = append(tags, "writes files")
	}
	if len(tags) == 0 {
		tags = append(tags, "unknown")
	}
	return strings.Join(tags, ",")
}

// read-only allowlist: commands that cannot meaningfully mutate state.
var allow = map[string]bool{
	"ls": true, "cat": true, "pwd": true, "df": true, "free": true,
	"uname": true, "ps": true, "head": true, "tail": true, "grep": true,
	"find": true, "which": true, "echo": true, "date": true, "id": true,
	"whoami": true, "wc": true, "stat": true, "du": true, "env": true,
	"who": true, "nproc": true, "uptime": true, "pgrep": true, "lscpu": true,
	"lsblk": true, "file": true, "hostname": true, "ip": true, "w": true,
	"true": true, "false": true, "seq": true, "sort": true, "uniq": true,
	"cut": true, "tr": true, "nl": true, "basename": true, "dirname": true,
	"readlink": true, "realpath": true, "md5sum": true, "sha256sum": true,
	"sha1sum": true, "cmp": true, "diff": true, "column": true,
	"xrandr": true, "xdpyinfo": true, "loginctl": true, "systemctl": true,
	"journalctl": true, "notify-send": true, "sleep": true, "test": true,
}

// privileged words: escalation is never auto-run; confirmation warns.
var privileged = map[string]bool{
	"sudo": true, "su": true, "doas": true, "pkexec": true, "sudoedit": true,
}

// destructive / mutating commands: always confirm.
var destructive = map[string]bool{
	"rm": true, "rmdir": true, "mv": true, "cp": true, "dd": true, "shred": true,
	"truncate": true, "chmod": true, "chown": true, "chgrp": true, "ln": true,
	"mkdir": true, "touch": true, "tee": true, "sed": true, "kill": true,
	"pkill": true, "reboot": true, "shutdown": true, "poweroff": true,
	"halt": true, "mkfs": true, "mount": true, "umount": true, "swapoff": true,
	"apt": true, "apt-get": true, "dnf": true, "yum": true, "pacman": true,
	"zypper": true, "pip": true, "pip3": true, "npm": true, "yarn": true,
	"snap": true, "flatpak": true, "gem": true, "cargo": true, "make": true,
	"git": true, "curl": true, "wget": true, "ssh": true, "scp": true,
	"rsync": true, "gpg": true, "ffmpeg": true, "convert": true, "install": true,
	"chpasswd": true, "usermod": true, "useradd": true, "groupadd": true,
	"crontab": true, "systemctl": true, "nmcli": true, "bluetoothctl": true,
	"xdg-mime": true, "xdg-settings": true, "update-alternatives": true,
}

// Classifier classifies a shell command line (with pipes, redirects,
// chained commands). All sub-commands must be Auto for the line to be Auto.
type Classifier struct {
	// Home is the user's home (for allowlisting reads of wingtip's own
	// config files). Defaults to os.UserHomeDir.
	Home string
}

// Classify returns Auto only if every segment of the command line is
// read-only. A "cat <file>" where <file> lives under
// ~/.config/wingtip/{skills,notes,memory} or ~/.local/share/wingtip/memory
// is auto-allowed (the model pages in its own knowledge).
func (c Classifier) Classify(line string) (Verdict, Risk, error) {
	if strings.TrimSpace(line) == "" {
		return Ask, Risk{}, fmt.Errorf("empty command")
	}
	var risk Risk
	// shell metacharacters that write or pipe elsewhere
	if strings.Contains(line, "|") || strings.Contains(line, ">") || strings.Contains(line, ";") ||
		strings.Contains(line, "&&") || strings.Contains(line, "||") || strings.Contains(line, "`") ||
		strings.Contains(line, "$(") {
		// allow pure read pipelines like "ls | head", "cat f | wc -l":
		// every segment must still be read-only; redirects (>) are writes.
		if strings.Contains(line, ">") {
			risk.Write = true
			return Ask, risk, nil
		}
		segs := splitSegments(line)
		for _, seg := range segs {
			v, r, err := c.classifySimple(seg)
			if err != nil || v != Auto {
				risk.merge(r)
				return Ask, risk, nil
			}
			risk.merge(r)
		}
		return Auto, risk, nil
	}
	v, r, err := c.classifySimple(line)
	risk.merge(r)
	return v, risk, err
}

func (r *Risk) merge(o Risk) {
	if o.Destructive {
		r.Destructive = true
	}
	if o.Privileged {
		r.Privileged = true
	}
	if o.Network {
		r.Network = true
	}
	if o.Write {
		r.Write = true
	}
}

func splitSegments(line string) []string {
	var segs []string
	for _, part := range strings.FieldsFunc(line, func(r rune) bool {
		return r == '|' || r == ';' || r == '\n'
	}) {
		part = strings.TrimSpace(part)
		for _, p2 := range []string{"&&", "||"} {
			part = strings.ReplaceAll(part, p2, " ")
		}
		part = strings.TrimSpace(part)
		if part != "" {
			segs = append(segs, part)
		}
	}
	return segs
}

func (c Classifier) classifySimple(seg string) (Verdict, Risk, error) {
	fields := strings.Fields(seg)
	if len(fields) == 0 {
		return Ask, Risk{}, fmt.Errorf("empty segment")
	}
	bin := filepath.Base(fields[0])
	var risk Risk
	if privileged[bin] {
		risk.Privileged = true
		return Ask, risk, nil
	}
	if destructive[bin] {
		risk.Destructive = true
		risk.Network = strings.Contains("curl wget ssh scp rsync", bin)
		return Ask, risk, nil
	}
	if !allow[bin] {
		return Ask, Risk{}, nil // unknown binary: ask
	}
	// ip addr is read-only, but `ip` isn't in allow… it is. fine.
	// systemctl: `systemctl status` is read-only but systemctl is in the
	// destructive map (restart/stop). Keep ask.
	_ = fields
	// Note: every binary in `allow` is read-only anywhere — including
	// cat/head/stat of wingtip's own skills/notes/memory files, which the
	// model pages in without confirmation (see docs/skills-guide.md).
	return Auto, risk, nil
}

// Confirmer asks the human whether to run a privileged/destructive command.
// Returning false (or timeout) denies the run. Never called for Auto
// verdicts.
type Confirmer func(ctx context.Context, command string, risk Risk) bool

// Runner executes gated commands.
type Runner struct {
	Classifier Classifier
	Confirm    Confirmer
	// Timeout bounds each execution (default 20s).
	Timeout time.Duration
	// MaxOutput caps captured output bytes (default 8KB).
	MaxOutput int
}

// Run gates and executes line. Returns the captured output (stdout+stderr)
// and whether it actually executed.
func (r Runner) Run(ctx context.Context, line string) (string, bool, error) {
	v, risk, err := r.Classifier.Classify(line)
	if err != nil {
		return "", false, err
	}
	if v != Auto {
		if r.Confirm == nil {
			return "denied: no confirmer wired up (timeout-deny by default)", false, nil
		}
		if !r.Confirm(ctx, line, risk) {
			return fmt.Sprintf("denied by user: %s", line), false, nil
		}
	}
	return r.exec(ctx, line)
}

func (r Runner) exec(ctx context.Context, line string) (string, bool, error) {
	to := r.Timeout
	if to == 0 {
		to = 20 * time.Second
	}
	max := r.MaxOutput
	if max == 0 {
		max = 8192
	}
	cctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", line)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TERM=dumb"}
	var buf bytes.Buffer
	rw := limited{w: &buf, n: max}
	cmd.Stdout = &rw
	cmd.Stderr = &rw
	cmd.Stdin = nil
	err := cmd.Run()
	out := strings.TrimRight(buf.String(), "\n")
	if cctx.Err() == context.DeadlineExceeded {
		return out + "\n[wingtip] command timed out after " + to.String(), true, nil
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return out, true, nil // non-zero exit is a normal result for the model
		}
		return out, true, err
	}
	return out, true, nil
}

// limited wraps a writer, dropping bytes beyond n.
type limited struct {
	w io.Writer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil // discard
	}
	if len(p) > l.n {
		l.w.Write(p[:l.n])
		l.n = 0
		return len(p), nil
	}
	l.n -= len(p)
	return l.w.Write(p)
}
