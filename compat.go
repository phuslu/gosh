package gosh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// callDeps carries the shell-owned state that compatibility interceptors
// need. Keeping it behind one value makes the middleware chain independent
// of gosh.Run's wiring and easy to extend for future backends.
type callDeps struct {
	runner     func() *interp.Runner
	history    *history
	bindings   *keyBindingManager
	completion *completionRegistry
	opts       *shellOptions
	aliases    *aliasTable
	exitTrap   *exitTrap
	// hasBackend reports that a Backend runs commands, so host fallbacks
	// such as the wget builtin must stay out of the way.
	hasBackend bool
	// start is when the shell started, for printf's %(fmt)T with -2.
	start time.Time
	// errorPrefix is what Bash puts before an error at pos: its name and,
	// unless it is interactive, the script and line.
	errorPrefix func(pos syntax.Pos) string
}

// Sentinel command names. The call middleware rewrites an intercepted builtin
// into one of these, and the exec middleware below runs the matching gosh
// implementation. Going through the exec handler (rather than doing the work
// inside the call handler) is what lets a gosh builtin report an arbitrary
// interp.ExitStatus instead of only success or failure. The "__gosh_" prefix
// keeps the names out of reach of real commands; they never appear in the
// completion command index either, which is built from defaultCommandNames,
// the runner's functions and $PATH.
const (
	shoptCommand    = "__gosh_shopt"
	historyCommand  = "__gosh_history"
	fcCommand       = "__gosh_fc"
	bindCommand     = "__gosh_bind"
	completeCommand = "__gosh_complete"
	compgenCommand  = "__gosh_compgen"
	compoptCommand  = "__gosh_compopt"
	umaskCommand    = "__gosh_umask"
	ulimitCommand   = "__gosh_ulimit"
	printfCommand   = "__gosh_printf"
	killCommand     = "__gosh_kill"
)

// compatBuiltin is one Bash builtin that gosh rewrites before the
// mvdan.cc/sh interpreter sees it. rewrite receives the call with any
// "builtin"/"command" prefix already stripped and returns handled=false to
// let the call through unchanged.
type compatBuiltin struct {
	// shadowable reports whether a user-defined function of the same name
	// wins over the rewrite. Only bare calls consult it, since Bash's
	// "builtin foo" forces the builtin and "command foo" bypasses functions.
	shadowable bool
	rewrite    func(d callDeps, ctx context.Context, argv []string) ([]string, bool)
}

// compatBuiltins is the single interception table. Every entry is reached
// through the same prefix normalization, so "shopt", "builtin shopt" and
// "command -p shopt" all share one implementation.
var compatBuiltins = map[string]compatBuiltin{
	"printf":   {shadowable: true, rewrite: callDeps.rewritePrintf},
	"shopt":    {shadowable: true, rewrite: callDeps.rewriteShopt},
	"complete": {shadowable: true, rewrite: callDeps.rewriteComplete},
	"compgen":  {shadowable: true, rewrite: callDeps.rewriteCompgen},
	"compopt":  {shadowable: true, rewrite: callDeps.rewriteCompopt},
	"alias":    {shadowable: true, rewrite: callDeps.rewriteAlias},
	"unalias":  {shadowable: true, rewrite: callDeps.rewriteUnalias},
	"trap":     {shadowable: true, rewrite: callDeps.rewriteTrap},
	"umask":    {shadowable: true, rewrite: callDeps.rewriteUmask},
	"ulimit":   {shadowable: true, rewrite: sentinelRewrite(ulimitCommand)},
	"kill":     {shadowable: true, rewrite: callDeps.rewriteKill},
	"set":      {rewrite: callDeps.rewriteSet},
	"history":  {rewrite: callDeps.rewriteHistory},
	"fc":       {rewrite: callDeps.rewriteFc},
	"bind":     {rewrite: callDeps.rewriteBind},
}

// compatCommands rewrites external commands, which have no "builtin"/
// "command" prefix handling because they are not builtins in the first place.
var compatCommands = map[string]func(d callDeps, ctx context.Context, argv []string) ([]string, bool){
	"wget":   callDeps.rewriteWget,
	"newgrp": callDeps.rewriteExternalPath,
}

// callHandler builds the compatibility middleware which sits in front of the
// mvdan.cc/sh interpreter. New Bash compatibility concerns become additional
// table entries instead of new branches in one giant switch.
func callHandler(deps callDeps) interp.CallHandlerFunc {
	return func(ctx context.Context, args []string) ([]string, error) {
		if len(args) == 0 {
			return args, nil
		}
		prefix, argv := deps.splitCommandPrefix(args)
		if len(prefix) == 0 {
			if rewrite, ok := compatCommands[argv[0]]; ok {
				if next, handled := rewrite(deps, ctx, argv); handled {
					return next, nil
				}
				return args, nil
			}
		}
		builtin, ok := compatBuiltins[argv[0]]
		if !ok {
			return args, nil
		}
		if len(prefix) == 0 && builtin.shadowable && deps.functionDefined(argv[0]) {
			return args, nil
		}
		next, handled := builtin.rewrite(deps, ctx, argv)
		if !handled {
			return args, nil
		}
		// Put the prefix back only when the rewrite still names the same
		// builtin; ":" and the sentinels replace the whole call instead.
		if len(prefix) > 0 && next[0] == argv[0] {
			next = append(slices.Clone(prefix), next...)
		}
		return next, nil
	}
}

// splitCommandPrefix peels off the leading "builtin" and "command" words so
// the interception table only has to know each builtin's own name.
func (d callDeps) splitCommandPrefix(args []string) (prefix, argv []string) {
	i := 0
	for i < len(args)-1 {
		n := d.commandPrefixLen(args[i:])
		if n == 0 {
			break
		}
		i += n
	}
	return args[:i], args[i:]
}

// commandPrefixLen reports how many leading words of args, which holds at
// least two elements, form a strippable prefix.
func (d callDeps) commandPrefixLen(args []string) int {
	switch args[0] {
	case "builtin":
		if d.functionDefined("builtin") {
			return 0
		}
		return 1
	case "command":
		if d.functionDefined("command") {
			return 0
		}
		// "command -p" only swaps in a default $PATH for the lookup, so the
		// call still runs. "command -v" and "-V" describe the command rather
		// than running it, so they stay with the interpreter's own builtin,
		// as does any other flag we do not model.
		if args[1] == "-p" {
			if len(args) < 3 {
				return 0
			}
			return 2
		}
		if strings.HasPrefix(args[1], "-") {
			return 0
		}
		return 1
	}
	return 0
}

func (d callDeps) functionDefined(name string) bool {
	r := d.runner()
	return r != nil && r.Funcs[name] != nil
}

// rewritePrintf replaces the interpreter's printf with shellPrintf. Plain
// printf runs as a sentinel; "printf -v name" formats here and assigns
// through eval, so that like Bash it sets a local variable of that name if
// there is one, or an array element.
func (d callDeps) rewritePrintf(ctx context.Context, argv []string) ([]string, bool) {
	hc := interp.HandlerCtx(ctx)
	args := argv[1:]
	name := ""
	for len(args) > 0 {
		switch {
		case args[0] == "--":
			args = args[1:]
		case args[0] == "-v" && len(args) > 1:
			name, args = args[1], args[2:]
			continue
		case strings.HasPrefix(args[0], "-v") && len(args[0]) > 2:
			name, args = args[0][2:], args[1:]
			continue
		case len(args[0]) > 1 && args[0][0] == '-':
			fmt.Fprintf(hc.Stderr, "printf: %s: invalid option\n%s\n", args[0], printfUsage)
			return []string{"__gosh_printf_usage"}, true
		}
		break
	}
	if len(args) == 0 {
		fmt.Fprintln(hc.Stderr, printfUsage)
		return []string{"__gosh_printf_usage"}, true
	}
	if name == "" {
		return sentinelArgs(printfCommand, args), true
	}
	if !printfVarName.MatchString(name) {
		fmt.Fprintf(hc.Stderr, "printf: `%s': not a valid identifier\n", name)
		return []string{"false"}, true
	}
	out, failed := runShellPrintf(hc.Stderr, args, d.start)
	quoted, err := syntax.Quote(out, syntax.LangBash)
	if err != nil {
		// Only a NUL byte cannot be quoted, and Bash drops it too.
		quoted, _ = syntax.Quote(strings.ReplaceAll(out, "\x00", ""), syntax.LangBash)
	}
	script := name + "=" + quoted
	if failed {
		script += "\nfalse"
	}
	return []string{"eval", script}, true
}

const printfUsage = "printf: usage: printf [-v var] format [arguments]"

// printfVarName matches the names "printf -v" assigns: a variable name with
// an optional array subscript.
var printfVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\[[^]]*\])?$`)

// runShellPrintf formats with shellPrintf, reports its errors to stderr and
// returns the output and whether printf failed.
func runShellPrintf(stderr io.Writer, args []string, start time.Time) (string, bool) {
	out, errs, fatal := shellPrintf(args[0], args[1:], start)
	for _, msg := range errs {
		fmt.Fprintf(stderr, "printf: %s\n", msg)
	}
	if fatal != nil {
		fmt.Fprintf(stderr, "printf: %v\n", fatal)
	}
	return out, len(errs) > 0 || fatal != nil
}

func (d callDeps) rewriteSet(ctx context.Context, argv []string) ([]string, bool) {
	if d.opts != nil {
		d.opts.recordSet(argv[1:])
	}
	return handleSetVerboseOption(argv)
}

func (d callDeps) rewriteShopt(ctx context.Context, argv []string) ([]string, bool) {
	return sentinelArgs(shoptCommand, argv[1:]), true
}

func (d callDeps) rewriteHistory(ctx context.Context, argv []string) ([]string, bool) {
	if d.history == nil {
		return nil, false
	}
	return sentinelArgs(historyCommand, argv[1:]), true
}

func (d callDeps) rewriteFc(ctx context.Context, argv []string) ([]string, bool) {
	if d.history == nil {
		return nil, false
	}
	return sentinelArgs(fcCommand, argv[1:]), true
}

func (d callDeps) rewriteBind(ctx context.Context, argv []string) ([]string, bool) {
	if d.bindings == nil {
		return nil, false
	}
	return sentinelArgs(bindCommand, argv[1:]), true
}

func (d callDeps) rewriteComplete(ctx context.Context, argv []string) ([]string, bool) {
	if d.completion == nil {
		return nil, false
	}
	return sentinelArgs(completeCommand, argv[1:]), true
}

// rewriteCompgen runs compgen as a sentinel, except "compgen -V name",
// which generates the matches here and assigns them to the array name
// through eval, as "printf -v" does.
func (d callDeps) rewriteCompgen(ctx context.Context, argv []string) ([]string, bool) {
	if d.completion == nil {
		return nil, false
	}
	parsed, err := parseCompleteArgs("compgen", argv[1:])
	if err != nil || parsed.varName == "" {
		return sentinelArgs(compgenCommand, argv[1:]), true
	}
	hc := interp.HandlerCtx(ctx)
	if !printfVarName.MatchString(parsed.varName) || strings.Contains(parsed.varName, "[") {
		fmt.Fprintf(hc.Stderr, "compgen: `%s': not a valid identifier\n", parsed.varName)
		return []string{"false"}, true
	}
	var matches []string
	if parsed.specGiven {
		matches = compgenMatches(d, ctx, parsed)
	}
	quoted := make([]string, len(matches))
	for i, match := range matches {
		quoted[i] = shellSingleQuote(match)
	}
	script := parsed.varName + "=(" + strings.Join(quoted, " ") + ")"
	if parsed.specGiven && len(matches) == 0 {
		script += "\nfalse"
	}
	return []string{"eval", script}, true
}

func (d callDeps) rewriteCompopt(ctx context.Context, argv []string) ([]string, bool) {
	if d.completion == nil {
		return nil, false
	}
	return sentinelArgs(compoptCommand, argv[1:]), true
}

// rewriteWget stays a call-handler side effect rather than a sentinel: the
// gosh implementation only exists as a fallback for hosts without a real
// wget, so the LookPath probe that decides whether to intercept at all has to
// run here anyway, and there is no external builtin whose exit statuses we
// need to reproduce. A Backend decides on its own what "wget" runs.
func (d callDeps) rewriteWget(ctx context.Context, argv []string) ([]string, bool) {
	if d.hasBackend {
		return nil, false
	}
	hc := interp.HandlerCtx(ctx)
	if _, err := interp.LookPathDir(hc.Dir, hc.Env, argv[0]); err == nil {
		return nil, false
	}
	file, err := builtinWget(ctx, argv[1:], hc.Dir, hc.Stdout)
	if err != nil {
		fmt.Fprintln(hc.Stderr, err)
		return []string{"false"}, true
	}
	fmt.Fprintf(hc.Stdout, "Saved %s\n", file)
	return []string{":"}, true
}

// rewriteUmask delegates to upstream interp's per-runner umask when a virtual
// Backend is configured, and otherwise runs gosh's host-process umask builtin.
func (d callDeps) rewriteUmask(ctx context.Context, argv []string) ([]string, bool) {
	if d.hasBackend {
		return nil, false
	}
	return sentinelArgs(umaskCommand, argv[1:]), true
}

// rewriteKill delegates to upstream interp's kill builtin when a virtual
// Backend is configured, and otherwise runs killCommand so jobspecs (%...),
// synthetic background job IDs (gN), and external numeric PIDs all work —
// including when mixed in one invocation or invoked via "command"/"builtin".
func (d callDeps) rewriteKill(ctx context.Context, argv []string) ([]string, bool) {
	if d.hasBackend {
		return nil, false
	}
	return sentinelArgs(killCommand, argv[1:]), true
}

// runKill dispatches kill targets in argument order: jobspecs (%...) and
// interp's synthetic background job IDs (g<digits>) go to upstream interp's
// kill builtin, while external OS PIDs go to the host kill binary.
func runKill(ctx context.Context, next interp.ExecHandlerFunc, args []string) error {
	hc := interp.HandlerCtx(ctx)
	jobSigArgs, extSigArgs, targets, delegate := parseKillArgs(args)
	if delegate {
		return hc.Builtin(ctx, append([]string{"kill"}, args...))
	}

	var extPath string
	var lookedUpExt bool
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		if firstErr == nil || (IsExitStatus(firstErr) && !IsExitStatus(err)) {
			firstErr = err
		}
	}

	for i := 0; i < len(targets); {
		isJob := isKillJobTarget(targets[i])
		j := i + 1
		for j < len(targets) && isKillJobTarget(targets[j]) == isJob {
			j++
		}
		batch := targets[i:j]
		i = j

		if isJob {
			cmd := make([]string, 0, 1+len(jobSigArgs)+len(batch))
			cmd = append(cmd, "kill")
			cmd = append(cmd, jobSigArgs...)
			cmd = append(cmd, batch...)
			recordErr(hc.Builtin(ctx, cmd))
			continue
		}

		if !lookedUpExt {
			lookedUpExt = true
			if p, err := interp.LookPathDir(hc.Dir, hc.Env, "kill"); err == nil {
				extPath = p
			}
		}
		if extPath == "" {
			cmd := make([]string, 0, 1+len(jobSigArgs)+len(batch))
			cmd = append(cmd, "kill")
			cmd = append(cmd, jobSigArgs...)
			cmd = append(cmd, batch...)
			recordErr(hc.Builtin(ctx, cmd))
			continue
		}
		cmd := make([]string, 0, 1+len(extSigArgs)+len(batch))
		cmd = append(cmd, extPath)
		cmd = append(cmd, extSigArgs...)
		cmd = append(cmd, batch...)
		recordErr(next(ctx, cmd))
	}
	return firstErr
}

// parseKillArgs splits kill's leading signal option (and optional "--") from
// its target operands. It sets delegate=true for -l/-L or malformed/empty calls
// that should be handed verbatim to upstream interp's kill builtin.
func parseKillArgs(args []string) (jobSigArgs, extSigArgs, targets []string, delegate bool) {
	if len(args) == 0 {
		return nil, nil, nil, true
	}
	i := 0
	if len(args[0]) > 1 && args[0][0] == '-' {
		opt := args[0][1:]
		i = 1
		switch opt {
		case "-":
			extSigArgs = []string{"--"}
		case "l", "L":
			return nil, nil, nil, true
		case "s", "n":
			if len(args) < 2 {
				return nil, nil, nil, true
			}
			jobSigArgs = []string{args[0], args[1]}
			// Host kill(1) accepts -s <sig> (including numeric signals) but
			// not Bash's -n flag.
			extSigArgs = []string{"-s", args[1]}
			i = 2
			if i < len(args) && args[i] == "--" {
				extSigArgs = append(extSigArgs, "--")
				i++
			}
		default:
			jobSigArgs = []string{args[0]}
			extSigArgs = []string{args[0]}
			if i < len(args) && args[i] == "--" {
				extSigArgs = append(extSigArgs, "--")
				i++
			}
		}
	}
	targets = args[i:]
	if len(targets) == 0 {
		return nil, nil, nil, true
	}
	return jobSigArgs, extSigArgs, targets, false
}

func isKillJobTarget(s string) bool {
	return strings.HasPrefix(s, "%") || isSyntheticJobID(s)
}

func isSyntheticJobID(s string) bool {
	if len(s) < 2 || s[0] != 'g' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (d callDeps) rewriteExternalPath(ctx context.Context, argv []string) ([]string, bool) {
	if d.functionDefined(argv[0]) {
		return nil, false
	}
	hc := interp.HandlerCtx(ctx)
	path, err := interp.LookPathDir(hc.Dir, hc.Env, argv[0])
	if err != nil {
		return nil, false
	}
	next := slices.Clone(argv)
	next[0] = path
	return next, true
}

// sentinelRewrite rewrites a builtin into the sentinel name unconditionally.
func sentinelRewrite(name string) func(d callDeps, ctx context.Context, argv []string) ([]string, bool) {
	return func(d callDeps, ctx context.Context, argv []string) ([]string, bool) {
		return sentinelArgs(name, argv[1:]), true
	}
}

func sentinelArgs(name string, args []string) []string {
	next := make([]string, 1, len(args)+1)
	next[0] = name
	return append(next, args...)
}

// sentinelBuiltins runs the gosh builtins that the call middleware rewrote
// into sentinel commands. Returning an error is how a builtin reports a
// non-zero exit status; interp.ExitStatus values pass through unchanged.
var sentinelBuiltins = map[string]func(ctx context.Context, d callDeps, args []string) error{
	ulimitCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinUlimit(args, interp.HandlerCtx(ctx).Stdout))
	},
	umaskCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinUmask(args, interp.HandlerCtx(ctx).Stdout))
	},
	printfCommand: func(ctx context.Context, d callDeps, args []string) error {
		hc := interp.HandlerCtx(ctx)
		out, failed := runShellPrintf(hc.Stderr, args, d.start)
		if _, err := io.WriteString(hc.Stdout, out); err != nil || failed {
			return interp.ExitStatus(1)
		}
		return nil
	},
	"__gosh_printf_usage": func(ctx context.Context, d callDeps, args []string) error {
		return interp.ExitStatus(2)
	},
	shoptCommand: func(ctx context.Context, d callDeps, args []string) error {
		var r *interp.Runner
		if d.runner != nil {
			r = d.runner()
		}
		return runShopt(ctx, r, d.opts, args)
	},
	historyCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinHistory(d.history, args, interp.HandlerCtx(ctx).Stdout))
	},
	fcCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinFc(d.history, args, interp.HandlerCtx(ctx).Stdout))
	},
	bindCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, d.bindings.handleBind(args, interp.HandlerCtx(ctx).Stdout))
	},
	completeCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinComplete(d, args, interp.HandlerCtx(ctx).Stdout, interp.HandlerCtx(ctx).Stderr))
	},
	compgenCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinCompgen(d, ctx, args, interp.HandlerCtx(ctx).Stdout))
	},
	compoptCommand: func(ctx context.Context, d callDeps, args []string) error {
		return builtinStatus(ctx, builtinCompopt(d, args, interp.HandlerCtx(ctx).Stdout))
	},
}

// builtinStatus turns a builtin's Go error into the exit status Bash would
// report: 2 for a builtinUsageError, the status of an interp.ExitStatus,
// which is not reported, and 1 otherwise.
func builtinStatus(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var status interp.ExitStatus
	if errors.As(err, &status) {
		// A status of its own, with nothing to report.
		return status
	}
	fmt.Fprintln(interp.HandlerCtx(ctx).Stderr, err)
	var usage builtinUsageError
	if errors.As(err, &usage) {
		return interp.ExitStatus(2)
	}
	return interp.ExitStatus(1)
}

// builtinUsageError is a builtin's error for invalid options or arguments,
// which like Bash exits with status 2.
type builtinUsageError string

func (e builtinUsageError) Error() string { return string(e) }

func builtinUsagef(format string, args ...any) error {
	return builtinUsageError(fmt.Sprintf(format, args...))
}

func backendExec(backend Backend) interp.ExecHandlerFunc {
	if backend == nil {
		return nil
	}
	return backend.Exec
}

// execHandler dispatches the sentinel commands produced by callHandler and
// otherwise defers to the configured backend or the interpreter default.
func execHandler(deps callDeps, execBackend interp.ExecHandlerFunc) func(interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
		return func(ctx context.Context, args []string) error {
			if len(args) > 0 {
				if args[0] == killCommand {
					return runKill(ctx, next, args[1:])
				}
				if run, ok := sentinelBuiltins[args[0]]; ok {
					return run(ctx, deps, args[1:])
				}
			}
			if execBackend != nil {
				return execBackend(ctx, args)
			}
			if len(args) > 0 {
				if err := checkCommand(ctx, deps, args[0]); err != nil {
					return err
				}
			}
			return next(ctx, args)
		}
	}
}

// checkCommand reports, like Bash, a command that cannot run: one not found
// in $PATH, a path that does not exist, a directory or a file without
// execute permission, with Bash's status of 127 or 126.
func checkCommand(ctx context.Context, deps callDeps, name string) error {
	hc := interp.HandlerCtx(ctx)
	fail := func(status int, msg string) error {
		prefix := "gosh: "
		if deps.errorPrefix != nil {
			prefix = deps.errorPrefix(hc.Pos)
		}
		fmt.Fprintf(hc.Stderr, "%s%s: %s\n", prefix, name, msg)
		return interp.ExitStatus(status)
	}
	if !strings.ContainsRune(name, '/') && !(runtime.GOOS == "windows" && strings.ContainsRune(name, '\\')) {
		if _, err := interp.LookPathDir(hc.Dir, hc.Env, name); err != nil {
			return fail(127, "command not found")
		}
		return nil
	}
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(hc.Dir, path)
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return fail(127, strerror(errors.Unwrap(err)))
	case info.IsDir():
		return fail(126, "Is a directory")
	case runtime.GOOS != "windows" && info.Mode()&0o111 == 0:
		return fail(126, "Permission denied")
	}
	return nil
}

// strerror describes err like C's strerror, which starts with a capital.
func strerror(err error) string {
	msg := err.Error()
	var errno syscall.Errno
	if errors.As(err, &errno) && msg != "" {
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	return msg
}
