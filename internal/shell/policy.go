package shell

import (
	"regexp"
	"strings"
)

// Most binaries in readOnlyBinaries cannot change anything whatever
// arguments they get. The rest have one form that writes a file, changes
// system state or runs another command; a policy decides per binary
// whether the arguments given are one of its read-only forms. A policy
// that is not sure says so, and the command asks.

type decision struct {
	ok   bool
	risk Risk // why the command asks when ok is false
}

var (
	plain    = decision{ok: true}
	unknown  = decision{}
	mutating = decision{risk: Risk{Destructive: true}}
	writing  = decision{risk: Risk{Destructive: true, Write: true}}
)

// optRules lists the options a binary may take in an auto-run. A long
// option that needs a value carries it after "=" (--date=tomorrow); short
// flags named in shortValue take the rest of the cluster or the next
// word. Options are matched exactly, so an option the rules do not name
// (one that writes, or a future one) makes the command ask.
type optRules struct {
	short      string // one-letter flags
	shortValue string // one-letter flags whose value is the rest or the next word
	long       []string
}

// split returns the operands, and false when an option is not allowed.
func (r optRules) split(args []string) ([]string, bool) {
	var ops []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(ops, args[i+1:]...), true
		case strings.HasPrefix(a, "--"):
			if !r.longOK(a[2:]) {
				return nil, false
			}
		case len(a) > 1 && a[0] == '-':
			for k := 1; k < len(a); k++ {
				ch := a[k]
				if strings.ContainsRune(r.short, rune(ch)) {
					continue
				}
				if strings.ContainsRune(r.shortValue, rune(ch)) {
					if k == len(a)-1 { // the value is the next word
						i++
						if i >= len(args) {
							return nil, false
						}
					}
					break
				}
				return nil, false
			}
		default:
			ops = append(ops, a)
		}
	}
	return ops, true
}

func (r optRules) longOK(name string) bool {
	for _, l := range r.long {
		l = strings.TrimPrefix(l, "--") // name arrives without the dashes
		if strings.HasSuffix(l, "=") {
			if strings.HasPrefix(name, l) {
				return true
			}
		} else if name == l {
			return true
		}
	}
	return false
}

// argText returns the command's arguments with quotes removed.
func argText(ws []word) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = w.text
	}
	return out
}

// policies are the binaries whose arguments decide whether they are
// read-only.
var policies = map[string]func(args []string) decision{
	"systemctl": subcommands([]string{
		"status", "show", "help", "cat", "is-active", "is-enabled", "is-failed",
		"is-system-running", "list-units", "list-sockets", "list-timers",
		"list-jobs", "list-unit-files", "list-dependencies", "list-machines",
		"list-paths", "get-default", "show-environment",
	}, optRules{
		short: "laqv",
		long: []string{
			"--no-pager", "--no-legend", "--no-ask-password", "--full", "--all",
			"--value", "--plain", "--user", "--system", "--show-types",
			"--failed", "--quiet", "--verbose", "--recursive", "--no-wall",
			"--no-block", "--lines=", "--property=", "--type=", "--state=",
			"--boot=",
		},
	}),
	"loginctl": subcommands([]string{
		"list-sessions", "session-status", "show-session", "list-users",
		"user-status", "show-user", "list-seats", "seat-status", "show-seat",
		"list-inhibitors",
	}, optRules{
		short: "alq",
		long: []string{
			"--no-pager", "--no-legend", "--no-ask-password", "--full", "--all",
			"--value", "--quiet", "--property=", "--properties=",
		},
	}),
	// hostname NAME and hostname -F file set the system's name.
	"hostname": noOperands(optRules{
		short: "sfdiIy",
		long: []string{
			"--short", "--fqdn", "--long", "--domain", "--ip-address",
			"--all-fqdns", "--all-ip-addresses", "--yp", "--nis",
		},
	}),
	// every xrandr argument beyond a query reconfigures an output.
	"xrandr": noOperands(optRules{
		short: "qh",
		long: []string{
			"--query", "--current", "--prop", "--properties", "--verbose",
			"--help", "--version",
		},
	}),
	"date":       dateArgs,
	"env":        envArgs,
	"find":       findArgs,
	"sort":       sortArgs,
	"uniq":       uniqArgs,
	"file":       fileArgs,
	"journalctl": journalctlArgs,
	"ip":         ipArgs,
}

// subcommands accepts the read-only subcommands of a service manager.
func subcommands(readOnly []string, rules optRules) func([]string) decision {
	return func(args []string) decision {
		ops, ok := rules.split(args)
		if !ok {
			return unknown
		}
		if len(ops) == 0 { // bare: lists what is there
			return plain
		}
		for _, s := range readOnly {
			if ops[0] == s {
				return plain
			}
		}
		return mutating
	}
}

// noOperands accepts the given options and no operand at all.
func noOperands(rules optRules) func([]string) decision {
	return func(args []string) decision {
		ops, ok := rules.split(args)
		if !ok {
			return unknown
		}
		if len(ops) > 0 {
			return mutating
		}
		return plain
	}
}

var dateOptions = optRules{
	short: "uRI",
	long: []string{
		"--utc", "--universal", "--rfc-email", "--rfc-3339=", "--iso-8601",
		"--iso-8601=", "--debug", "--date=", "--file=", "--reference=",
	},
}

// dateArgs allows the display forms: options and at most one +FORMAT
// operand. A date operand or -s / --set sets the clock.
func dateArgs(args []string) decision {
	ops, ok := dateOptions.split(args)
	if ok && len(ops) <= 1 && (len(ops) == 0 || strings.HasPrefix(ops[0], "+")) {
		return plain
	}
	for _, a := range args {
		if a == "-s" || strings.HasPrefix(a, "--set") {
			return mutating
		}
	}
	return unknown
}

var (
	envOptions = optRules{short: "0iv", long: []string{"--null", "--ignore-environment", "--debug", "--help", "--version"}}
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// envArgs allows printing the environment with assignments added. Any
// other operand is a command that env would run; -S would split one.
func envArgs(args []string) decision {
	ops, ok := envOptions.split(args)
	if !ok {
		return unknown
	}
	for _, o := range ops {
		if !assignment.MatchString(o) {
			return unknown
		}
	}
	return plain
}

// findArgs rejects the actions that delete, that run a command and that
// write a file (-printf only writes to stdout).
func findArgs(args []string) decision {
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "-fprint"), strings.HasPrefix(a, "-fprintf"), a == "-fls":
			return writing
		case a == "-delete", a == "-exec", a == "-execdir", a == "-ok", a == "-okdir":
			return mutating
		}
	}
	return plain
}

// sortArgs rejects -o / --output and --compress-program, which runs the
// named program on the input.
func sortArgs(args []string) decision {
	for _, a := range args {
		// GNU getopt accepts any unambiguous abbreviation: --comp=… is
		// --compress-program (arbitrary program execution, proven
		// live). A long option is dangerous when it IS the dangerous
		// name with a value attached (--output=x) OR an abbreviation
		// of it (--comp, --comp=x): compare the option part before '='.
		if strings.HasPrefix(a, "--") {
			base := a
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				base = a[:eq]
			}
			if len(base) > 2 &&
				(strings.HasPrefix("--output", base) || strings.HasPrefix("--compress-program", base)) {
				return writing
			}
		}
		// -o FILE may also be glued to the flag or to a cluster: -oFILE, -noFILE
		if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a[1:], 'o') {
			return writing
		}
	}
	return plain
}

var uniqOptions = optRules{
	short:      "dDuciz",
	shortValue: "fsw",
	long: []string{
		"--count", "--repeated", "--all-repeated", "--all-repeated=", "--unique",
		"--group", "--group=", "--zero-terminated", "--help", "--version",
		"--skip-fields=", "--skip-chars=", "--check-chars=",
	},
}

// uniqArgs allows one operand: a second one is the output file.
func uniqArgs(args []string) decision {
	ops, ok := uniqOptions.split(args)
	if !ok {
		return unknown
	}
	if len(ops) > 1 {
		return writing
	}
	return plain
}

// fileArgs rejects -C / --compile, which writes a compiled magic file.
func fileArgs(args []string) decision {
	for _, a := range args {
		// --comp is --compile here too (writes magic.mgc): match the
		// option part before '=' as an abbreviation of the dangerous
		// name
		if strings.HasPrefix(a, "--") {
			base := a
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				base = a[:eq]
			}
			if len(base) > 2 && strings.HasPrefix("--compile", base) {
				return writing
			}
		}
		if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a[1:], 'C') {
			return writing
		}
	}
	return plain
}

// journalctlWrites are the options that remove, rotate or rewrite the
// journal or create new journal keys. They exist as long options only.
var journalctlWrites = []string{
	"--vacuum-size", "--vacuum-time", "--vacuum-files", "--rotate",
	"--flush", "--sync", "--setup-keys", "--update-catalog",
}

func journalctlArgs(args []string) decision {
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			continue
		}
		base := a
		if eq := strings.IndexByte(a, '='); eq >= 0 {
			base = a[:eq]
		}
		if len(base) <= 2 {
			continue
		}
		for _, w := range journalctlWrites {
			// --rot is --rotate, --vacuum-s= is --vacuum-size= (all
			// proven accepted by real journalctl): the dangerous name
			// starting with the given abbreviation IS the GNU rule
			if strings.HasPrefix(w, base) || strings.HasPrefix(a, w+"=") {
				return mutating
			}
		}
	}
	return plain
}

// iproute2 accepts any unambiguous abbreviation, so both the objects and
// the verbs are matched as prefixes. The objects list leaves out the
// ones that only configure.
var ipOptions = []string{
	"Version", "4", "6", "0", "statistics", "details", "resolve",
	"human-readable", "iec", "json", "pretty", "brief", "oneline", "Numeric",
	"all", "color",
}

// ipOptionsValue take a value: family, netns and rcvbuf.
var ipOptionsValue = []string{"family", "netns", "rcvbuf"}

var ipObjects = []string{
	"address", "addrlabel", "link", "maddress", "monitor", "mroute", "neigh",
	"netconf", "netns", "nstat", "route", "rule", "stats", "tcp_metrics",
	"tcpmetrics", "tunnel", "vrf", "xfrm", "ioam", "l2tp", "fou", "macsec",
	"sr", "ila", "devlink", "rdma", "dcb", "mptcp", "help",
}

var ipVerbs = []string{
	"add", "delete", "del", "change", "chg", "set", "replace", "repl",
	"append", "app", "flush", "save", "restore", "rename", "ren", "move",
	"exec", "attach", "detach", "new", "create", "destroy", "remove",
	"update", "modify", "allocspi", "alloc",
}

// ipArgs allows a read-only object with no configuring verb after it.
// -batch and -force, which run commands read from a file, are not among
// the options.
func ipArgs(args []string) decision {
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' {
			break
		}
		name := a[1:]
		if !abbreviated(name, ipOptions) {
			return unknown
		}
		if abbreviated(name, ipOptionsValue) && i+1 < len(args) {
			i++
		}
	}
	if i >= len(args) { // bare ip prints its usage
		return plain
	}
	if !abbreviated(args[i], ipObjects) {
		return unknown
	}
	for _, w := range args[i+1:] {
		if strings.HasPrefix(w, "-") {
			return unknown
		}
		if abbreviated(w, ipVerbs) {
			return mutating
		}
	}
	return plain
}

// abbreviated reports whether s is a prefix of one of the full names.
func abbreviated(s string, names []string) bool {
	if s == "" {
		return false
	}
	for _, n := range names {
		if strings.HasPrefix(n, s) {
			return true
		}
	}
	return false
}
