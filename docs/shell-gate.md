# The `@X` shell gate

*What runs on its own, what asks first, and how the gate decides.*

`@X "command"` is wingtip's only built-in tool besides the desktop verbs. It runs a command line through `sh -c` on the local machine, behind a gate that sorts every line into one of two verdicts:

- **Auto** — the line can only read. It runs without asking.
- **Ask** — everything else. The user confirms in the chat window (or the terminal); no answer within two minutes is a denial. Nothing is ever run with `sudo`, and no command is ever allowed to escalate.

The gate decides from what the line *would run*, not from what its text contains. Before 1.0 it searched for `|`, `>`, `;` and `$(` as substrings and looked at the first word of each piece. That let through `echo $(rm -rf ~)`, `env sh`, `find . -delete`, `sort -o FILE` and `ip link set eth0 down`, and it refused harmless lines such as `grep "a|b" file`.

## How a line is read

`internal/shell/lex.go` splits the line the way `sh` would: quoting rules (`'…'`, `"…"`, `\`), word boundaries, and the operators `|`, `||`, `&&`, `;`, a newline, `&`, redirections, and `(`/`)`. Each word records which expansions the shell would still apply to it when it runs.

A line is **Auto** only when every command in it is read-only *and* none of these apply to the whole line:

| Construct | Verdict | Why |
| --- | --- | --- |
| `>` `>>` `&>` `<>` `>\|` to any file | Ask, *writes files* | creates, truncates or overwrites a file |
| the same to `/dev/null`, and `2>&1`-style descriptor copies | allowed | discards output only |
| `<` and `<<` | Ask | the gate does not follow input redirections and here-documents |
| `\|`, `\|\|`, `&&`, `;`, newline | allowed | every command of the line must be Auto on its own |
| `&` at the end of a command | Ask | a background job escapes the timeout |
| `(` … `)` and `<(` … `)`, `>(` … `)` | Ask | a subshell or a process substitution runs commands the gate has not judged |
| an unquoted `$` or backtick in any word | Ask | the value of a parameter, command or arithmetic expansion is only known when it runs |
| an unquoted `{` or `}` | Ask | brace expansion can build a path the gate never sees |

A word may use quoting freely (`grep 'main$' file`, `echo "a > b"`): quoted characters are literals. A `~` at the start of a word is expanded to the home directory, and a `*`, `?` or `[` outside quotes is a glob whose matches the gate checks itself (see below). A line with an unterminated quote or a redirection without a target is a syntax error and nothing runs.

## Which binaries are read-only

Commands must be called by **bare name** (`ls`, not `/bin/ls` or `./ls`), so the binary is the one the shell finds on `PATH`.

Three lists decide the command word (`internal/shell/shell.go`); a test keeps them disjoint:

- **Read-only binaries** — tools that cannot change anything whatever arguments they get: `ls cat pwd df free uname ps head tail grep which echo id whoami wc stat du who nproc uptime pgrep lscpu lsblk w true false seq cut tr nl basename dirname readlink realpath md5sum sha256sum sha1sum cmp diff column xdpyinfo notify-send sleep test`.
- **Destructive or mutating commands** — `rm mv cp dd chmod chown mkdir touch tee sed kill pkill git curl wget ssh make apt pip npm …` and the like. Always Ask, tagged *destructive*; `curl wget ssh scp rsync` are also tagged *network*.
- **Privileged commands** — `sudo su doas pkexec sudoedit`. Always Ask, tagged *privileged*; the confirmation warns about escalation.

`systemctl` used to be on both the read-only and the destructive list, which made every `systemctl` call ask. It is now read-only with an argument policy.

## Argument policies

Some otherwise read-only tools have a form that writes a file, changes system state or runs another command. For these, `internal/shell/policy.go` lists the forms that are allowed; a form the policy does not recognize makes the command Ask.

| Binary | Runs without asking | Asks, tagged |
| --- | --- | --- |
| `systemctl` | `status show help cat is-active is-enabled is-failed is-system-running list-units list-sockets list-timers list-jobs list-unit-files list-dependencies list-machines list-paths get-default show-environment`, with the display options (`--user`, `--no-pager`, `--lines=20`, `--property=ActiveState` …) | any other subcommand (`restart`, `stop`, `enable`, `daemon-reload` …): *destructive*. `--host=`, which runs the command over `ssh`, and options that take a separate value word: *unknown* |
| `loginctl` | `list-sessions session-status show-session list-users user-status show-user list-seats seat-status show-seat list-inhibitors` | `terminate-session`, `lock-session`, `enable-linger` …: *destructive* |
| `journalctl` | every query form | `--vacuum-size=`, `--vacuum-time=`, `--vacuum-files=`, `--rotate`, `--flush`, `--sync`, `--setup-keys`, `--update-catalog`: *destructive* |
| `ip` | a read-only object with no configuring verb after it: `ip addr`, `ip -br link`, `ip route get 8.8.8.8`, `ip link show dev eth0` | a verb such as `add`, `del`, `set`, `flush`, `exec`, `replace`, `rename`: *destructive*; `-batch` / `-force`, which run commands read from a file, and unknown objects: *unknown* |
| `find` | every search form, including `-printf` | `-delete`, `-exec`, `-execdir`, `-ok`, `-okdir`: *destructive*; `-fprint`, `-fprintf`, `-fls`: *writes files* |
| `sort` | every sorting form | `-o FILE`, `--output=FILE` and `--compress-program=PROG`, which runs `PROG` on the input: *writes files* |
| `uniq` | one operand (the input) | a second operand, which is the output file: *writes files* |
| `env` | printing the environment, with assignments and `-0` | any other operand (a command `env` would run) and `-S`, which splits one: *unknown* |
| `date` | the display forms and one `+FORMAT` operand | `-s` / `--set`: *destructive*; a date operand: *unknown* |
| `hostname` | `hostname` and its query flags | an operand (the new name): *destructive* |
| `xrandr` | `xrandr`, `--query`, `--current`, `--prop`, `--verbose` | anything that configures an output: *unknown* |
| `file` | every inspection form | `-C` / `--compile`, which writes a magic file: *writes files* |

`iproute2` accepts any unambiguous abbreviation (`ip -br a`, `ip r`), so the `ip` objects and verbs are matched as prefixes.

## Credential paths

Reading a file is a read, so `cat`, `head`, `grep` and the others run without asking wherever they point — with one exception. No command runs on its own while one of its arguments names a credential store (`internal/shell/paths.go`):

- under the home directory: `.ssh`, `.gnupg`, `.local/share/gnupg`, `.aws`, `.azure`, `.config/gh`, `.config/gcloud`, `.kube`, `.docker`, `.password-store`, `.local/share/keyrings`;
- the files `~/.netrc`, `~/.git-credentials`, `~/.npmrc`, `~/.pypirc`;
- wingtip's own `wingtip.toml`, which holds the `api_key`;
- the `environ` file of a process under `/proc`.

Such a command is Ask, tagged *reads credentials*, so the confirmation says what the command is about to do. The check follows `..` and symlinks (an alias of `~/.ssh` counts), expands `~`, evaluates globs against the real directories (`cat ~/.s*/id_rsa` is caught), and resolves relative paths against both the home directory and the working directory. It does not follow a recursive search started from a parent directory: `grep -r secret ~` names `~`, not `~/.ssh`.

Everything else in wingtip's own directories is a plain read. The model pages in a skill with `cat ~/.config/wingtip/skills/<name>.md`, a note with `cat ~/.config/wingtip/notes/<name>.md` and a past task with `cat ~/.local/share/wingtip/memory/<name>.md`, none of which asks.

## Running the command

The runner gives the command a minimal environment — `PATH`, `HOME`, `TERM=dumb` and `LANG=C.UTF-8`; nothing else from wingtip's environment reaches it — and an empty standard input. Standard output and error are captured together, truncated to 8 KB.

Each command may run for 20 seconds (the agent's context can end it sooner). `sh` starts in a process group of its own, and when the time is up the whole group is killed. Killing `sh` alone left the children of a pipeline (`sleep 20 | cat`) running with the output pipe still open, and the agent waited for them instead of moving on.

## Limits

The gate protects against a model that is asked — by a web page, a document or a screenshot — to run something destructive or to hand out a credential. It is not a sandbox: a command the user approves runs with the user's full rights, and a read-only command can read any file the user can read, except the credential stores above.
