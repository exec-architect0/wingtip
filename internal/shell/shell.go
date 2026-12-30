// Package shell implements the @X built-in shell tool: a safety gate that
// auto-runs only read-only commands, requires interactive confirmation
// for everything else (timeout = deny), and never runs elevated. The
// line is parsed the way sh would parse it, so a command hidden behind a
// quote, an expansion or a pipeline is judged by what it runs, not by
// what the text happens to contain.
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
	"syscall"
	"time"

	"github.com/exec-architect0/wingtip/internal/config"
)

// Verdict classifies a command line.
type Verdict int

const (
	// Auto = read-only, safe to run without asking.
	Auto Verdict = iota
	// Ask = everything else: interactive confirmation.
	Ask
)

// Risk explains why a command requires confirmation.
type Risk struct {
	Destructive bool
	Privileged  bool
	Network     bool
	Write       bool
	Secrets     bool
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
	if r.Secrets {
		tags = append(tags, "reads credentials")
	}
	if len(tags) == 0 {
		tags = append(tags, "unknown")
	}
	return strings.Join(tags, ",")
}

// readOnlyBinaries cannot change anything whatever arguments they get,
// except in the forms that policies (policy.go) spell out. They must be
// called by bare name: a path such as /tmp/ls names whatever sits there.
var readOnlyBinaries = map[string]bool{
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

// destructive / mutating commands: always confirm. systemctl is not
// here: its read-only subcommands are listed in policy.go.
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
	"crontab": true, "nmcli": true, "bluetoothctl": true,
	"xdg-mime": true, "xdg-settings": true, "update-alternatives": true,
}

// networkBinaries are the destructive ones that also reach the network.
var networkBinaries = map[string]bool{
	"curl": true, "wget": true, "ssh": true, "scp": true, "rsync": true,
}

// Classifier classifies a shell command line (with pipes, redirects,
// chained commands). Every command of the line must be read-only for the
// line to run without asking.
type Classifier struct {
	// Home is the user's home directory. Defaults to os.UserHomeDir.
	Home string
	// ConfigDir is wingtip's configuration directory. Its wingtip.toml
	// holds the api_key and is never read without confirmation.
	// Defaults to $XDG_CONFIG_HOME/wingtip or ~/.config/wingtip.
	ConfigDir string
}

// NewClassifier returns a classifier for the current user: the home
// directory and wingtip's configuration directory.
func NewClassifier() Classifier {
	return Classifier{
		Home:      os.Getenv("HOME"),
		ConfigDir: filepath.Dir(config.Path()),
	}
}

// Classify returns Auto only if every command of the line is read-only
// and none of its arguments names a credential store.
func (c Classifier) Classify(line string) (Verdict, Risk, error) {
	if strings.TrimSpace(line) == "" {
		return Ask, Risk{}, fmt.Errorf("empty command")
	}
	sc, err := lex(line)
	if err != nil {
		return Ask, Risk{}, err
	}
	if len(sc.cmds) == 0 {
		return Ask, Risk{}, fmt.Errorf("empty command")
	}
	var risk Risk
	if sc.write {
		risk.Write = true
		return Ask, risk, nil
	}
	if sc.other || sc.redirect {
		return Ask, risk, nil
	}
	for _, cmd := range sc.cmds {
		v, r := c.classify(cmd)
		risk.merge(r)
		if v != Auto {
			return Ask, risk, nil
		}
	}
	return Auto, risk, nil
}

func (c Classifier) classify(cmd command) (Verdict, Risk) {
	name := cmd.words[0]
	// a bare name resolved through PATH: no directory, no expansion
	if name.dollar || name.glob || name.brace || name.tilde ||
		strings.ContainsRune(name.text, '/') {
		return Ask, Risk{}
	}
	switch {
	case privileged[name.text]:
		return Ask, Risk{Privileged: true}
	case destructive[name.text]:
		return Ask, Risk{Destructive: true, Network: networkBinaries[name.text]}
	}
	if !readOnlyBinaries[name.text] {
		return Ask, Risk{} // unknown binary: ask
	}
	args := cmd.words[1:]
	if policy := policies[name.text]; policy != nil {
		if d := policy(argText(args)); !d.ok {
			return Ask, d.risk
		}
	}
	for _, w := range args {
		// a variable or command expansion is only known when it runs
		if w.dollar || w.brace {
			return Ask, Risk{}
		}
		if c.secret(w) {
			return Ask, Risk{Secrets: true}
		}
	}
	return Auto, Risk{}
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
	if o.Secrets {
		r.Secrets = true
	}
}

// Confirmer asks the human whether to run a command. Returning false (or
// timeout) denies the run. Never called for Auto verdicts.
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
	// Real approved work (builds, installs, searches) regularly runs
	// past 20 s and produces more than 8 KB — the old defaults cut
	// both off and reported the command as finished with a truncated
	// tail the model mistook for the whole output. The gate (what is
	// allowed to run without asking) is untouched; only the execution
	// bounds moved. Both are still per-run configurable.
	to := r.Timeout
	if to == 0 {
		to = 60 * time.Second
	}
	max := r.MaxOutput
	if max == 0 {
		max = 64 * 1024
	}
	cctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", line)
	// sh leads its own process group and the whole group is killed when
	// the command runs out of time: the children of a pipeline would
	// otherwise outlive sh and keep the output pipe open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	// the child gets nothing else of wingtip's environment — except the
	// session plumbing the advertised read-only tools genuinely need:
	// `systemctl --user`, `loginctl`, `journalctl` and `notify-send` all
	// fail with "failed to connect to bus" without these two (both are
	// session identifiers, not credentials)
	env := []string{"PATH=" + path, "HOME=" + os.Getenv("HOME"), "TERM=dumb", "LANG=C.UTF-8"}
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env = env
	var buf bytes.Buffer
	rw := limited{w: &buf, n: max}
	cmd.Stdout = &rw
	cmd.Stderr = &rw
	cmd.Stdin = nil
	err := cmd.Run()
	out := strings.TrimRight(buf.String(), "\n")
	switch {
	case cctx.Err() == context.DeadlineExceeded:
		return out + "\n[wingtip] command timed out after " + to.String(), true, nil
	case ctx.Err() != nil:
		return out, true, ctx.Err() // the task was stopped while the command ran
	case err != nil:
		if _, ok := err.(*exec.ExitError); !ok && err != exec.ErrWaitDelay {
			return out, true, err // sh itself could not run
		}
	}
	// a non-zero exit is a normal result for the model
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

// Sheller adapts Runner to the agent's Sheller interface (the error is
// folded into the output the model reads).
type Sheller struct{ Runner *Runner }

// Run gates and executes one command line.
func (s Sheller) Run(ctx context.Context, command string) (string, bool) {
	if s.Runner == nil {
		return "denied: no shell runner wired up", false
	}
	out, ran, err := s.Runner.Run(ctx, command)
	if err != nil {
		return fmt.Sprintf("%s\n[shell error: %v]", out, err), false
	}
	return out, ran
}
