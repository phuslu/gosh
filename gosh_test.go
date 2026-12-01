package gosh

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/phuslu/gosh/internal/readline"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

func testEnv(t *testing.T) []string {
	t.Helper()
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"HISTFILE=" + os.DevNull,
	}
}

func TestRunCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:    []string{"gosh", "-c", `printf '%s:%s' "$0" "$1"`, "argv0", "param1"},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run -c failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "argv0:param1"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunNonInteractiveStdin(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:    []string{"gosh"},
		Stdin:   strings.NewReader("read value; printf '<%s>' \"$value\"\nfrom-stdin\n"),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run stdin failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "<from-stdin>"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunCommandDoesNotRenderPrompt(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:   []string{"gosh", "-c", `echo ok`},
		Stdout: &stdout,
		Stderr: &stderr,
		Env: append(testEnv(t),
			`PS1=$(__gosh_missing_prompt_helper)`,
		),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run -c failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "ok\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestRunNonInteractiveDoesNotSourceInitOrRenderPrompt(t *testing.T) {
	dir := t.TempDir()
	initFile := filepath.Join(dir, "goshrc")
	if err := os.WriteFile(initFile, []byte("echo init-ran\nPS1='$(__gosh_missing_prompt_helper)'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:   []string{"gosh"},
		Stdin:  strings.NewReader("echo stdin\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Env: append(testEnv(t),
			"GOSH_ENV="+initFile,
			`PS1=$(__gosh_missing_prompt_helper)`,
		),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run stdin failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "stdin\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestRunNonInteractiveQuotedNewline(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:   []string{"gosh"},
		Stdin:  strings.NewReader("printf \"hello \n\"\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run quoted newline failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "hello \n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestRunNonInteractiveManyStatements(t *testing.T) {
	var script, want strings.Builder
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&script, "echo line-%d\n", i)
		fmt.Fprintf(&want, "line-%d\n", i)
	}

	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:   []string{"gosh"},
		Stdin:  strings.NewReader(script.String()),
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run stdin failed: %v\nstderr: %s", err, stderr.String())
	}
	if got := stdout.String(); got != want.String() {
		t.Fatalf("stdout mismatch: got %d bytes, want %d bytes", len(got), len(want.String()))
	}
	if stderr.String() != "" {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestExitCode(t *testing.T) {
	if got := ExitCode(nil); got != 0 {
		t.Fatalf("ExitCode(nil) = %d, want 0", got)
	}
	status := interp.ExitStatus(42)
	if !IsExitStatus(status) {
		t.Fatalf("IsExitStatus(interp.ExitStatus) = false")
	}
	if got := ExitCode(status); got != 42 {
		t.Fatalf("ExitCode(interp.ExitStatus) = %d, want 42", got)
	}
	if got := ExitCode(context.Canceled); got != 130 {
		t.Fatalf("ExitCode(context.Canceled) = %d, want 130", got)
	}
	if got := ExitCode(os.ErrInvalid); got != 127 {
		t.Fatalf("ExitCode(other) = %d, want 127", got)
	}
}

func TestRunInteractiveStatementsIgnoresOrdinaryExitStatus(t *testing.T) {
	runner := newStatusRunner(t, 42)
	stmts := parseTestStmts(t, "dummy\n")
	var stderr bytes.Buffer

	cont, _, err := runInteractiveStatements(context.Background(), runner, stmts, &stderr, nil)
	if !cont {
		t.Fatalf("runInteractiveStatements stopped on ordinary exit status")
	}
	if err != nil {
		t.Fatalf("runInteractiveStatements error = %v, want nil", err)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestRunInteractiveStatementsReturnsExecExitStatus(t *testing.T) {
	runner := newStatusRunner(t, 42)
	stmts := parseTestStmts(t, "exec dummy\n")
	var stderr bytes.Buffer

	cont, _, err := runInteractiveStatements(context.Background(), runner, stmts, &stderr, nil)
	if cont {
		t.Fatalf("runInteractiveStatements continued after exec")
	}
	if got := ExitCode(err); got != 42 {
		t.Fatalf("exec exit code = %d, want 42 (err: %v)", got, err)
	}
}

func TestRunInteractiveStatementsInterrupt(t *testing.T) {
	for _, src := range []string{
		"while :; do :; done; echo after\n",
		"sleep 10; echo after\n",
	} {
		var stdout, stderr bytes.Buffer
		runner, err := interp.New(
			interp.Interactive(true),
			interp.StdIO(strings.NewReader(""), &stdout, &stderr),
			interp.Env(expand.ListEnviron(testEnv(t)...)),
		)
		if err != nil {
			t.Fatalf("interp.New failed: %v", err)
		}
		interrupts := make(chan os.Signal, 1)
		timer := time.AfterFunc(100*time.Millisecond, func() { interrupts <- os.Interrupt })
		start := time.Now()
		cont, _, err := runInteractiveStatements(context.Background(), runner, parseTestStmts(t, src), &stderr, interrupts)
		timer.Stop()
		if !cont || err != nil {
			t.Fatalf("%q: cont=%v err=%v, want the session to continue", src, cont, err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("%q: interrupt took %v", src, elapsed)
		}
		if strings.Contains(stdout.String(), "after") {
			t.Fatalf("%q: rest of the line ran after ^C: %q", src, stdout.String())
		}
		cont, _, err = runInteractiveStatements(context.Background(), runner, parseTestStmts(t, "echo status=$?\n"), &stderr, interrupts)
		if !cont || err != nil {
			t.Fatalf("%q: follow-up cont=%v err=%v", src, cont, err)
		}
		if got := stdout.String(); got != "status=130\n" {
			t.Fatalf("%q: stdout = %q, want status=130", src, got)
		}
	}
}

func newStatusRunner(t *testing.T, status uint8) *interp.Runner {
	t.Helper()
	var stdout, stderr bytes.Buffer
	runner, err := interp.New(
		interp.Interactive(true),
		interp.StdIO(strings.NewReader(""), &stdout, &stderr),
		interp.Env(expand.ListEnviron(testEnv(t)...)),
		interp.ExecHandlers(func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
			return func(ctx context.Context, args []string) error {
				return interp.ExitStatus(status)
			}
		}),
	)
	if err != nil {
		t.Fatalf("interp.New failed: %v", err)
	}
	return runner
}

func parseTestStmts(t *testing.T, src string) []*syntax.Stmt {
	t.Helper()
	prog, err := syntax.NewParser().Parse(strings.NewReader(src), "")
	if err != nil {
		t.Fatalf("parse %q failed: %v", src, err)
	}
	return prog.Stmts
}

func TestSetEnv(t *testing.T) {
	env := []string{"A=1", "B=2", "A=3"}
	env = SetEnv(env, "A", "4")
	if want := []string{"A=1", "B=2", "A=4"}; !reflect.DeepEqual(env, want) {
		t.Fatalf("SetEnv update = %#v, want %#v", env, want)
	}
	env = SetEnv(env, "C", "5")
	if want := []string{"A=1", "B=2", "A=4", "C=5"}; !reflect.DeepEqual(env, want) {
		t.Fatalf("SetEnv append = %#v, want %#v", env, want)
	}
}

func TestHistoryEncodingAndControl(t *testing.T) {
	for _, line := range []string{
		"echo plain",
		"echo one\necho two",
		historyEncodedPrefix + "literal",
	} {
		if got := decodeHistoryLine(encodeHistoryLine(line)); got != line {
			t.Fatalf("history roundtrip = %q, want %q", got, line)
		}
	}

	history := &history{cfg: historyConfig{inMemoryLimit: 10, control: parseHistoryControl("ignoreboth")}}
	if history.Add(" leading-space") {
		t.Fatalf("history saved ignorespace entry")
	}
	if !history.Add("echo ok") {
		t.Fatalf("history did not save first entry")
	}
	if history.Add("echo ok") {
		t.Fatalf("history saved duplicate entry")
	}
	if got, want := history.Entries(), []string{"echo ok"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("history entries = %#v, want %#v", got, want)
	}
}

func TestHistoryHistappendRewrite(t *testing.T) {
	file := filepath.Join(t.TempDir(), "history")
	if err := os.WriteFile(file, []byte("echo old\n"), 0o666); err != nil {
		t.Fatal(err)
	}

	history := &history{
		cfg:         historyConfig{inMemoryLimit: 10, file: file},
		appendOnAdd: func() bool { return false },
	}
	if err := history.LoadFile(file); err != nil {
		t.Fatal(err)
	}
	if !history.Add("echo new") {
		t.Fatalf("history did not save new entry")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "echo old\n"; got != want {
		t.Fatalf("history file before rewrite = %q, want %q", got, want)
	}
	if err := history.SaveOnExit(); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "echo old\necho new\n"; got != want {
		t.Fatalf("history file after exit = %q, want %q", got, want)
	}
}

func TestHistoryBuiltinFlags(t *testing.T) {
	h := &history{cfg: historyConfig{inMemoryLimit: 10}}
	h.append("one")
	h.append("two")
	h.append("three")

	var out bytes.Buffer
	if err := builtinHistory(h, []string{"-d", "2"}, &out); err != nil {
		t.Fatalf("history -d failed: %v", err)
	}
	if got, want := h.Entries(), []string{"one", "three"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries after delete = %#v, want %#v", got, want)
	}

	file := filepath.Join(t.TempDir(), "history")
	if err := builtinHistory(h, []string{"-w", file}, &out); err != nil {
		t.Fatalf("history -w failed: %v", err)
	}
	if err := builtinHistory(h, []string{"-c"}, &out); err != nil {
		t.Fatalf("history -c failed: %v", err)
	}
	if got := h.Entries(); len(got) != 0 {
		t.Fatalf("entries after clear = %#v, want empty", got)
	}
	if err := builtinHistory(h, []string{"-r", file}, &out); err != nil {
		t.Fatalf("history -r failed: %v", err)
	}
	if got, want := h.Entries(), []string{"one", "three"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries after read = %#v, want %#v", got, want)
	}

	if err := builtinHistory(h, []string{"-d", "99"}, &out); err == nil {
		t.Fatalf("history -d out of range should fail")
	}
	if err := builtinHistory(h, []string{"-x"}, &out); err == nil {
		t.Fatalf("history -x should fail")
	}
}

func TestRunHistoryBuiltin(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			history
			history -d 1 || echo no-entry
			history -c
		`},
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run history builtin failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "no-entry\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "history: 1: history position out of range\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func TestBuiltinFc(t *testing.T) {
	h := &history{cfg: historyConfig{inMemoryLimit: 100}}
	for i := 0; i < 20; i++ {
		h.append(fmt.Sprintf("cmd-%d", i))
	}

	var out bytes.Buffer
	if err := builtinFc(h, []string{"-l"}, &out); err != nil {
		t.Fatalf("fc -l failed: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	// The newest entry stands for the fc command itself and is left out.
	if len(lines) != 16 || lines[0] != "4\t cmd-3" || lines[15] != "19\t cmd-18" {
		t.Fatalf("fc -l default range = %q", out.String())
	}

	out.Reset()
	if err := builtinFc(h, []string{"-l", "3", "5"}, &out); err != nil {
		t.Fatalf("fc -l 3 5 failed: %v", err)
	}
	if got, want := out.String(), "3\t cmd-2\n4\t cmd-3\n5\t cmd-4\n"; got != want {
		t.Fatalf("fc -l 3 5 = %q, want %q", got, want)
	}

	out.Reset()
	if err := builtinFc(h, []string{"-l", "-2", "-1"}, &out); err != nil {
		t.Fatalf("fc -l -2 -1 failed: %v", err)
	}
	if got, want := out.String(), "18\t cmd-17\n19\t cmd-18\n"; got != want {
		t.Fatalf("fc -l -2 -1 = %q, want %q", got, want)
	}

	if err := builtinFc(h, nil, &out); err == nil {
		t.Fatalf("fc without -l should fail")
	}
	if err := builtinFc(h, []string{"-l", "abc"}, &out); err == nil {
		t.Fatalf("fc -l with invalid offset should fail")
	}
	out.Reset()
	if err := builtinFc(h, []string{"-l", "5", "3"}, &out); err != nil {
		t.Fatalf("fc -l 5 3 failed: %v", err)
	}
	if got, want := out.String(), "5\t cmd-4\n4\t cmd-3\n3\t cmd-2\n"; got != want {
		t.Fatalf("fc -l 5 3 = %q, want %q", got, want)
	}
	out.Reset()
	if err := builtinFc(h, []string{"-lnr", "3", "4"}, &out); err != nil {
		t.Fatalf("fc -lnr 3 4 failed: %v", err)
	}
	if got, want := out.String(), "\t cmd-3\n\t cmd-2\n"; got != want {
		t.Fatalf("fc -lnr 3 4 = %q, want %q", got, want)
	}

	var empty bytes.Buffer
	if err := builtinFc(&history{}, []string{"-l"}, &empty); err != nil {
		t.Fatalf("fc -l with empty history failed: %v", err)
	}
	if empty.Len() != 0 {
		t.Fatalf("fc -l with empty history = %q, want empty", empty.String())
	}
}

func TestRunFcBuiltin(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			fc -l
			fc 2>/dev/null || echo no-fc
		`},
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run fc builtin failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "no-fc\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr.String() != "" {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

// TestDefaultBindings pins down the default key bindings a new shell installs.
// Home and End in their various encodings are decoded natively by the readline
// terminal (see TestEscapeHomeEndMapping), so they are deliberately not bound
// here and must pass through the binding filter untouched.
func TestDefaultBindings(t *testing.T) {
	shell, err := New(Config{Env: testEnv(t)})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	var out bytes.Buffer
	if err := shell.bindings.handleBind(nil, &out); err != nil {
		t.Fatalf("handleBind failed: %v", err)
	}
	want := `"\e[5~": previous-history` + "\n" + `"\e[6~": next-history` + "\n"
	if got := out.String(); got != want {
		t.Fatalf("default bindings = %q, want %q", got, want)
	}
	for _, seq := range []string{"\x1b[1~", "\x1b[4~", "\x1b[H", "\x1b[F", "\x1bOH", "\x1bOF"} {
		in := &keyBindingInput{src: bytes.NewReader([]byte(seq)), mgr: shell.bindings}
		got, err := io.ReadAll(in)
		if err != nil {
			t.Fatalf("read %q failed: %v", seq, err)
		}
		if string(got) != seq {
			t.Fatalf("binding filter rewrote %q to %q", seq, got)
		}
	}
}

func TestBindParser(t *testing.T) {
	key, action, err := parseBindArgs([]string{`"\e[A": history-search-backward`})
	if err != nil {
		t.Fatalf("parseBindArgs failed: %v", err)
	}
	if key != `"\e[A"` || action != "history-search-backward" {
		t.Fatalf("bind args = %q, %q", key, action)
	}
	seq, err := parseKeySequence(key)
	if err != nil {
		t.Fatalf("parseKeySequence failed: %v", err)
	}
	if want := []byte{0x1b, '[', 'A'}; !reflect.DeepEqual(seq, want) {
		t.Fatalf("key sequence = %#v, want %#v", seq, want)
	}
	if got, ok := lookupBindAction(action); !ok || got != keyActionHistorySearchBackward {
		t.Fatalf("bind action = %v, %v", got, ok)
	}
}

func TestBindListing(t *testing.T) {
	m := &keyBindingManager{entries: make(map[string]*goKeyBindingEntry)}
	if err := m.handleBind([]string{`"\e[A": history-search-backward`}, io.Discard); err != nil {
		t.Fatalf("handleBind failed: %v", err)
	}
	if err := m.handleBind([]string{`"\C-a": beginning-of-line`}, io.Discard); err != nil {
		t.Fatalf("handleBind failed: %v", err)
	}

	var out bytes.Buffer
	if err := m.handleBind([]string{"-p"}, &out); err != nil {
		t.Fatalf("handleBind -p failed: %v", err)
	}
	want := `"\C-a": beginning-of-line` + "\n" + `"\e[A": history-search-backward` + "\n"
	if got := out.String(); got != want {
		t.Fatalf("listing = %q, want %q", got, want)
	}

	out.Reset()
	if err := m.handleBind([]string{"-P"}, &out); err != nil {
		t.Fatalf("handleBind -P failed: %v", err)
	}
	for _, line := range []string{
		`history-search-backward can be found on "\e[A".`,
		`history-search-forward is not bound to any keys.`,
		// \e[A no longer runs previous-history.
		`previous-history can be found on "\C-p".`,
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Fatalf("bind -P = %q, want a line %q", out.String(), line)
		}
	}

	out.Reset()
	if err := m.handleBind(nil, &out); err != nil {
		t.Fatalf("handleBind with no args failed: %v", err)
	}
	if got := out.String(); got != want {
		t.Fatalf("no-arg listing = %q, want %q", got, want)
	}
}

func TestHistorySearchKeepsCursorAtSearchPosition(t *testing.T) {
	const long = `sed -i -E 's/const bufWriterPoolBufferSize = .+/var bufWriterPoolBufferSize = func() int { n, _ := strconv.Atoi(os.Getenv("HTTP2_WRITER_POOL_BUFFER_SIZE")); return max(n, 32768) }()/' /Users/xiangyu.lu/go/pkg/mod/golang.org/x/net@v0.54.0/http2/http2.go`
	const short = `sed -n '1p' http2.go`

	history := &history{cfg: historyConfig{inMemoryLimit: 10}}
	history.append("echo ignored")
	history.append(short)
	history.append(long)

	var gotLine []rune
	gotPos := -1
	search := &historySearch{
		history: history,
		setBuffer: func(_ *readline.Instance, line []rune, pos int) bool {
			gotLine = append([]rune(nil), line...)
			gotPos = pos
			return true
		},
		searchIndex: -1,
	}

	search.OnChange([]rune("sed"), 3, 0)
	if !search.applySearch(keyActionHistorySearchBackward) {
		t.Fatalf("first history search failed")
	}
	if got := string(gotLine); got != long {
		t.Fatalf("first match = %q, want %q", got, long)
	}
	if gotPos != len([]rune("sed")) {
		t.Fatalf("first cursor position = %d, want %d", gotPos, len([]rune("sed")))
	}

	if !search.applySearch(keyActionHistorySearchBackward) {
		t.Fatalf("second history search failed")
	}
	if got := string(gotLine); got != short {
		t.Fatalf("second match = %q, want %q", got, short)
	}
	if gotPos != len([]rune("sed")) {
		t.Fatalf("second cursor position = %d, want %d", gotPos, len([]rune("sed")))
	}
}

func TestHistorySearchBellWritesDirectly(t *testing.T) {
	var stdout bytes.Buffer
	rl, err := readline.NewEx(&readline.Config{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
	})
	if err != nil {
		t.Fatalf("readline.NewEx failed: %v", err)
	}
	defer rl.Close()

	search := &historySearch{rl: rl}
	search.emitBell()
	if got, want := stdout.Bytes(), []byte{0x07}; !bytes.Equal(got, want) {
		t.Fatalf("bell output = %#v, want %#v", got, want)
	}
}

func TestSetReadlineBuffer(t *testing.T) {
	rl, err := readline.NewEx(&readline.Config{
		Stdin:          strings.NewReader("\n"),
		FuncIsTerminal: func() bool { return false },
	})
	if err != nil {
		t.Fatalf("readline.NewEx failed: %v", err)
	}
	defer rl.Close()

	if !setReadlineBuffer(rl, []rune("hello"), 2) {
		t.Fatalf("setReadlineBuffer returned false")
	}
	line, err := rl.ReadLine()
	if err != nil {
		t.Fatalf("ReadLine failed: %v", err)
	}
	if got, want := line, "hello"; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

// TestSetReadlineBufferRedrawsWhilePrompting guards the interactive history
// search path: replacing the buffer while a Readline call is prompting must
// repaint the line without waiting for another keystroke.
func TestSetReadlineBufferRedrawsWhilePrompting(t *testing.T) {
	stdinR, stdinW := io.Pipe()
	var out syncBuffer
	rl, err := readline.NewEx(&readline.Config{
		Prompt:         "p> ",
		Stdin:          stdinR,
		Stdout:         &out,
		FuncIsTerminal: func() bool { return true },
		FuncMakeRaw:    func() error { return nil },
		FuncExitRaw:    func() error { return nil },
		FuncGetSize:    func() (int, int) { return 80, 24 },
	})
	if err != nil {
		t.Fatalf("readline.NewEx failed: %v", err)
	}
	defer rl.Close()

	type result struct {
		line string
		err  error
	}
	res := make(chan result, 1)
	go func() {
		line, err := rl.ReadLine()
		res <- result{line, err}
	}()

	waitForOutput(t, &out, "p> ", 2*time.Second)
	if !setReadlineBuffer(rl, []rune("echo one"), 4) {
		t.Fatalf("setReadlineBuffer returned false")
	}
	waitForOutput(t, &out, "echo one", 2*time.Second)

	if _, err := stdinW.Write([]byte("\n")); err != nil {
		t.Fatalf("write stdin failed: %v", err)
	}
	select {
	case got := <-res:
		if got.err != nil {
			t.Fatalf("ReadLine failed: %v", got.err)
		}
		if got.line != "echo one" {
			t.Fatalf("line = %q, want %q", got.line, "echo one")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ReadLine did not return")
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitForOutput(t *testing.T, s *syncBuffer, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(s.String(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output %q", want, s.String())
}

func TestCompletionHelpers(t *testing.T) {
	ctx := parseCompletionContext([]rune("cd ~/Do"))
	if ctx.isCommand || ctx.command != "cd" || ctx.prefix != "~/Do" {
		t.Fatalf("completion context = %#v", ctx)
	}
	if got, want := escapeCompletionForContext("a b$", 0), `a\ b\$`; got != want {
		t.Fatalf("escaped completion = %q, want %q", got, want)
	}
	if got, want := escapeCompletionForContext(`a"$`, '"'), `a\"\$`; got != want {
		t.Fatalf("double-quoted completion = %q, want %q", got, want)
	}
	if got, want := longestCommonPrefix([]string{"alpha", "alpine"}), "alp"; got != want {
		t.Fatalf("longest common prefix = %q, want %q", got, want)
	}
	if got, want := hostCandidatesFrom("alice@lo", []string{"localhost", "logs", "remote"}), []string{"alice@localhost", "alice@logs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("host candidates = %#v, want %#v", got, want)
	}
	expanded, ok := expandTilde("~/src", "/home/tester")
	if !ok || expanded != filepath.Join("/home/tester", "src") {
		t.Fatalf("expandTilde = %q, %v", expanded, ok)
	}
}

func TestPromptRenderer(t *testing.T) {
	state := &promptState{
		vars:      map[string]string{"USER": "alice", "HOME": "/home/alice"},
		dir:       "/home/alice/project",
		host:      "host.example",
		shortHost: "host",
		seq:       3,
		now:       time.Date(2026, 5, 15, 9, 8, 7, 0, time.UTC),
	}
	got := (&promptRenderer{src: `\u@\h:\w \D{%F} \# \$`, state: state}).render()
	want := "alice@host:~/project 2026-05-15 3 " + state.promptSymbol()
	if got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
	if got := defaultPrompt(""); !strings.HasPrefix(got, "sh-0.0") {
		t.Fatalf("empty-version prompt = %q", got)
	}
}

func TestPromptHistoryNumberEscape(t *testing.T) {
	hist := &history{cfg: historyConfig{inMemoryLimit: 10}}
	state := &promptState{env: &promptEnv{history: hist}, seq: 9}
	hist.append("one")
	hist.append("two")

	got := (&promptRenderer{src: `\! \#`, state: state}).render()
	if want := "3 9"; got != want {
		t.Fatalf("rendered prompt = %q, want %q", got, want)
	}

	got = (&promptRenderer{src: `\!`, state: &promptState{}}).render()
	if want := "0"; got != want {
		t.Fatalf("rendered prompt without history = %q, want %q", got, want)
	}
}

func TestPromptCommandSubstitutionKeepsOutputOnExitStatus(t *testing.T) {
	ctx := context.Background()
	var stdout, stderr bytes.Buffer
	runner, err := interp.New(
		interp.Interactive(true),
		interp.StdIO(strings.NewReader(""), &stdout, &stderr),
		interp.Env(expand.ListEnviron(testEnv(t)...)),
	)
	if err != nil {
		t.Fatalf("interp.New failed: %v", err)
	}
	run := func(script string) error {
		prog, err := syntax.NewParser().Parse(strings.NewReader(script), "")
		if err != nil {
			return err
		}
		return runner.Run(ctx, prog)
	}
	if err := run(`__git_ps1() { printf "$1" master; return 7; }`); err != nil {
		t.Fatalf("define __git_ps1 failed: %v", err)
	}
	if err := run(`false`); !IsExitStatus(err) {
		t.Fatalf("false status = %v, want ExitStatus", err)
	}

	state := &promptState{
		ctx: ctx,
		env: &promptEnv{
			runner: runner,
			stdin:  strings.NewReader(""),
			stderr: &stderr,
		},
		vars:      map[string]string{"USER": "alice", "HOME": "/home/alice"},
		dir:       "/home/alice/project",
		host:      "host.example",
		shortHost: "host",
		now:       time.Date(2026, 5, 15, 9, 8, 7, 0, time.UTC),
	}
	got := (&promptRenderer{src: `\w$(__git_ps1 " (%s)")!`, state: state}).render()
	want := "~/project (master)!"
	if got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
}

func TestPromptvarsDisabled(t *testing.T) {
	ctx := context.Background()
	var stdout, stderr bytes.Buffer
	env := SetEnv(testEnv(t), "HOME", "/home/alice")
	runner, err := interp.New(
		interp.Interactive(true),
		interp.StdIO(strings.NewReader(""), &stdout, &stderr),
		interp.Env(expand.ListEnviron(env...)),
	)
	if err != nil {
		t.Fatalf("interp.New failed: %v", err)
	}
	opts := newShellOptions(true)

	state := &promptState{
		ctx: ctx,
		env: &promptEnv{
			runner: runner,
			opts:   opts,
			stdin:  strings.NewReader(""),
			stderr: &stderr,
		},
		vars: map[string]string{"HOME": "/home/alice"},
		dir:  "/home/alice/project",
	}
	src := `\w $HOME`

	got := (&promptRenderer{src: src, state: state}).render()
	if want := "~/project /home/alice"; got != want {
		t.Fatalf("prompt with promptvars on = %q, want %q", got, want)
	}

	opt, _, managed := shoptOption(opts, false, "promptvars")
	if opt == nil || !managed {
		t.Fatalf("promptvars should be a gosh-managed option")
	}
	*opt = false

	got = (&promptRenderer{src: src, state: state}).render()
	if want := "~/project $HOME"; got != want {
		t.Fatalf("prompt with promptvars off = %q, want %q", got, want)
	}
}

func TestShellOptionVersion(t *testing.T) {
	env := &shellEnviron{
		base:    expand.ListEnviron("X=1"),
		version: "1.2.3",
	}
	if got := env.Get("BASH_VERSION").String(); got != "1.2.3(1)-gosh" {
		t.Fatalf("BASH_VERSION = %q", got)
	}
}

func TestSetVerboseOptionAccepted(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			set +v
			echo after-plus
			set -v
			case $- in *v*) echo bad-v;; *) echo verbose-ignored;; esac
			set +v
			echo after-minus
			builtin set -o verbose
			echo builtin-ok
			command set +o verbose
			echo command-ok
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run set verbose option failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"after-plus",
		"verbose-ignored",
		"after-minus",
		"builtin-ok",
		"command-ok",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestRunCommandDashVariable(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args:    []string{"gosh", "-c", `printf 'marker=<%s> dash=<%s>\n' "${GOSH_INTERACTIVE-}" "$-"`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run dash variable failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "marker=<> dash=<>\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestRunInteractiveMarkerAndDashVariable(t *testing.T) {
	stdinPath := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(stdinPath, []byte("printf 'marker=<%s> dash=<%s>\\n' \"${GOSH_INTERACTIVE-}\" \"$-\"\nexit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(stdinPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()

	var stdout, stderr bytes.Buffer
	err = Run(Config{
		Args:       []string{"gosh"},
		Stdin:      stdin,
		Stdout:     &stdout,
		Stderr:     &stderr,
		Env:        testEnv(t),
		IsTerminal: true,
		Version:    "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run interactive marker failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "marker=<1> dash=<>\n"; got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %q", got, want, stderr.String())
	}
}

func TestShoptQuiet(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q extglob; then echo bad-extglob-default; else echo extglob-off; fi
			shopt -s extglob
			if shopt -q extglob; then echo extglob-on; else echo bad-extglob-set; fi
			if builtin shopt -q extglob; then echo builtin-extglob-on; else echo bad-builtin-extglob; fi
			if command shopt -q extglob; then echo command-extglob-on; else echo bad-command-extglob; fi
			if shopt -q extglob nullglob; then echo bad-mixed; else echo mixed-off; fi
			if shopt -q -o errexit; then echo bad-errexit-default; else echo errexit-off; fi
			shopt -q -s nullglob
			if shopt -q nullglob; then echo nullglob-on; else echo bad-nullglob-set; fi
			shopt -qu nullglob
			if shopt -q nullglob; then echo bad-nullglob-unset; else echo nullglob-off; fi
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run shopt -q failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"extglob-off",
		"extglob-on",
		"builtin-extglob-on",
		"command-extglob-on",
		"mixed-off",
		"errexit-off",
		"nullglob-on",
		"nullglob-off",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptSetMixedOptions(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			shopt -s extglob failglob
			if shopt -q extglob failglob; then echo bash-set; else echo bad-bash-set; fi
			shopt -u extglob failglob
			if shopt -q extglob || shopt -q failglob; then echo bad-bash-unset; else echo bash-unset; fi
			shopt -s -o noglob
			if shopt -q -o noglob; then echo posix-set; else echo bad-posix-set; fi
			shopt -u -o noglob
			if shopt -q -o noglob; then echo bad-posix-unset; else echo posix-unset; fi
			builtin set -o noglob
			if shopt -q -o noglob; then echo builtin-posix-set; else echo bad-builtin-posix-set; fi
			command set +o noglob
			if shopt -q -o noglob; then echo bad-command-posix-unset; else echo command-posix-unset; fi
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run mixed shopt set failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"bash-set",
		"bash-unset",
		"posix-set",
		"posix-unset",
		"builtin-posix-set",
		"command-posix-unset",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestShellOptionTableInvariants pins the descriptor table that shopt, "set
// -o" and newShellOptions all derive from: names are unique, each namespace
// keeps the exact contents and order shopt prints, and no option claims to be
// both gosh-managed and upstream-supported.
func TestShellOptionTableInvariants(t *testing.T) {
	seen := make(map[string]bool, len(shellOptionTable))
	for _, desc := range shellOptionTable {
		if desc.name == "" {
			t.Fatalf("shellOptionTable has an unnamed entry")
		}
		if seen[desc.name] {
			t.Fatalf("shellOptionTable has duplicate option %q", desc.name)
		}
		seen[desc.name] = true
		if desc.managed && desc.upstream {
			t.Fatalf("option %q is both gosh-managed and upstream-supported", desc.name)
		}
		if desc.posix && (desc.managed || desc.upstream || desc.defaultOn || desc.interactiveOn) {
			t.Fatalf("posix option %q must not carry bash option metadata", desc.name)
		}
	}

	wantPosix := []string{
		"allexport", "errexit", "noexec", "noglob", "nounset", "xtrace",
		"pipefail",
	}
	wantBash := []string{
		"dotglob", "expand_aliases", "extglob", "globstar", "lastpipe",
		"nocaseglob", "nullglob", "assoc_expand_once", "autocd", "cdable_vars",
		"cdspell", "checkhash", "checkjobs", "checkwinsize", "cmdhist",
		"compat31", "compat32", "compat40", "compat41", "compat42", "compat43",
		"compat44", "complete_fullquote", "direxpand", "dirspell", "execfail",
		"extdebug", "extquote", "failglob", "force_fignore",
		"globasciiranges", "gnu_errfmt", "histappend", "histreedit",
		"histverify", "hostcomplete", "huponexit", "inherit_errexit",
		"interactive_comments", "lithist", "localvar_inherit",
		"localvar_unset", "login_shell", "mailwarn",
		"no_empty_cmd_completion", "nocasematch", "progcomp", "progcomp_alias",
		"promptvars", "restricted_shell", "shift_verbose", "sourcepath",
		"xpg_echo",
	}
	if !reflect.DeepEqual(shoptPosixOptionNames, wantPosix) {
		t.Fatalf("posix option names = %q, want %q", shoptPosixOptionNames, wantPosix)
	}
	if !reflect.DeepEqual(shoptBashOptionNames, wantBash) {
		t.Fatalf("bash option names = %q, want %q", shoptBashOptionNames, wantBash)
	}

	wantDefaultOn := []string{
		"checkwinsize", "cmdhist", "complete_fullquote", "extquote",
		"force_fignore", "hostcomplete", "inherit_errexit",
		"interactive_comments", "progcomp", "promptvars", "sourcepath",
	}
	wantManaged := []string{
		"checkwinsize", "cmdhist", "failglob", "histappend", "hostcomplete",
		"lithist", "progcomp", "promptvars",
	}
	wantUpstream := []string{
		"dotglob", "expand_aliases", "extglob", "globstar", "lastpipe",
		"nocaseglob", "nullglob",
	}
	var gotDefaultOn, gotManaged, gotUpstream []string
	for _, desc := range shellOptionTable {
		if desc.defaultOn {
			gotDefaultOn = append(gotDefaultOn, desc.name)
		}
		if desc.managed {
			gotManaged = append(gotManaged, desc.name)
		}
		if desc.upstream {
			gotUpstream = append(gotUpstream, desc.name)
		}
	}
	sort.Strings(gotDefaultOn)
	sort.Strings(gotManaged)
	sort.Strings(gotUpstream)
	if !reflect.DeepEqual(gotDefaultOn, wantDefaultOn) {
		t.Fatalf("default-on options = %q, want %q", gotDefaultOn, wantDefaultOn)
	}
	if !reflect.DeepEqual(gotManaged, wantManaged) {
		t.Fatalf("managed options = %q, want %q", gotManaged, wantManaged)
	}
	if !reflect.DeepEqual(gotUpstream, wantUpstream) {
		t.Fatalf("upstream options = %q, want %q", gotUpstream, wantUpstream)
	}

	// The interactive default is the sole difference between the two
	// newShellOptions flavours.
	script, interactive := newShellOptions(false), newShellOptions(true)
	for _, name := range shoptBashOptionNames {
		scriptOn, _ := script.enabled(false, name)
		interactiveOn, _ := interactive.enabled(false, name)
		want := scriptOn || name == "expand_aliases"
		if interactiveOn != want {
			t.Fatalf("interactive default for %q = %v, want %v", name, interactiveOn, want)
		}
	}
}

func TestShoptListMatchesUpstream(t *testing.T) {
	for _, posix := range []bool{false, true} {
		script := "shopt"
		if posix {
			script = "shopt -o"
		}
		prog, err := syntax.NewParser().Parse(strings.NewReader(script), "")
		if err != nil {
			t.Fatal(err)
		}

		var upstreamOut, upstreamErr bytes.Buffer
		runner, err := interp.New(interp.StdIO(strings.NewReader(""), &upstreamOut, &upstreamErr))
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Run(context.Background(), prog); err != nil {
			t.Fatalf("upstream %s failed: %v\nstderr: %s", script, err, upstreamErr.String())
		}

		var got bytes.Buffer
		printShoptOptions(&got, newShellOptions(false), posix, false)
		gotEntries := shoptListingEntries(got.String())
		wantEntries := shoptListingEntries(upstreamOut.String())
		if !reflect.DeepEqual(gotEntries, wantEntries) {
			t.Fatalf("gosh %s listing drifted from mvdan.cc/sh:\ngosh: %q\nupstream: %q", script, gotEntries, wantEntries)
		}
	}
}

// shoptListingEntries reduces a shopt listing to ordered "name\tstate" pairs,
// dropping the "(not supported)" annotation which gosh intentionally renders
// differently for the options it manages itself.
func shoptListingEntries(s string) []string {
	var entries []string
	for _, line := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if line == "" {
			continue
		}
		name, rest, _ := strings.Cut(line, "\t")
		state, _, _ := strings.Cut(rest, "\t")
		entries = append(entries, name+"\t"+state)
	}
	return entries
}

func TestShoptCheckwinsize(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q checkwinsize; then echo default-on; else echo bad-default; fi
			shopt -u checkwinsize
			if shopt -q checkwinsize; then echo bad-unset; else echo unset; fi
			shopt -s checkwinsize
			if shopt -q checkwinsize; then echo set; else echo bad-set; fi
			builtin shopt -u checkwinsize
			if command shopt -q checkwinsize; then echo bad-command-query; else echo command-query-unset; fi
			command shopt -s checkwinsize
			shopt checkwinsize
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run checkwinsize shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"default-on",
		"unset",
		"set",
		"command-query-unset",
		"checkwinsize\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptFailglob(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q failglob; then echo bad-default; else echo default-off; fi
			shopt -s failglob
			if shopt -q failglob; then echo set; else echo bad-set; fi
			shopt -u failglob
			if shopt -q failglob; then echo bad-unset; else echo unset; fi
			shopt -s failglob
			shopt failglob
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run failglob shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"default-off",
		"set",
		"unset",
		"failglob\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptHistappend(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q histappend; then echo bad-default; else echo default-off; fi
			shopt -s histappend
			if shopt -q histappend; then echo set; else echo bad-set; fi
			shopt -u histappend
			if shopt -q histappend; then echo bad-unset; else echo unset; fi
			shopt -s histappend
			shopt histappend
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run histappend shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"default-off",
		"set",
		"unset",
		"histappend\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptCmdhistLithist(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q cmdhist; then echo cmdhist-default-on; else echo bad-cmdhist-default; fi
			if shopt -q lithist; then echo bad-lithist-default; else echo lithist-default-off; fi
			shopt -u cmdhist
			if shopt -q cmdhist; then echo bad-cmdhist-unset; else echo cmdhist-unset; fi
			shopt -s lithist
			if shopt -q lithist; then echo lithist-set; else echo bad-lithist-set; fi
			shopt cmdhist
			shopt lithist
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run cmdhist/lithist shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"cmdhist-default-on",
		"lithist-default-off",
		"cmdhist-unset",
		"lithist-set",
		"cmdhist\toff",
		"lithist\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptHostcomplete(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q hostcomplete; then echo default-on; else echo bad-default; fi
			shopt -u hostcomplete
			if shopt -q hostcomplete; then echo bad-unset; else echo unset; fi
			shopt -s hostcomplete
			if shopt -q hostcomplete; then echo set; else echo bad-set; fi
			shopt hostcomplete
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run hostcomplete shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"default-on",
		"unset",
		"set",
		"hostcomplete\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptProgcomp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q progcomp; then echo default-on; else echo bad-default; fi
			shopt -u progcomp
			if shopt -q progcomp; then echo bad-unset; else echo unset; fi
			shopt -s progcomp
			if shopt -q progcomp; then echo set; else echo bad-set; fi
			shopt progcomp
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run progcomp shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"default-on",
		"unset",
		"set",
		"progcomp\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestShoptPromptvars(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			if shopt -q promptvars; then echo default-on; else echo bad-default; fi
			shopt -u promptvars
			if shopt -q promptvars; then echo bad-unset; else echo unset; fi
			shopt -s promptvars
			shopt promptvars
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run promptvars shopt failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"default-on",
		"unset",
		"promptvars\ton",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

func TestPrintfDashDash(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			printf -- '%s\n' direct
			builtin printf -- '%s\n' builtin
			command printf -- '%s\n' command
			printf() { echo "$1:$2"; }
			printf -- function
		`},
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
		Version: "1.2.3",
	})
	if err != nil {
		t.Fatalf("Run printf -- failed: %v\nstderr: %s", err, stderr.String())
	}
	want := strings.Join([]string{
		"direct",
		"builtin",
		"command",
		"--:function",
		"",
	}, "\n")
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}
}

// TestKeyBindingInputDropsUnhandledCustomActions makes sure a bound sequence
// whose action handler is missing or declines the key never leaks the action
// rune itself into readline's input stream. Only readline's own control
// characters are handed back.
func TestKeyBindingInputDropsUnhandledCustomActions(t *testing.T) {
	tests := []struct {
		name    string
		bind    string
		seq     []byte
		handler func(rune) bool
		want    []byte
	}{
		{
			name: "custom action without handler",
			bind: `"\e[A": history-search-backward`,
			seq:  []byte{0x1b, '[', 'A'},
			want: nil,
		},
		{
			name:    "custom action declined by handler",
			bind:    `"\e[B": history-search-forward`,
			seq:     []byte{0x1b, '[', 'B'},
			handler: func(rune) bool { return false },
			want:    nil,
		},
		{
			name:    "custom action handled",
			bind:    `"\e[A": history-search-backward`,
			seq:     []byte{0x1b, '[', 'A'},
			handler: func(rune) bool { return true },
			want:    nil,
		},
		{
			name: "readline control action falls back to its byte",
			bind: `"\C-x": beginning-of-line`,
			seq:  []byte{0x18},
			want: []byte{byte(readline.CharLineStart)},
		},
		{
			name: "unbound bytes pass through",
			bind: `"\e[A": history-search-backward`,
			seq:  []byte("abc"),
			want: []byte("abc"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := &keyBindingManager{entries: make(map[string]*goKeyBindingEntry)}
			if err := m.handleBind([]string{test.bind}, io.Discard); err != nil {
				t.Fatalf("handleBind failed: %v", err)
			}
			if test.handler != nil {
				for action := range bindActionNames {
					m.registerActionHandler(action, test.handler)
				}
			}
			in := &keyBindingInput{src: bytes.NewReader(test.seq), mgr: m}
			got, err := io.ReadAll(in)
			if err != nil {
				t.Fatalf("read failed: %v", err)
			}
			if len(got) == 0 {
				got = nil
			}
			if !bytes.Equal(got, test.want) {
				t.Fatalf("input = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestBindOptions(t *testing.T) {
	m := &keyBindingManager{entries: make(map[string]*goKeyBindingEntry)}
	inputrc := filepath.Join(t.TempDir(), "inputrc")
	if err := os.WriteFile(inputrc, []byte("# comment\nset completion-ignore-case on\n$if Bash\n\"\\C-x\": backward-word\n$endif\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := m.handleBind(args, &out)
		return out.String(), err
	}
	if _, err := run("-f", inputrc, "set bell-style none", `"\C-o": forward-word`); err != nil {
		t.Fatalf("bind -f failed: %v", err)
	}
	if got, err := run("-q", "backward-word"); err != nil || got != `backward-word can be invoked via "\eb", "\C-x".`+"\n" {
		t.Fatalf("bind -q backward-word = %q, %v", got, err)
	}
	if _, err := run("-u", "backward-word", "-r", `\C-o`); err != nil {
		t.Fatalf("bind -u/-r failed: %v", err)
	}
	if got, err := run("-p"); err != nil || got != "" {
		t.Fatalf("bind -p after unbinding = %q, %v", got, err)
	}
	if got, err := run("-q", "history-search-forward"); ExitCode(err) != 1 || got != "history-search-forward is not bound to any keys.\n" {
		t.Fatalf("bind -q unbound = %q, %v", got, err)
	}
	if _, err := run("-q", "no-such-function"); err == nil || !strings.Contains(err.Error(), "unknown function name") {
		t.Fatalf("bind -q unknown = %v", err)
	}
	if _, err := run("-z"); err == nil || !strings.Contains(err.Error(), "invalid option") {
		t.Fatalf("bind -z = %v", err)
	}
	if got, err := run("-l"); err != nil || !strings.Contains(got, "unix-word-rubout\n") {
		t.Fatalf("bind -l = %q, %v", got, err)
	}

	// A function readline runs from an escape sequence gets that sequence.
	if _, err := run(`"\C-x": backward-word`); err != nil {
		t.Fatal(err)
	}
	in := &keyBindingInput{src: strings.NewReader("a\x18b"), mgr: m}
	if got, err := io.ReadAll(in); err != nil || string(got) != "a\x1bbb" {
		t.Fatalf("input = %q, %v", got, err)
	}
}

func TestBindShellCommand(t *testing.T) {
	m := &keyBindingManager{entries: make(map[string]*goKeyBindingEntry)}
	if err := m.handleBind([]string{"-x", `"\C-g": echo "hi"`}, io.Discard); err != nil {
		t.Fatalf("bind -x failed: %v", err)
	}
	var out bytes.Buffer
	if err := m.handleBind([]string{"-X"}, &out); err != nil || out.String() != `"\C-g": "echo \"hi\""`+"\n" {
		t.Fatalf("bind -X = %q, %v", out.String(), err)
	}
	if err := m.handleBind([]string{"-p"}, &out); err != nil || strings.Contains(out.String(), "\n\"") {
		t.Fatalf("bind -p listed the command binding: %q", out.String())
	}

	// The keys typed before the binding reach readline before the command
	// runs, and the ones after it only once it ran.
	var events []string
	in := &keyBindingInput{src: strings.NewReader("ab\x07c"), mgr: m}
	m.setCommandRunner(func(command string) { events = append(events, "run "+command) })
	buf := make([]byte, 16)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			events = append(events, "read "+string(buf[:n]))
		}
		if err != nil {
			break
		}
	}
	if want := []string{"read ab", `run echo "hi"`, "read c"}; !slices.Equal(events, want) {
		t.Fatalf("events = %q, want %q", events, want)
	}
}

func TestLastpipeOption(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Args: []string{"gosh", "-c", `
			x=before
			printf 'after\n' | read x
			echo "off:$x"
			shopt -q lastpipe; echo "q1:$?"
			shopt -s lastpipe
			shopt -q lastpipe; echo "q2:$?"
			printf 'after\n' | read x
			echo "on:$x"
		`},
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nstderr: %s", err, stderr.String())
	}
	want := "off:before\nq1:1\nq2:0\non:after\n"
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
}

func installShellOptionVariable(runner *interp.Runner, version string) {
	if runner == nil {
		return
	}
	runner.Env = newShellEnviron(runner.Env, version)
}

func TestKillJobsAndExternalPIDs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	script := `
		sleep 30 &
		pid=$!
		jobs -p
		kill "$pid"
		wait "$pid" 2>/dev/null
		echo "killed-bg:$?"
		sleep 30 &
		kill -s 0 -- %+ && echo "spec-0-ok"
		kill %+
		wait %+ 2>/dev/null
		echo "killed-spec:$?"
	`
	if runtime.GOOS != "windows" {
		script += `
		kill -0 $$ && echo "ext-pid-ok"
		command kill -0 $$ && echo "cmd-kill-ok"
		builtin kill -0 $$ && echo "builtin-kill-ok"
		kill -n 0 $$ && echo "kill-n-ok"
		kill -s 0 -- $$ && echo "kill-s-dashdash-ok"
		sleep 30 &
		kill -0 $$ %+ && echo "mixed-0-ok"
		kill %+
		wait %+ 2>/dev/null
		kill() { echo "fn-kill"; }
		kill -0 $$
		builtin kill -0 $$ && echo "shadow-builtin-ok"
		command kill -0 $$ && echo "shadow-command-ok"
		unset -f kill
		`
	}
	err := Run(Config{
		Args:   []string{"gosh", "-c", script},
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nstderr: %s", err, stderr.String())
	}
	want := "g1\nkilled-bg:143\nspec-0-ok\nkilled-spec:143\n"
	if runtime.GOOS != "windows" {
		want += "ext-pid-ok\ncmd-kill-ok\nbuiltin-kill-ok\nkill-n-ok\nkill-s-dashdash-ok\nmixed-0-ok\nfn-kill\nshadow-builtin-ok\nshadow-command-ok\n"
	}
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
}

func TestKillMixedExternalProcessAndJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX kill signals on Windows")
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	var stdout, stderr bytes.Buffer
	script := fmt.Sprintf(`
		sleep 30 &
		kill %d %%+
		echo "kill-rc:$?"
		wait %%+ 2>/dev/null
		echo "job-rc:$?"
	`, cmd.Process.Pid)
	err := Run(Config{
		Args:   []string{"gosh", "-c", script},
		Stdout: &stdout,
		Stderr: &stderr,
		Env:    testEnv(t),
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nstderr: %s", err, stderr.String())
	}
	if got, want := stdout.String(), "kill-rc:0\njob-rc:143\n"; got != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got, want, stderr.String())
	}
	if waitErr := cmd.Wait(); waitErr == nil {
		t.Fatal("external sleep exited cleanly; expected it to be killed")
	}
}

func TestUmaskSubshellRelaxationSyncsRedirection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no umask on Windows")
	}
	dir := t.TempDir()
	got := runDifferentialShell(t, testGoshBinary, []string{"-c", `(umask 000); umask; : > z; ls -l z | cut -c1-10`}, nil, nil, dir)
	if got.code != 0 {
		t.Fatalf("gosh failed (rc=%d): stderr=%q", got.code, got.stderr)
	}
	if want := "0000\n-rw-rw-rw-\n"; got.stdout != want {
		t.Fatalf("stdout = %q, want %q\nstderr: %s", got.stdout, want, got.stderr)
	}
}

func TestInteractiveBackgroundJobAndDynamicVars(t *testing.T) {
	var stdout, stderr bytes.Buffer
	in := strings.NewReader(strings.Join([]string{
		`echo "ver:$BASH_VERSION"`,
		`[ "$SECONDS" -lt 5 ] && echo "sec:ok"`,
		`[ -n "$HISTSIZE" ] && echo "hist:$HISTSIZE"`,
		`sleep 30 &`,
		`jobs`,
		`kill %1`,
		`wait %1 2>/dev/null; echo "bg:done:$?"`,
		`exit 0`,
	}, "\n") + "\n")
	err := Run(Config{
		Version: "1.2.3",
		Args:    []string{"gosh", "-i", "--norc"},
		Stdin:   in,
		Stdout:  &stdout,
		Stderr:  &stderr,
		Env:     testEnv(t),
	})
	if err != nil {
		t.Fatalf("interactive Run failed: %v\nstderr: %s", err, stderr.String())
	}
	got := stdout.String()
	for _, want := range []string{
		"ver:1.2.3(1)-gosh\n",
		"sec:ok\n",
		"hist:500\n",
		"[1]+  Running",
		"bg:done:143\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stdout = %q, missing %q\nstderr: %s", got, want, stderr.String())
		}
	}
}
