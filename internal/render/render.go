// Package render runs backend invocations and shapes their output to a budget.
package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yasyf/cc-context/internal/ghremote"
	"github.com/yasyf/cc-context/internal/lookpath"
)

// charsPerToken is the crude chars-per-token ratio used to estimate budgets.
const charsPerToken = 4

// waitDelay bounds how long Wait blocks after the child is gone, for a
// descendant still holding the inherited output pipes open. Matches the
// in-repo precedent (internal/web, internal/codeexec).
const waitDelay = 5 * time.Second

// runTimeout is the runaway guard on a child whose caller named no deadline of
// its own, never a policy knob: a real git push, gh round trip, or gt submit over
// a slow link is legitimately slow, so the bound only has to beat "forever".
// Tests shorten it.
var runTimeout = 10 * time.Minute

// errRunTimeout is the cancellation cause the guard cancels with, so timedOut can
// tell the guard's own expiry from a caller's deadline or a Ctrl-C.
var errRunTimeout = errors.New("render: run timeout")

var errRunStalled = errors.New("render: run stalled")

type progress struct {
	probe func() string
	stall time.Duration
}

type progressKey struct{}

// WithProgress returns ctx carrying probe for the children spawned through it:
// instead of the fixed runTimeout, such a child is killed only once probe has
// returned the same value for stall, and a kill sends SIGTERM before SIGKILL so
// the child can release its lock files.
func WithProgress(ctx context.Context, probe func() string, stall time.Duration) context.Context {
	return context.WithValue(ctx, progressKey{}, progress{probe: probe, stall: stall})
}

// slowAfter is how long a wait runs before Slow names it. Tests shorten it.
var slowAfter = 10 * time.Second

type slowKey struct{}

// WithSlowWriter returns ctx announcing its slow waits to w instead of stderr.
func WithSlowWriter(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, slowKey{}, w)
}

// Announce writes one line about a wait to the writer ctx names, stderr by
// default, so a caller blocked on ccx can see what it waits on.
func Announce(ctx context.Context, format string, args ...any) {
	w, ok := ctx.Value(slowKey{}).(io.Writer)
	if !ok {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, "ccx: "+format+"\n", args...)
}

// Slow announces what once it has waited slowAfter, naming the elapsed time,
// unless the returned stop runs first.
func Slow(ctx context.Context, what string) (stop func()) {
	start := time.Now()
	var mu sync.Mutex
	stopped := false
	t := time.AfterFunc(slowAfter, func() {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		Announce(ctx, "still waiting on %s after %s", what, time.Since(start).Round(time.Second))
	})
	return func() {
		t.Stop()
		mu.Lock()
		stopped = true
		mu.Unlock()
	}
}

func describeChild(bin string, argv []string) string {
	const limit = 120
	what := strings.Join(append([]string{bin}, argv...), " ")
	if len(what) > limit {
		return what[:snapRuneStart(what, limit)] + "…"
	}
	return what
}

// Dir is the working copy a child runs in, required by every runner.
type Dir string

// Ambient is ccx's own working directory, for a child whose answer cannot
// depend on which repository it runs in.
const Ambient Dir = ""

// newCmd is every helper's child: bounded by withRunGuard, whose expiry SIGKILLs
// the child alone and leaves waitDelay to bound a descendant that outlives it on
// the inherited pipes. The process group belongs to RunCLIProbe, not here. The
// returned context is where timedOut reads the guard back off; cancel must be
// deferred.
func newCmd(ctx context.Context, dir Dir, bin string, argv, extraEnv []string) (*exec.Cmd, context.Context, context.CancelFunc, error) {
	origin, err := originRepoEnv(ctx, dir, bin, extraEnv)
	if err != nil {
		return nil, nil, nil, err
	}
	var tap *Tap
	if meter, ok := ctx.Value(meterKey{}).(Meter); ok {
		if tap, err = meter(ctx, bin, argv, slices.Concat(origin, EnvFrom(ctx), extraEnv)); err != nil {
			return nil, nil, nil, err
		}
	}
	runCtx, cancel := withRunGuard(ctx)
	if tap != nil {
		extraEnv = slices.Concat(extraEnv, tap.Env)
		runCtx = context.WithValue(runCtx, tapKey{}, tap)
	}
	env, resolve := childEnv(ctx, dir, origin, extraEnv)
	cmd := exec.CommandContext(runCtx, resolve.Bin(bin), argv...) //nolint:gosec // bin/argv come from trusted backend translation, not user free-text
	cmd.WaitDelay = waitDelay
	cmd.Dir = string(dir)
	cmd.Env = env
	if _, ok := ctx.Value(progressKey{}).(progress); ok {
		terminateOnCancel(cmd)
	}
	stop := Slow(ctx, describeChild(bin, argv))
	done, _ := ctx.Value(childDoneKey{}).(func(context.Context, string, []string))
	return cmd, runCtx, func() {
		stop()
		cancel()
		if done != nil {
			done(ctx, bin, argv)
		}
	}, nil
}

// run runs newCmd's child, its stderr through the Tap a Meter put on runCtx.
func run(runCtx context.Context, cmd *exec.Cmd) error {
	tap, ok := runCtx.Value(tapKey{}).(*Tap)
	if !ok {
		return cmd.Run()
	}
	cmd.Stderr = tap.Stderr(cmd.Stderr)
	defer tap.Done()
	return cmd.Run()
}

// ChildEnv marks every child ccx spawns, so a shim that routes a tool back into
// ccx can tell ccx's own call from a caller's and pass it straight through.
const ChildEnv = "CCX_CHILD=1"

type childDoneKey struct{}

// WithChildDone returns ctx running done after every child spawned through it
// has finished, with its binary and arguments.
func WithChildDone(ctx context.Context, done func(ctx context.Context, bin string, argv []string)) context.Context {
	return context.WithValue(ctx, childDoneKey{}, done)
}

type meterKey struct{}

type tapKey struct{}

// Meter sees each child before it starts, with its binary, its arguments and
// the environment ccx adds to the inherited one. An error refuses the child,
// and a Tap it returns watches the child run.
type Meter func(ctx context.Context, bin string, argv, env []string) (*Tap, error)

// Tap watches one child a Meter let start: Env joins its environment, Stderr
// wraps the writer its stderr goes to, and Done runs once it exits.
type Tap struct {
	Env    []string
	Stderr func(io.Writer) io.Writer
	Done   func()
}

// WithMeter returns ctx running meter before every child spawned through it.
func WithMeter(ctx context.Context, meter Meter) context.Context {
	return context.WithValue(ctx, meterKey{}, meter)
}

type envKey struct{}

// WithEnv returns ctx carrying env for every child spawned through it, in
// exec's own "K=V" form where a later entry overrides an earlier one. It sits
// between the process environment and a call's own extraEnv, so a caller that
// names a variable for one child still outranks it. Nesting accumulates: the
// inner context's entries follow the outer's and win.
func WithEnv(ctx context.Context, env ...string) context.Context {
	return context.WithValue(ctx, envKey{}, slices.Clip(slices.Concat(EnvFrom(ctx), env)))
}

// EnvFrom returns the environment ctx carries for its children, nil when it
// carries none.
func EnvFrom(ctx context.Context) []string {
	env, _ := ctx.Value(envKey{}).([]string)
	return env
}

// Home returns the home directory of the environment ctx carries for its
// children, falling back to the process's own. It is [os.UserHomeDir] against
// the environment a child spawned through ctx would get.
func Home(ctx context.Context) (string, error) {
	if home := Getenv(ctx, "HOME"); home != "" {
		return home, nil
	}
	return os.UserHomeDir()
}

// LookPath returns the path to name on the PATH a child spawned through ctx
// resolves against, and "" when it is absent. It is [os/exec.LookPath] against
// the environment RunCLI would hand that child, rather than the process's.
func LookPath(ctx context.Context, name string) string {
	return lookpath.For(slices.Concat(os.Environ(), EnvFrom(ctx))).Find(name)
}

// Getenv returns the value key carries for work ctx drives: the environment
// ctx carries for its children outranks the process's, last entry winning as
// exec resolves it. It is what a caller reads in process when the work a child
// would have done happens inline instead.
func Getenv(ctx context.Context, key string) string {
	value := os.Getenv(key)
	for _, kv := range EnvFrom(ctx) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			value = v
		}
	}
	return value
}

// childEnv returns the environment the child is given and the environment the
// child's own binary is resolved against. They differ by one entry: GitPATH
// reorders PATH so a tool that spawns git itself reaches the same one ccx
// picked, which is the child's business and not a vote on which binary ccx
// spawns. Resolving against the reordered PATH would let the git directory
// outrank a directory the caller put first on purpose.
func childEnv(ctx context.Context, dir Dir, origin, extraEnv []string) ([]string, lookpath.Env) {
	env := os.Environ()
	if dir != Ambient {
		env = slices.DeleteFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") || strings.HasPrefix(kv, "GH_REPO=")
		})
	}
	env = slices.Concat(env, origin, EnvFrom(ctx))
	resolve := lookpath.For(slices.Concat(env, extraEnv))
	if path := resolve.GitPATH(); path != "" {
		env = append(env, "PATH="+path)
	}
	env = slices.Concat(env, extraEnv, []string{ChildEnv})
	return append(env, fetchConfig(env)...), resolve
}

// originRepoEnv names origin's GitHub repository in GH_REPO for a gh child in a
// checkout, where gh would otherwise answer for the remote it ranks first, such
// as the upstream remote gh repo clone adds for a fork's parent. A GH_REPO the
// context or the call names outranks it, and a checkout whose origin names no
// GitHub repository gets none.
func originRepoEnv(ctx context.Context, dir Dir, bin string, extraEnv []string) ([]string, error) {
	named := slices.ContainsFunc(slices.Concat(EnvFrom(ctx), extraEnv), func(kv string) bool { return strings.HasPrefix(kv, "GH_REPO=") })
	if bin != "gh" || dir == Ambient || named {
		return nil, nil
	}
	out, code, _, err := RunCLIExitCode(ctx, dir, "git", []string{"remote", "get-url", "origin"})
	if err != nil {
		return nil, fmt.Errorf("read origin for gh: %w", err)
	}
	owner, name, ok := ghremote.Repo(strings.TrimSpace(out))
	if code != 0 || !ok {
		return nil, nil
	}
	return []string{"GH_REPO=" + owner + "/" + name}, nil
}

// childFetchConfig holds for the child and every git it spawns. In a promisor
// clone a fetch dies on the commit-graph-chain.lock another worktree holds, and
// its submodule walk dies "bad object 0000…" on a ref another worktree deletes.
var childFetchConfig = [][2]string{{"fetch.writeCommitGraph", "false"}, {"fetch.recurseSubmodules", "false"}}

func fetchConfig(env []string) []string {
	n := 0
	for _, kv := range env {
		if count, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			n, _ = strconv.Atoi(count)
		}
	}
	out := make([]string, 0, 1+2*len(childFetchConfig))
	out = append(out, "GIT_CONFIG_COUNT="+strconv.Itoa(n+len(childFetchConfig)))
	for j, kv := range childFetchConfig {
		i := strconv.Itoa(n + j)
		out = append(out, "GIT_CONFIG_KEY_"+i+"="+kv[0], "GIT_CONFIG_VALUE_"+i+"="+kv[1])
	}
	return out
}

// withRunGuard bounds ctx by runTimeout only when ctx carries no deadline at all.
// An explicit caller deadline governs in either direction — a probe's tighter one
// and ship's CI watch, which legitimately outlives any default — so runTimeout is
// the bound for a caller that named none, not a ceiling over one that did.
func withRunGuard(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	p, ok := ctx.Value(progressKey{}).(progress)
	if !ok {
		return context.WithTimeoutCause(ctx, runTimeout, errRunTimeout)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	go watchProgress(runCtx, cancel, p)
	return runCtx, func() { cancel(context.Canceled) }
}

func watchProgress(ctx context.Context, cancel context.CancelCauseFunc, p progress) {
	last, since := p.probe(), time.Now()
	tick := time.NewTicker(max(p.stall/40, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if now := p.probe(); now != last {
				last, since = now, time.Now()
				continue
			}
			if time.Since(since) >= p.stall {
				cancel(errRunStalled)
				return
			}
		}
	}
}

// timedOut names runTimeout as the cause when the guard — and not a deadline the
// caller brought or a cancellation — killed the child, whose death otherwise
// surfaces as an opaque signal exit. The guard alone cancels with errRunTimeout,
// so a caller's expired deadline (context.DeadlineExceeded) can never be read as
// the guard firing. Any other failure returns nil, leaving the caller's own
// wrapping in place.
func timedOut(runCtx context.Context, bin string, err error) error {
	switch cause := context.Cause(runCtx); {
	case errors.Is(cause, errRunTimeout):
		return fmt.Errorf("%s did not finish within %s and was killed; run it by hand to see what it waits on: %w", bin, runTimeout, err)
	case errors.Is(cause, errRunStalled):
		p, _ := runCtx.Value(progressKey{}).(progress)
		return fmt.Errorf("%s made no progress for %s and was killed; run it by hand to see what it waits on: %w: %w", bin, p.stall, ErrStalled, err)
	}
	return nil
}

// ErrStalled marks a child a WithProgress guard killed for making no progress.
var ErrStalled = errors.New("stalled")

// ErrSignalled marks work stopped by a signal delivered to ccx itself.
var ErrSignalled = errors.New("signalled")

// signalError is the cancellation cause WithSignalCancel records, so a child
// that died alongside ccx can be told from one that failed on its own.
type signalError struct{ sig os.Signal }

func (e signalError) Error() string { return "ccx received " + e.sig.String() }
func (e signalError) Unwrap() error { return ErrSignalled }

// WithSignalCancel returns ctx cancelled when one of sigs arrives, recording
// the signal as the cancellation cause. It replaces [os/signal.NotifyContext]
// at ccx's root so a child killed by the same signal is reported as a casualty
// of ccx's own termination rather than a failure of its own. The first signal
// stops the relay, so a second one takes its default action.
func WithSignalCancel(ctx context.Context, sigs ...os.Signal) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sigs...)
	go func() {
		select {
		case sig := <-ch:
			signal.Stop(ch)
			cancel(signalError{sig: sig})
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(ch)
		cancel(context.Canceled)
	}
}

// signalled names ccx's own termination as the reason a child died, when a
// signal to ccx cancelled the work and the child was killed rather than
// exiting on its own. A child killed by a signal ccx did not receive is a
// failure of its own and returns nil.
func signalled(runCtx context.Context, bin string, err error) error {
	cause := context.Cause(runCtx)
	if !errors.Is(cause, ErrSignalled) || !killedBySignal(err) {
		return nil
	}
	return fmt.Errorf("%s did not fail: %w while it ran, and a wrapper that signals the whole process group — timeout(1) does — kills the child with ccx, so the exit code is the wrapper's: %w", bin, cause, err)
}

// killedBySignal reports whether the child was terminated by a signal, which
// os/exec reports as an exit code of -1.
func killedBySignal(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == -1
}

// failure wraps a child's failure with its stderr, or names the deadline when
// runTimeout is what killed it.
func failure(runCtx context.Context, bin string, err error, stderr string) error {
	if signal := signalled(runCtx, bin, err); signal != nil {
		return signal
	}
	if timeout := timedOut(runCtx, bin, err); timeout != nil {
		return timeout
	}
	return fmt.Errorf("%s: %w: %s", bin, err, strings.TrimSpace(stderr))
}

// RunCLI executes bin with argv in dir, returning its stdout. A nonzero exit
// wraps the child's stderr in the returned error.
func RunCLI(ctx context.Context, dir Dir, bin string, argv []string) (string, error) {
	return RunCLIEnv(ctx, dir, bin, argv, nil)
}

// StartDetached starts bin with argv in dir in a session of its own and
// returns without waiting on it, for cleanup that must outlive this process.
func StartDetached(ctx context.Context, dir Dir, bin string, argv []string) error {
	env, resolve := childEnv(ctx, dir, nil, nil)
	cmd := exec.Command(resolve.Bin(bin), argv...) //nolint:gosec // bin/argv come from trusted callers, not user free-text
	cmd.Dir = string(dir)
	cmd.Env = env
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}
	return cmd.Process.Release()
}

// RunCLIEnv is RunCLI with extraEnv appended to the child's environment, for a
// caller that must set an env-only variable the flag surface cannot express
// (e.g. GIT_INDEX_FILE). A "KEY=value" element overrides any inherited KEY per
// exec's last-wins rule.
func RunCLIEnv(ctx context.Context, dir Dir, bin string, argv, extraEnv []string) (string, error) {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, extraEnv)
	if err != nil {
		return "", err
	}
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err = run(runCtx, cmd); err != nil {
		return "", failure(runCtx, bin, err, stderr.String())
	}
	return stdout.String(), nil
}

// RunCLIStdin is RunCLI with stdin fed from the given bytes, for a command that
// reads its payload from stdin (e.g. git hash-object --stdin).
func RunCLIStdin(ctx context.Context, dir Dir, bin string, argv []string, stdin []byte) (string, error) {
	return RunCLIStdinEnv(ctx, dir, bin, argv, stdin, nil)
}

// RunCLIStdinEnv is RunCLIStdin with extraEnv appended to the child's
// environment, as RunCLIEnv appends it.
func RunCLIStdinEnv(ctx context.Context, dir Dir, bin string, argv []string, stdin []byte, extraEnv []string) (string, error) {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, extraEnv)
	if err != nil {
		return "", err
	}
	defer cancel()
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err = run(runCtx, cmd); err != nil {
		return "", failure(runCtx, bin, err, stderr.String())
	}
	return stdout.String(), nil
}

// RunCLIStream executes bin with argv, wiring the child's stdout and stderr to w
// as they are produced. It does not buffer output; the returned error carries the
// exit status only (any stderr already flowed to w).
func RunCLIStream(ctx context.Context, dir Dir, bin string, argv []string, w io.Writer) error {
	return RunCLIStreamEnv(ctx, dir, bin, argv, w, nil)
}

// RunCLIStreamEnv is RunCLIStream with extraEnv appended to the child's
// environment, for a streamed command that also needs an env-only variable
// (e.g. a gt verb run under GIT_INDEX_FILE).
func RunCLIStreamEnv(ctx context.Context, dir Dir, bin string, argv []string, w io.Writer, extraEnv []string) error {
	return RunCLIStreamSplitEnv(ctx, dir, bin, argv, w, w, extraEnv)
}

// RunCLIStreamSplitEnv is RunCLIStreamEnv with the child's two streams wired to
// separate writers, for a caller that must report one stream on its own. Which
// form to pass is a real choice: one writer for both makes os/exec hand the
// child a single fd, so its lines arrive in the order it wrote them but nothing
// downstream can tell which stream carried one; two writers mean two pipes and
// two copying goroutines, so the streams stay separable and their relative order
// does not survive.
func RunCLIStreamSplitEnv(ctx context.Context, dir Dir, bin string, argv []string, outW, errW io.Writer, extraEnv []string) error {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, extraEnv)
	if err != nil {
		return err
	}
	defer cancel()
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err = run(runCtx, cmd); err != nil {
		if signal := signalled(runCtx, bin, err); signal != nil {
			return signal
		}
		if timeout := timedOut(runCtx, bin, err); timeout != nil {
			return timeout
		}
		return fmt.Errorf("%s: %w", bin, err)
	}
	return nil
}

// RunCLIAllowExit is RunCLI but tolerates the listed nonzero exit codes: when the
// child exits with one of okCodes and writes nothing to stderr, its stdout is
// returned without error (the caller interprets an empty stdout — e.g. ast-grep
// `run` exits 1 with empty output on a clean no-match). A tolerated exit that
// still wrote to stderr is treated as a real failure and wrapped, as is any
// non-listed nonzero exit. The exit code is read from the process error via
// errors.As, never by string-matching.
func RunCLIAllowExit(ctx context.Context, dir Dir, bin string, argv []string, okCodes ...int) (string, error) {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, nil)
	if err != nil {
		return "", err
	}
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = run(runCtx, cmd)
	if err == nil {
		return stdout.String(), nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && tolerated(exitErr.ExitCode(), okCodes) && stderr.Len() == 0 {
		return stdout.String(), nil
	}
	return "", failure(runCtx, bin, err, stderr.String())
}

// RunCLIExitCode executes bin with argv, returning its stdout, the child's exit
// code (via errors.As, never string-matching), and its stderr, so a caller can
// branch on a command that signals through its status, like git merge-base
// --is-ancestor, and still surface the stderr on an unexpected code. A nonzero
// exit is not an error; err is non-nil only when the child could not run, or
// when runTimeout killed it.
func RunCLIExitCode(ctx context.Context, dir Dir, bin string, argv []string) (string, int, string, error) {
	return RunCLIExitCodeEnv(ctx, dir, bin, argv, nil)
}

// RunCLIExitCodeEnv is RunCLIExitCode with extraEnv appended to the child's
// environment, as RunCLIEnv appends it.
func RunCLIExitCodeEnv(ctx context.Context, dir Dir, bin string, argv, extraEnv []string) (string, int, string, error) {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, extraEnv)
	if err != nil {
		return "", 0, "", err
	}
	defer cancel()
	return runCLIExitCode(runCtx, cmd, bin)
}

// RunCLIExitCodeWithoutEnv removes named variables from this child alone after directory and context overrides.
func RunCLIExitCodeWithoutEnv(ctx context.Context, dir Dir, bin string, argv, withoutEnv []string) (string, int, string, error) {
	cmd, runCtx, cancel := newCmd(ctx, dir, bin, argv, nil)
	defer cancel()
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(withoutEnv, key)
	})
	return runCLIExitCode(runCtx, cmd, bin)
}

func runCLIExitCode(runCtx context.Context, cmd *exec.Cmd, bin string) (string, int, string, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = run(runCtx, cmd)
	if err == nil {
		return stdout.String(), 0, stderr.String(), nil
	}
	if signal := signalled(runCtx, bin, err); signal != nil {
		return "", 0, "", signal
	}
	if timeout := timedOut(runCtx, bin, err); timeout != nil {
		return "", 0, "", timeout
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), exitErr.ExitCode(), stderr.String(), nil
	}
	return "", 0, "", fmt.Errorf("%s: %w: %s", bin, err, strings.TrimSpace(stderr.String()))
}

// BoundChild bounds cmd without a process group: cancellation kills the direct
// child alone, never a descendant, and Wait gives up on pipes a descendant
// still holds waitDelay after the child is gone.
func BoundChild(cmd *exec.Cmd) {
	cmd.WaitDelay = waitDelay
}

// RunCLIProbe is RunCLIExitCode for a probe under a tight deadline: the child
// leads its own process group and cancellation SIGKILLs the group, so a
// grandchild cannot outlive the deadline holding the output pipes open. Only a
// probe earns that, because a group is not a session: a member that opens
// /dev/tty for git's or ssh's prompt is stopped by SIGTTIN while the terminal's
// keystrokes still go to ccx's group, so it hangs until the guard kills it. A
// probe is non-interactive by construction and never prompts; a push may.
// Whatever the child managed to write is returned even when it was killed, so the
// caller can still read a reason off a partial answer.
func RunCLIProbe(ctx context.Context, dir Dir, bin string, argv []string) (string, int, string, error) {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, nil)
	if err != nil {
		return "", 0, "", err
	}
	defer cancel()
	configureProbeCommand(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = run(runCtx, cmd)
	if err == nil {
		return stdout.String(), 0, stderr.String(), nil
	}
	if signal := signalled(runCtx, bin, err); signal != nil {
		return stdout.String(), 0, stderr.String(), signal
	}
	if timeout := timedOut(runCtx, bin, err); timeout != nil {
		return stdout.String(), 0, stderr.String(), timeout
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), exitErr.ExitCode(), stderr.String(), nil
	}
	return stdout.String(), 0, stderr.String(), fmt.Errorf("%s: %w: %s", bin, err, strings.TrimSpace(stderr.String()))
}

// RunCLIKeepStderr is RunCLI but also returns the child's stderr on success, for
// a command that warns on stderr while exiting 0 (git rebase --autostash warns
// that an autostash pop "resulted in conflicts" and exits 0). A nonzero exit wraps
// the child's stderr in the returned error as RunCLI does.
func RunCLIKeepStderr(ctx context.Context, dir Dir, bin string, argv []string) (stdout, stderr string, err error) {
	cmd, runCtx, cancel, err := newCmd(ctx, dir, bin, argv, nil)
	if err != nil {
		return "", "", err
	}
	defer cancel()
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err = run(runCtx, cmd); err != nil {
		return "", "", failure(runCtx, bin, err, errBuf.String())
	}
	return outBuf.String(), errBuf.String(), nil
}

// tolerated reports whether code is one of the allowed exit codes.
func tolerated(code int, okCodes []int) bool {
	for _, ok := range okCodes {
		if code == ok {
			return true
		}
	}
	return false
}

// BudgetBytes is the output size budgetTokens covers, at Cap's estimate.
func BudgetBytes(budgetTokens int) int {
	return budgetTokens * charsPerToken
}

// ANSIRE matches terminal escape sequences (CSI colour and cursor moves, OSC
// titles and links, and short charset escapes).
var ANSIRE = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[ -/]*[0-~]`)

// SanitizeBody strips terminal escape sequences and C0 control characters
// besides newline and tab from body.
func SanitizeBody(body string) string {
	body = ANSIRE.ReplaceAllString(body, "")
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, body)
}

// Plural returns one when n is 1 and many otherwise.
func Plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Cap trims s to budgetTokens (estimated as len/4). When it trims, it cuts at a
// line boundary and appends an explicit footer naming the omitted volume; it
// never silently truncates. A non-positive budget returns s unchanged.
func Cap(s string, budgetTokens int) string {
	kept, omitted, trimmed := capTrim(s, budgetTokens)
	if !trimmed {
		return kept
	}
	omittedLines := strings.Count(strings.Trim(omitted, "\n"), "\n") + 1
	omittedTokens := len(omitted) / charsPerToken

	return fmt.Sprintf(
		"%s\n… +%d lines, ~%d tokens omitted — re-run with a larger --budget\n",
		kept, omittedLines, omittedTokens,
	)
}

// CapTail is Cap for a log, whose last lines say why it failed: it keeps the end
// of s, cut at a line boundary, and leads with the footer naming what it omitted.
// A non-positive budget returns s unchanged.
func CapTail(s string, budgetTokens int) string {
	body := strings.TrimRight(s, "\n")
	limit := budgetTokens * charsPerToken
	if budgetTokens <= 0 || limit/charsPerToken != budgetTokens || len(body) <= limit {
		return s
	}
	cut := snapRuneStart(body, len(body)-limit)
	if line := strings.IndexByte(body[cut:], '\n'); line >= 0 {
		cut += line + 1
	}
	omitted := body[:cut]

	return fmt.Sprintf(
		"… +%d lines, ~%d tokens omitted above — re-run with a larger --budget\n%s\n",
		strings.Count(strings.Trim(omitted, "\n"), "\n")+1, len(omitted)/charsPerToken, body[cut:],
	)
}

// CapContinuation serves a fixed-stride page of span for a paged web read: the
// byte window [offset*charsPerToken, (offset+budget)*charsPerToken), each bound
// snapped backward to a UTF-8 rune start so page N's end equals page N+1's start
// and consecutive pages join exactly. A window that stops short of span's end
// appends a footer naming the next --offset (offset+budget); a non-positive budget
// or a window reaching the end serves to span's end with no footer. An empty span
// serves empty; otherwise offset must be a valid page start
// (offset*charsPerToken < len(span)), which serveSpan enforces.
func CapContinuation(span string, offset, budget int) string {
	if span == "" {
		return span
	}
	startRaw := offset * charsPerToken
	start := snapRuneStart(span, startRaw)
	// Divide, don't multiply: budget can be MaxInt and budget*charsPerToken overflow.
	if budget <= 0 || budget > (len(span)-startRaw-1)/charsPerToken {
		return span[start:]
	}
	end := snapRuneStart(span, startRaw+budget*charsPerToken)
	remainder := span[end:]
	omittedLines := strings.Count(remainder, "\n")
	if !strings.HasSuffix(remainder, "\n") {
		omittedLines++ // count the unterminated final line
	}
	omittedTokens := len(remainder) / charsPerToken
	next := offset + budget

	return fmt.Sprintf(
		"%s\n… +%d lines, ~%d tokens omitted — re-run with --offset %d to continue, or a larger --budget\n",
		span[start:end], omittedLines, omittedTokens, next,
	)
}

// snapRuneStart moves i backward to the first byte of the UTF-8 rune it lands in so
// a stride boundary never splits a multi-byte rune, bounding the walk-back to
// utf8.UTFMax-1 bytes so a run of malformed continuation bytes cannot drag the cut
// arbitrarily far — beyond the bound, i is returned unchanged and invalid UTF-8 is
// split as-is. A pure function of (s, i): page N's snapped end equals page N+1's
// snapped start, so consecutive pages still join exactly. i must index into s.
func snapRuneStart(s string, i int) int {
	for j := i; j >= 0 && i-j < utf8.UTFMax; j-- {
		if utf8.RuneStart(s[j]) {
			return j
		}
	}
	return i
}

// capTrim splits s at the last line boundary within budgetTokens, returning the
// kept prefix, the omitted suffix, and whether a trim was needed. A non-positive
// budget or an s already within budget returns s whole with trimmed false.
func capTrim(s string, budgetTokens int) (kept, omitted string, trimmed bool) {
	if budgetTokens <= 0 {
		return s, "", false
	}
	limit := budgetTokens * charsPerToken
	// Guard the multiply: a math.MaxInt64 budget wraps negative, so an overflow (or
	// any budget wide enough to hold s) keeps everything uncut.
	if limit/charsPerToken != budgetTokens || len(s) <= limit {
		return s, "", false
	}
	cut := strings.LastIndexByte(s[:limit], '\n')
	if cut < 0 {
		cut = snapRuneStart(s, limit)
	}
	return s[:cut], s[cut:], true
}
