package render

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yasyf/cc-context/internal/execstub"
)

func TestRunCLIStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to script output")
	}
	tests := []struct {
		name    string
		script  string // sh -c body
		want    string // combined stdout+stderr written to w
		wantErr bool
	}{
		{
			"stdout and stderr both flow to w",
			"printf out; printf err 1>&2",
			"outerr",
			false,
		},
		{
			"nonzero exit is reported, output already streamed",
			"printf partial; exit 3",
			"partial",
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var w bytes.Buffer
			err := RunCLIStream(context.Background(), Ambient, "/bin/sh", []string{"-c", tt.script}, &w)
			if (err != nil) != tt.wantErr {
				t.Fatalf("RunCLIStream err = %v, wantErr %v", err, tt.wantErr)
			}
			if w.String() != tt.want {
				t.Errorf("streamed output = %q, want %q", w.String(), tt.want)
			}
		})
	}
}

// TestRunCLIRunTimeout drives the runaway guard through runTimeout in
// milliseconds: a child that would block for 30s must come back killed and named
// as the deadline, not as an opaque signal exit; a caller's own deadline wins in
// either direction — a tighter one is never misreported as the guard firing, and
// a longer one lets the child run past runTimeout, which is the whole point of
// ship's CI watch outliving any default bound.
func TestRunCLIRunTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to block")
	}
	tests := []struct {
		name    string
		timeout time.Duration
		parent  time.Duration // caller's own deadline; 0 leaves it unbounded
		script  string        // sh -c body
		wantOut string        // stdout of a child the bound let finish; "" expects a failure
		want    string        // substring the error must carry
		wantNot string        // substring the error must not carry
	}{
		{
			name:    "a blocked child is killed and reported as the deadline",
			timeout: 50 * time.Millisecond,
			script:  "sleep 30",
			want:    "/bin/sh did not finish within 50ms and was killed",
		},
		{
			name:    "a caller's tighter deadline wins and is not read as the guard",
			timeout: time.Minute,
			parent:  50 * time.Millisecond,
			script:  "sleep 30",
			wantNot: "did not finish within",
		},
		{
			name:    "a caller's longer deadline wins and the child outlives runTimeout",
			timeout: 50 * time.Millisecond,
			parent:  30 * time.Second,
			script:  "sleep 1; printf concluded",
			wantOut: "concluded",
		},
		{
			name:    "a real failure still wraps the child's stderr",
			timeout: time.Minute,
			script:  "echo boom 1>&2; exit 3",
			want:    "boom",
			wantNot: "did not finish within",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restore := runTimeout
			runTimeout = tt.timeout
			t.Cleanup(func() { runTimeout = restore })

			ctx := context.Background()
			if tt.parent > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.parent)
				defer cancel()
			}

			start := time.Now()
			out, err := RunCLI(ctx, Ambient, "/bin/sh", []string{"-c", tt.script})
			elapsed := time.Since(start)
			if tt.wantOut != "" {
				if err != nil {
					t.Fatalf("RunCLI err = %v, want the caller's %s deadline to let the child finish", err, tt.parent)
				}
				if out != tt.wantOut {
					t.Errorf("RunCLI = %q, want %q", out, tt.wantOut)
				}
				return
			}
			if err == nil {
				t.Fatalf("RunCLI = %q, want a failure", out)
			}
			if elapsed > 10*time.Second {
				t.Errorf("RunCLI returned after %s; the child outlived its bound", elapsed)
			}
			if tt.want != "" && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("RunCLI err = %v, want it to carry %q", err, tt.want)
			}
			if tt.wantNot != "" && strings.Contains(err.Error(), tt.wantNot) {
				t.Errorf("RunCLI err = %v, want it not to carry %q", err, tt.wantNot)
			}
		})
	}
}

func TestRunCLIAllowExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to script exit codes")
	}
	tests := []struct {
		name    string
		script  string // sh -c body
		okCodes []int
		want    string
		wantErr bool
	}{
		{
			"exit 0 returns stdout",
			"printf hello",
			[]int{1},
			"hello",
			false,
		},
		{
			"tolerated exit 1, empty stderr → stdout (ast-grep clean no-match)",
			"exit 1",
			[]int{1},
			"",
			false,
		},
		{
			"tolerated exit 1 with stdout returns it",
			"printf 'match'; exit 1",
			[]int{1},
			"match",
			false,
		},
		{
			"tolerated exit 1 WITH stderr → error (real failure)",
			"echo boom 1>&2; exit 1",
			[]int{1},
			"",
			true,
		},
		{
			"non-listed nonzero exit → error",
			"echo usage 1>&2; exit 2",
			[]int{1},
			"",
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RunCLIAllowExit(context.Background(), Ambient, "/bin/sh", []string{"-c", tt.script}, tt.okCodes...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("RunCLIAllowExit err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("RunCLIAllowExit = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunCLIEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to read env")
	}
	tests := []struct {
		name     string
		script   string
		extraEnv []string
		want     string
		wantErr  bool
	}{
		{"extra var reaches the child", `printf '%s' "$CCX_TEST_VAR"`, []string{"CCX_TEST_VAR=idxfile"}, "idxfile", false},
		{"last value wins over an inherited one", `printf '%s' "$PATH_TEST"`, []string{"PATH_TEST=a", "PATH_TEST=b"}, "b", false},
		{"os.Environ is still inherited", `printf '%s' "${HOME:+has-home}"`, nil, "has-home", false},
		{"nonzero exit wraps stderr", "echo boom 1>&2; exit 1", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RunCLIEnv(context.Background(), Ambient, "/bin/sh", []string{"-c", tt.script}, tt.extraEnv)
			if (err != nil) != tt.wantErr {
				t.Fatalf("RunCLIEnv err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("RunCLIEnv = %q, want %q", got, tt.want)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "boom") {
				t.Errorf("RunCLIEnv err = %v, want it to carry the child stderr", err)
			}
		})
	}
}

func TestWithEnvReachesTheChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to read env")
	}
	tests := []struct {
		name     string
		ctx      func() context.Context
		extraEnv []string
		want     string
	}{
		{
			"a context variable reaches the child",
			func() context.Context { return WithEnv(context.Background(), "CCX_TEST_VAR=ctx") },
			nil,
			"ctx",
		},
		{
			"a context variable overrides the inherited one",
			func() context.Context { return WithEnv(context.Background(), "HOME=/ctx-home") },
			nil,
			"/ctx-home",
		},
		{
			"extraEnv outranks the context",
			func() context.Context { return WithEnv(context.Background(), "CCX_TEST_VAR=ctx") },
			[]string{"CCX_TEST_VAR=call"},
			"call",
		},
		{
			"nesting accumulates, inner last",
			func() context.Context {
				return WithEnv(WithEnv(context.Background(), "CCX_TEST_VAR=outer"), "CCX_TEST_VAR=inner")
			},
			nil,
			"inner",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := `printf '%s' "${CCX_TEST_VAR:-$HOME}"`
			got, err := RunCLIEnv(tt.ctx(), Ambient, "/bin/sh", []string{"-c", script}, tt.extraEnv)
			if err != nil {
				t.Fatalf("RunCLIEnv: %v", err)
			}
			if got != tt.want {
				t.Errorf("RunCLIEnv = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWithEnvSiblingsDoNotAlias(t *testing.T) {
	t.Parallel()
	seed := make([]string, 0, 33)
	seed = append(seed, "CCX_TEST_SIBLING_ENV=")
	for range 32 {
		base := WithEnv(t.Context(), seed...)
		a := WithEnv(base, "CCX_TEST_SIBLING_ENV=a")
		b := WithEnv(base, "CCX_TEST_SIBLING_ENV=b")
		if got := Getenv(a, "CCX_TEST_SIBLING_ENV"); got != "a" {
			t.Fatalf("len=%d: Getenv(a) = %q, want a", len(seed), got)
		}
		if got := Getenv(b, "CCX_TEST_SIBLING_ENV"); got != "b" {
			t.Fatalf("len=%d: Getenv(b) = %q, want b", len(seed), got)
		}
		if got := Getenv(base, "CCX_TEST_SIBLING_ENV"); got != "" {
			t.Fatalf("len=%d: Getenv(base) = %q, want empty", len(seed), got)
		}
		seed = append(seed, "CCX_TEST_PAD=1")
	}
}

func TestChildTurnsOffCommitGraphWritesAndSubmoduleFetches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to read env")
	}
	script := `printf '%s %s=%s %s=%s %s=%s' "$GIT_CONFIG_COUNT" "$GIT_CONFIG_KEY_0" "$GIT_CONFIG_VALUE_0" "$GIT_CONFIG_KEY_1" "$GIT_CONFIG_VALUE_1" "$GIT_CONFIG_KEY_2" "$GIT_CONFIG_VALUE_2"`
	for _, tt := range []struct {
		name     string
		extraEnv []string
		want     string
	}{
		{"alone", []string{"GIT_CONFIG_COUNT="}, "2 fetch.writeCommitGraph=false fetch.recurseSubmodules=false ="},
		{"after the caller's entries", []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.abbrev", "GIT_CONFIG_VALUE_0=12"}, "3 core.abbrev=12 fetch.writeCommitGraph=false fetch.recurseSubmodules=false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RunCLIEnv(context.Background(), Ambient, "/bin/sh", []string{"-c", script}, tt.extraEnv)
			if err != nil {
				t.Fatalf("RunCLIEnv: %v", err)
			}
			if got != tt.want {
				t.Errorf("child config = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestWithEnvPATHResolvesTheChildsGit proves the resolution reads the context's
// PATH rather than the process's: a fake git reachable only through the context
// is the one spawned, which is what lets a test hand each child its own tools
// without replacing the environment every other test in the binary shares.
func TestWithEnvPATHResolvesTheChildsGit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := filepath.Join(dir, "git")
	execstub.Write(t, want, "#!/bin/sh\n")
	ctx := WithEnv(context.Background(), "PATH="+dir)
	cmd, _, cancel, err := newCmd(ctx, Ambient, "git", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if cmd.Path != want {
		t.Fatalf("spawned %q, want the context's git %q", cmd.Path, want)
	}
}

// TestWithEnvPATHResolvesEveryBinary covers the tools that have no stub to
// route around. exec.Command searches the process's PATH and never the one on
// cmd.Env, so a bare name handed to it ignores the context outright — the
// resolution has to happen before the child is built, for jj and gt as much as
// for git.
func TestWithEnvPATHResolvesEveryBinary(t *testing.T) {
	t.Parallel()
	for _, bin := range []string{"jj", "gt", "gh"} {
		t.Run(bin, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			want := filepath.Join(dir, bin)
			execstub.Write(t, want, "#!/bin/sh\n")
			ctx := WithEnv(context.Background(), "PATH="+dir)
			cmd, _, cancel, err := newCmd(ctx, Ambient, bin, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			if cmd.Path != want {
				t.Fatalf("spawned %q, want the context's %s %q", cmd.Path, bin, want)
			}
		})
	}
}

func TestAMeterSeesEachChildBeforeItRunsTapsItAndRefusesTheOnesItFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to log the child's arguments")
	}
	t.Parallel()
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	execstub.Write(t, filepath.Join(dir, "gh"), "#!/bin/sh\necho \"$@ $TAPPED\" >> "+ran+"\necho said >&2\n")
	refusal := errors.New("ledger refused")
	var metered [][]string
	var heard strings.Builder
	done := 0
	meter := func(_ context.Context, bin string, argv, env []string) (*Tap, error) {
		metered = append(metered, append([]string{bin}, append(argv, env...)...))
		if argv[0] == "refused" {
			return nil, refusal
		}
		return &Tap{
			Env:    []string{"TAPPED=yes"},
			Stderr: func(w io.Writer) io.Writer { return io.MultiWriter(w, &heard) },
			Done:   func() { done++ },
		}, nil
	}
	ctx := WithEnv(WithMeter(context.Background(), meter), "PATH="+dir)

	if _, err := RunCLIEnv(ctx, Ambient, "gh", []string{"api", "user"}, []string{"GH_TOKEN=app"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := RunCLIProbe(ctx, Ambient, "gh", []string{"refused"}); !errors.Is(err, refusal) {
		t.Fatalf("refused child err = %v, want the meter's refusal", err)
	}

	want := [][]string{{"gh", "api", "user", "PATH=" + dir, "GH_TOKEN=app"}, {"gh", "refused", "PATH=" + dir}}
	if !slices.EqualFunc(metered, want, slices.Equal) {
		t.Errorf("metered %q, want %q", metered, want)
	}
	if log, err := os.ReadFile(ran); err != nil || string(log) != "api user yes\n" {
		t.Errorf("children ran %q (%v), want only the metered api user, under its tap's env", log, err)
	}
	if heard.String() != "said\n" || done != 1 {
		t.Errorf("tap heard %q and was done %d times, want the child's stderr and once", heard.String(), done)
	}
}

func TestRunCLIStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to echo stdin")
	}
	tests := []struct {
		name    string
		script  string
		stdin   []byte
		want    string
		wantErr bool
	}{
		{"stdin is fed to the child", "cat", []byte("selected\ncontent\n"), "selected\ncontent\n", false},
		{"empty stdin", "cat", nil, "", false},
		{"child that ignores stdin still succeeds", "printf oid", []byte("ignored payload"), "oid", false},
		{"nonzero exit wraps stderr", "echo boom 1>&2; exit 1", []byte("x"), "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RunCLIStdin(context.Background(), Ambient, "/bin/sh", []string{"-c", tt.script}, tt.stdin)
			if (err != nil) != tt.wantErr {
				t.Fatalf("RunCLIStdin err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("RunCLIStdin = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCap(t *testing.T) {
	tests := []struct {
		id     string
		s      string
		budget int
		want   string
	}{
		{
			id:     "non-positive budget returns input unchanged",
			s:      "line one\nline two\nline three\n",
			budget: 0,
			want:   "line one\nline two\nline three\n",
		},
		{
			id:     "negative budget returns input unchanged",
			s:      "anything at all here",
			budget: -10,
			want:   "anything at all here",
		},
		{
			id:     "under budget passes through",
			s:      "short\n",
			budget: 100,
			want:   "short\n",
		},
		{
			id:     "exactly at budget passes through",
			s:      "abcd",
			budget: 1, // limit = 1*4 = 4 == len
			want:   "abcd",
		},
		{
			// No newline to cut at, so the fallback cut (limit=8) must snap back
			// to the rune boundary at byte 6, not split the third 世 mid-rune.
			id:     "no newline snaps the cut to a rune boundary",
			s:      "世世世世世",
			budget: 2,
			want:   "世世\n… +1 lines, ~2 tokens omitted — re-run with a larger --budget\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			got := Cap(tt.s, tt.budget)
			if got != tt.want {
				t.Errorf("Cap(%q, %d) = %q, want %q", tt.s, tt.budget, got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Cap(%q, %d) = %q, not valid UTF-8", tt.s, tt.budget, got)
			}
		})
	}
}

func TestCapOverflowCutsAtLineBoundary(t *testing.T) {
	// Six 8-char lines (incl. newline) = 48 chars. budget 4 => limit 16 chars,
	// which lands mid-third-line; the cut must back up to the last newline so
	// only whole lines are kept.
	s := "1234567\n2234567\n3234567\n4234567\n5234567\n6234567\n"
	got := Cap(s, 4)

	if !strings.HasPrefix(got, "1234567\n2234567\n") {
		t.Fatalf("kept prefix not on a line boundary: %q", got)
	}
	if strings.Contains(got, "3234567") {
		t.Errorf("partial line leaked past the cut: %q", got)
	}
	if !strings.Contains(got, "omitted — re-run with a larger --budget") {
		t.Errorf("missing explicit footer: %q", got)
	}
}

func TestCapFooterText(t *testing.T) {
	// Limit lands mid-line so the cut backs up to after "aaaa\n" (5 chars),
	// keeping exactly the first line and omitting the remaining four.
	s := "aaaa\nbbbb\ncccc\ndddd\neeee\n"
	got := Cap(s, 2) // limit = 8 chars

	want := "aaaa\n… +4 lines, ~5 tokens omitted — re-run with a larger --budget\n"
	if got != want {
		t.Errorf("Cap footer\n got = %q\nwant = %q", got, want)
	}
}

func TestCapTail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		in     string
		budget int
		want   string
	}{
		{name: "no budget keeps everything", in: "a\nb\n", budget: 0, want: "a\nb\n"},
		{name: "within budget keeps everything", in: "a\nb\n", budget: 10, want: "a\nb\n"},
		{name: "trailing newlines do not count", in: "abcd\n\n\n\n\n\n", budget: 1, want: "abcd\n\n\n\n\n\n"},
		{
			name:   "keeps whole last lines",
			in:     "first line\nsecond line\nend\n",
			budget: 1,
			want:   "… +2 lines, ~5 tokens omitted above — re-run with a larger --budget\nend\n",
		},
		{
			name:   "a last line longer than the budget is cut on a rune",
			in:     "aaaa\nbbbbbbécde",
			budget: 1,
			want:   "… +2 lines, ~2 tokens omitted above — re-run with a larger --budget\nécde\n",
		},
		{name: "an overflowing budget keeps everything", in: "a\nb\n", budget: math.MaxInt64, want: "a\nb\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := CapTail(tt.in, tt.budget); got != tt.want {
				t.Errorf("CapTail(%q, %d) = %q, want %q", tt.in, tt.budget, got, tt.want)
			}
		})
	}
}

func TestCapContinuation(t *testing.T) {
	tests := []struct {
		id     string
		span   string
		offset int
		budget int
		want   string
	}{
		{
			id:     "empty span serves empty", // empty HTTP 200 markdown body + full read
			span:   "",
			offset: 0,
			budget: 5,
			want:   "",
		},
		{
			id:     "non-positive budget serves from the offset to the end uncapped",
			span:   "abcdefgh",
			offset: 1, // startRaw 4, rune-aligned
			budget: 0,
			want:   "efgh",
		},
		{
			id:     "window reaching the end passes through from the offset",
			span:   "short\n",
			offset: 0,
			budget: 100,
			want:   "short\n",
		},
		{
			id:     "over budget from offset 0 names offset+budget as the next offset",
			span:   "aaaa\nbbbb\ncccc\ndddd\neeee\n",
			offset: 0,
			budget: 2, // window [0,8); snapped end 8 lands on a rune start
			want:   "aaaa\nbbb\n… +4 lines, ~4 tokens omitted — re-run with --offset 2 to continue, or a larger --budget\n",
		},
		{
			id:     "next offset is offset+budget regardless of the requested offset",
			span:   "aaaa\nbbbb\ncccc\ndddd\neeee\n",
			offset: 1,
			budget: 2, // window [4,12); serves span[4:12]
			want:   "\nbbbb\ncc\n… +3 lines, ~3 tokens omitted — re-run with --offset 3 to continue, or a larger --budget\n",
		},
		{
			id:     "boundary snaps backward off a multi-byte rune so it is never split",
			span:   "ab😀cd", // emoji occupies bytes 2..5; window [0,4) lands mid-rune
			offset: 0,
			budget: 1,
			// remainder "😀cd" has no trailing newline, so its unterminated line counts.
			want: "ab\n… +1 lines, ~1 tokens omitted — re-run with --offset 1 to continue, or a larger --budget\n",
		},
		{
			id:     "unterminated final line is counted in the footer",
			span:   "abcdef", // window [0,4) keeps "abcd"; remainder "ef" has no newline
			offset: 0,
			budget: 1,
			want:   "abcd\n… +1 lines, ~0 tokens omitted — re-run with --offset 1 to continue, or a larger --budget\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			if got := CapContinuation(tt.span, tt.offset, tt.budget); got != tt.want {
				t.Errorf("CapContinuation(%q, %d, %d)\n got = %q\nwant = %q", tt.span, tt.offset, tt.budget, got, tt.want)
			}
		})
	}
}

// contFooterRe matches a whole continuation footer so a paged read's served content
// can be recovered by stripping it (an unfootered final page is left unchanged).
var contFooterRe = regexp.MustCompile(`\n… \+\d+ lines, ~\d+ tokens omitted — re-run with --offset \d+ to continue, or a larger --budget\n\z`)

// TestCapContinuationInvalidUTF8Bounded drives an adversarial run of bare UTF-8
// continuation bytes: an unbounded backward snap to the nearest rune start would
// collapse whole windows to empty pages then dump one giant page. The bounded
// walk-back caps every page's content at budget*charsPerToken+utf8.UTFMax-1 bytes,
// keeps paging monotonic and terminating, and still joins back to the exact span.
func TestCapContinuationInvalidUTF8Bounded(t *testing.T) {
	const budget = 1
	const maxContent = budget*charsPerToken + utf8.UTFMax - 1
	span := "A" + strings.Repeat("\x80", 64) + "Z"

	var sb strings.Builder
	offset := 0
	for i := 0; ; i++ {
		if i > 1000 {
			t.Fatalf("paging did not terminate within 1000 pages")
		}
		out := CapContinuation(span, offset, budget)
		content := contFooterRe.ReplaceAllString(out, "")
		if len(content) > maxContent {
			t.Fatalf("page at offset %d served %d bytes, want <= %d:\n%q", offset, len(content), maxContent, content)
		}
		sb.WriteString(content)
		if content == out { // nothing stripped: the final, unfootered page
			break
		}
		offset += budget // the footer names offset+budget as the next offset
	}
	if got := sb.String(); got != span {
		t.Errorf("reconstruction mismatch:\n got = %q\nwant = %q", got, span)
	}
}

func TestCapNoNewlineFallsBackToHardCut(t *testing.T) {
	// No newline before the limit: LastIndexByte returns -1, so the cut falls
	// back to the raw char limit and the footer still appends.
	s := "abcdefghijklmnop" // 16 chars, no newlines
	got := Cap(s, 2)        // limit = 8 chars

	if !strings.HasPrefix(got, "abcdefgh") {
		t.Fatalf("hard cut prefix wrong: %q", got)
	}
	if !strings.Contains(got, "omitted — re-run with a larger --budget") {
		t.Errorf("missing footer on hard cut: %q", got)
	}
}

func TestPinnedRunDropsRepoLocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to read the environment")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	t.Setenv("GIT_DIR", "/tmp/wrong/.git")
	t.Setenv("GIT_WORK_TREE", "/tmp/wrong")
	t.Setenv("GIT_INDEX_FILE", "/tmp/wrong/index")
	t.Setenv("GH_REPO", "wrong/repo")

	script := `printf 'GIT_DIR=%s GIT_WORK_TREE=%s GIT_INDEX_FILE=%s GH_REPO=%s cwd=%s' "${GIT_DIR-<unset>}" "${GIT_WORK_TREE-<unset>}" "${GIT_INDEX_FILE-<unset>}" "${GH_REPO-<unset>}" "$(pwd)"`
	got, err := RunCLI(context.Background(), Dir(dir), "/bin/sh", []string{"-c", script})
	if err != nil {
		t.Fatalf("RunCLI err = %v", err)
	}
	want := "GIT_DIR=<unset> GIT_WORK_TREE=<unset> GIT_INDEX_FILE=/tmp/wrong/index GH_REPO=<unset> cwd=" + dir
	if got != want {
		t.Errorf("pinned child env = %q, want %q", got, want)
	}

	got, err = RunCLI(context.Background(), Ambient, "/bin/sh", []string{"-c", script})
	if err != nil {
		t.Fatalf("RunCLI err = %v", err)
	}
	if !strings.HasPrefix(got, "GIT_DIR=/tmp/wrong/.git GIT_WORK_TREE=/tmp/wrong GIT_INDEX_FILE=/tmp/wrong/index GH_REPO=wrong/repo ") {
		t.Errorf("ambient child env = %q, want the inherited GIT_DIR, GIT_WORK_TREE, and GH_REPO", got)
	}
}

func TestGHChildNamesOriginsRepository(t *testing.T) {
	git := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		if _, err := RunCLI(context.Background(), Dir(dir), "git", args); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	forkClone := func(t *testing.T, origin string) Dir {
		t.Helper()
		dir := t.TempDir()
		git(t, dir, "init", "-q")
		git(t, dir, "remote", "add", "origin", origin)
		git(t, dir, "remote", "add", "upstream", "https://github.com/benbjohnson/litestream.git")
		git(t, dir, "config", "remote.upstream.gh-resolved", "base")
		return Dir(dir)
	}
	t.Setenv("GH_REPO", "wrong/repo")
	fork := forkClone(t, "git@github.com:Forge-AI/litestream.git")
	for _, tt := range []struct {
		name     string
		ctx      context.Context
		dir      Dir
		bin      string
		extraEnv []string
		want     string
	}{
		{name: "gh in a fork's clone names origin", dir: fork, bin: "gh", want: "Forge-AI/litestream"},
		{name: "the context's GH_REPO outranks origin", ctx: WithEnv(context.Background(), "GH_REPO=benbjohnson/litestream"), dir: fork, bin: "gh", want: "benbjohnson/litestream"},
		{name: "the call's GH_REPO outranks origin", dir: fork, bin: "gh", extraEnv: []string{"GH_REPO=yasyf/litestream"}, want: "yasyf/litestream"},
		{name: "an origin on disk names none", dir: forkClone(t, t.TempDir()), bin: "gh"},
		{name: "git is not pinned", dir: fork, bin: "git"},
		{name: "an ambient gh keeps the process's", dir: Ambient, bin: "gh", want: "wrong/repo"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			cmd, _, cancel, err := newCmd(ctx, tt.dir, tt.bin, nil, tt.extraEnv)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			got := ""
			for _, kv := range cmd.Env {
				if repo, ok := strings.CutPrefix(kv, "GH_REPO="); ok {
					got = repo
				}
			}
			if got != tt.want {
				t.Errorf("child GH_REPO = %q, want %q", got, tt.want)
			}
		})
	}
}

type blockingSlowWriter struct {
	entered chan struct{}
	release chan struct{}
	writes  atomic.Int32
}

func (w *blockingSlowWriter) Write(p []byte) (int, error) {
	if w.writes.Add(1) == 1 {
		close(w.entered)
		<-w.release
	}
	return len(p), nil
}

func TestSlowStopWaitsForInFlightAnnounce(t *testing.T) {
	restore := slowAfter
	slowAfter = 5 * time.Millisecond
	t.Cleanup(func() { slowAfter = restore })

	w := &blockingSlowWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	ctx := WithSlowWriter(t.Context(), w)
	stop := Slow(ctx, "slow-op")

	select {
	case <-w.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Slow callback never fired")
	}

	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
		t.Fatal("stop returned while Announce was still in flight")
	case <-time.After(30 * time.Millisecond):
	}

	close(w.release)

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not return after Announce finished")
	}

	if got := w.writes.Load(); got != 1 {
		t.Fatalf("writes = %d, want 1", got)
	}

	var late atomic.Int32
	slowAfter = 10 * time.Millisecond
	stopEarly := Slow(WithSlowWriter(t.Context(), writerFunc(func(p []byte) (int, error) {
		late.Add(1)
		return len(p), nil
	})), "early-op")
	stopEarly()
	time.Sleep(30 * time.Millisecond)
	if got := late.Load(); got != 0 {
		t.Fatalf("writes after early stop = %d, want 0", got)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
