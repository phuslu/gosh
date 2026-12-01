# gosh

`gosh` is a compact Bash-style shell written in Go.

It uses [`mvdan.cc/sh/v3`](https://pkg.go.dev/mvdan.cc/sh/v3) for shell
parsing and interpretation, then adds the pieces that make it usable as an
interactive shell: readline editing, history, prompt rendering, tab completion,
`bind`, and Bash-flavored compatibility helpers.

Use it as a small local shell, a script runner, or an embeddable shell runtime
inside a Go program.

## Quick tour

Build the CLI from a checkout:

```sh
git clone https://github.com/phuslu/gosh
cd gosh/cmd/gosh
go build -mod=readonly -o gosh .
./gosh
```

Run a one-shot command:

```sh
./gosh -c 'name=gosh; for n in 1 2 3; do printf "%s:%s\n" "$name" "$n"; done'
```

Run a script file with positional parameters, optionally with `set`-style
options such as `-e`, `-u`, `-x` or `-o pipefail`:

```sh
./gosh -eu ./build.sh release
```

Run a script from standard input:

```sh
printf 'echo one\necho two\n' | ./gosh
```

Start an interactive session:

```sh
./gosh
sh-0.0$ echo "$BASH_VERSION"
0.0.0(1)-gosh
sh-0.0$ shopt -s extglob
sh-0.0$ shopt -q extglob && echo enabled
enabled
```

## Features

- Bash-style syntax through `mvdan.cc/sh/v3`: variables, functions, conditionals,
  loops, pipelines, redirects, command substitution, arithmetic, globbing, and
  shell builtins.
- Interactive line editing with readline.
- Command, path and `$variable` completion.
- Prefix history search for the up/down arrow bindings.
- Bash history expansion (`!!`, `!$`, `!n`, `!string`, `^old^new`, word
  designators and modifiers) in interactive shells, `set +H` to turn it off.
- Bash prompt escapes in `PS0`, `PS1` and `PS2`, including `\D{format}` and
  `PROMPT_DIRTRIM`, and `PROMPT_COMMAND` (a string or an array).
- `bind` with Bash's options, the readline functions for moving, editing,
  searching and history, and `bind -x` key bindings to shell commands.
- Bash-compatible history: `HISTFILE` (default `~/.gosh_history`),
  `HISTSIZE` (default 500), `HISTFILESIZE`, `HISTCONTROL`, `HISTIGNORE`,
  `HISTTIMEFORMAT`, and the `cmdhist`/`lithist`/`histappend` shopt options.
- `shopt -q` and `shopt -p` compatibility, including `builtin shopt -q` and
  `command shopt -q`.
- Bash's `printf` (with `-v`, `%q` and `%(fmt)T`), `umask` and `ulimit`, and
  the `SECONDS`, `EPOCHSECONDS`, `EPOCHREALTIME` and `BASHPID` variables.
- Programmable completion via `complete`, `compgen`, and `compopt` on Bash's
  specification model: action flags, `-G`, `-W`, `-F`, `-C`, `-X`, the `-o`
  options, `-D`/`-E`/`-I`, and `COMP_WORDS`, `COMP_CWORD`, `COMP_LINE`,
  `COMP_POINT`, and `COMPREPLY`.
- A replaceable execution/filesystem `Backend`, so the same shell can run
  against the host, a sandbox, a mock filesystem, or a remote executor.
- `BASH_VERSION` compatibility variable and a `GOSH_INTERACTIVE` marker for
  interactive startup files.
- Programmatic use through `gosh.Run` or a reusable `gosh.Shell` created with
  `gosh.New` and driven with `Eval` and `Interactive`.

## Configuration

Interactive `gosh` loads `GOSH_ENV` when it is set. If `GOSH_ENV` is unset, it
loads `$HOME/.bashrc` for interactive sessions. Non-interactive scripts from
standard input and commands run with `-c` do not load a startup file or render
prompts.

Example `~/.bashrc` or `GOSH_ENV` file:

```sh
if [ -n "${GOSH_INTERACTIVE-}" ]; then
    bind '"\e[1~": beginning-of-line'
    bind '"\e[4~": end-of-line'
    bind '"\e[5~": previous-history'
    bind '"\e[6~": next-history'
    bind '"\e[F": end-of-line'
    bind '"\e[H": beginning-of-line'
    bind '"\e[B": history-search-forward'
    bind '"\e[A": history-search-backward'
fi

export LC_ALL=en_US.UTF-8
export TERM=xterm-256color
export SHELL=/bin/bash
export PATH="$HOME/.local/bin:$PATH"

export HISTFILE="$HOME/.gosh_history"
export HISTSIZE=500
export HISTFILESIZE=500
export HISTCONTROL=ignoreboth

export PS1='\[\e]0;\h:\w\a\]\n\[\e[1;32m\]\u@\H\[\e[0;33m\] \w \[\e[0m[\D{%T}]\n\[\e[1;$((31+3*!$?))m\]\$\[\e[0m\] '

alias ls='ls -p --color'
alias ll='ls -lF --color'
alias grep='grep --color'
```

## Embed in Go

`gosh.Run` accepts explicit input, output, environment, arguments, and working
directory, so it can be used without a process-level shell.

```go
package main

import (
	"bytes"
	"context"
	"fmt"

	"github.com/phuslu/gosh"
)

func main() {
	var stdout, stderr bytes.Buffer

	err := gosh.Run(gosh.Config{
		Args:   []string{"gosh", "-c", `printf "hello %s\n" "$1"`, "gosh", "world"},
		Stdout: &stdout,
		Stderr: &stderr,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=/tmp",
			"HISTFILE=/dev/null",
		},
	})
	if err != nil {
		fmt.Println(stderr.String())
		panic(err)
	}
	fmt.Print(stdout.String())
}
```

For an embedder that wants to keep shell state across evaluations, use `New`:

```go
shell, err := gosh.New(gosh.Config{
	Stdout: &stdout,
	Stderr: &stderr,
	Env: []string{"PATH=/usr/bin:/bin", "HOME=/tmp"},
})
if err != nil {
	panic(err)
}
if err := shell.Eval(context.Background(), `greeting=hello`); err != nil {
	panic(err)
}
if err := shell.Eval(context.Background(), `printf '%s\n' "$greeting"`); err != nil {
	panic(err)
}
```

`Config.Backend` implements the interpreter's process and filesystem hooks,
making gosh suitable as a controlled shell runtime:

```go
err := gosh.Run(gosh.Config{
	Stdout: &stdout,
	Stderr: &stderr,
	Backend: sandboxBackend, // Exec/Open/Stat/ReadDir/Access
})
```

## Compatibility notes

`gosh` is Bash-flavored, not a byte-for-byte Bash replacement. Shell syntax and
many builtins come from `mvdan.cc/sh/v3`, while external commands are executed
from the host `PATH`.

Some Bash features that depend on a full POSIX job-control shell, a PTY-managed
process tree, or Bash internals may behave differently. Treat `gosh` as a small,
embeddable shell with strong Bash compatibility for common scripts and
interactive workflows, not as a login-shell replacement.

Full terminal job control (`fg`, `bg`, suspended jobs, and terminal
process-group management) is intentionally outside the current roadmap and
remains a known limitation. Minimal background job builtins (`jobs`, `kill`,
`disown`, `wait`) are provided by `mvdan.cc/sh/v3`, but because `gosh`
installs custom call and exec handlers, `$!` and `jobs -p` report synthetic
job IDs (`g1`, `g2`, ...) rather than host OS PIDs; they work with `wait`
and `kill` inside `gosh`, while external tools such as `ps -p $!` or PID
files expecting a numeric OS PID will not recognize them.

Interactive history follows Bash semantics for `cmdhist` and `lithist`:
multi-line commands are stored as one entry by default, with newlines
rewritten to the delimiters that keep the recalled command valid. `HISTSIZE`
defaults to 500, `HISTFILESIZE` truncates the history file by entry count
after loading and after the exit-time write, and `histappend` switches between
rewriting and appending the file. When `HISTFILE` is unset, gosh uses its own
`$HOME/.gosh_history` (disabled when `HOME` is missing) rather than Bash's
`~/.bash_history`; set `HISTFILE` explicitly to share a file with Bash.
Unlike Bash, gosh does not default `HISTFILESIZE` to `HISTSIZE`, so an unset
`HISTFILESIZE` leaves the file untruncated, and multiline entries use the
`# gosh-history-v1 <base64>` encoding introduced by earlier versions.

As of `mvdan.cc/sh/v3` v3.15.0, `$-` only reports the interpreter's POSIX
option flags, so Bash flags like `i`, `m`, `h`, `B`, `H`, and `s` are not
present. Use `GOSH_INTERACTIVE` to detect interactive sessions in startup
files.

## Development

Run the library tests from the repository root:

```sh
go test ./...
```

Build the CLI from its module:

```sh
cd cmd/gosh
go build -mod=readonly -o gosh .
```
