package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yasyf/cc-context/internal/cache"
	"github.com/yasyf/cc-context/internal/gtmeta"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
)

// gtSchema is the on-disk format version of the cached reachability verdict;
// a mismatch reads as a miss.
const gtSchema = 3

// gtReachableTTL through gtUnknownTTL bound how long a cached reachability
// verdict is served. They are deliberately asymmetric: a stale positive fails
// loudly at gt submit, while a stale negative silently costs the gt lane, and
// someone who has just run gt init should not wait a day for it back. Unknown
// is shortest by an order of magnitude — it is the one verdict nobody could
// confirm, so it is worth re-asking as soon as the answer might have changed.
const (
	gtReachableTTL   = 24 * time.Hour
	gtUnreachableTTL = time.Hour
	gtUnknownTTL     = time.Minute
)

// gtProbeTimeout caps the reachability probe. Offline, gt auth prints its error
// and then hangs indefinitely, so some cap is required.
//
// Measured over 36 runs across 6 repos and both verdicts, an answering probe
// took 5.47s at the fastest, 6.67s median, 12.85s at the slowest, with a
// separate reading at 17.9s. The previous 5s cap sat below every one of those
// observations — it was derived from a single ~1.5s sample and timed out every
// probe in the field, which made this whole gate inert. Re-derive this from the
// distribution, never from one run. A var so tests that exercise the deadline
// can shorten it.
var gtProbeTimeout = 20 * time.Second

// gtProbeReady through gtProbeUnreadable are gt 1.8.6's own wording for
// classifyGTProbe; version-dependent, kept as lone constants so an upgrade is a
// one-line change. Only the first two are load-bearing — an unrecognized
// failure demotes anyway, so the rest only buy a better note.
const (
	gtProbeReady      = "Ready to submit PRs to"
	gtProbeNoPerms    = "does not have the necessary permissions to submit PRs to"
	gtProbeNoToken    = "No auth token set" //nolint:gosec // G101 false positive: gt's own stdout wording, matched against — it holds no credential
	gtProbeUnreadable = "Could not connect to the Graphite server"
)

// gtProbeLauncherRefused opens every line mise prints when its gt shim refuses
// to start, as it does in a checkout whose mise.toml is untrusted. gt never ran,
// so the refusal belongs to that checkout, not to the repository the verdict is
// cached for.
const gtProbeLauncherRefused = "mise ERROR"

// gtProbeNoteBudget caps an unrecognized failure's note, so a verbose gt error
// cannot flood the report's one-line lane segment.
const gtProbeNoteBudget = 200

// gtGrantURL is where gt's own refusal sends someone to grant Graphite the
// GitHub access it says it lacks.
const gtGrantURL = "https://app.graphite.com/settings"

// nogtKey is the git-config key that durably opts a repo out of the graphite
// lane, so a repo carrying a stale Graphite config stops re-litigating it on
// every ship.
const nogtKey = "ccx.nogt"

const (
	gtDisabledNote = "gt disabled for this repo (" + nogtKey + ")"
	gtNoAccessNote = "graphite cannot submit to "
)

// gtVerdict answers whether Graphite can submit for a repo. Unknown is its own
// answer, not a synonym for either other: only gtVerdictOK keeps the gt lane.
// An unknown gt answered, such as an exit 0 that never confirms the repo,
// demotes; one gt never answered fails the command with errGTUnanswered.
type gtVerdict string

const (
	gtVerdictOK      gtVerdict = "yes"
	gtVerdictDenied  gtVerdict = "no"
	gtVerdictUnknown gtVerdict = "unknown"
)

// lane is the resolved backend a mutating VCS command runs on.
type lane struct {
	kind     vcs.Kind
	root     string
	checkout vcs.Checkout
	broken   *vcs.BrokenCheckout
	gt       bool
	native   bool
	// note explains a graphite lane that was available but declined — for the
	// report line and ccx vcs info's lane_reason.
	note string
	// repo, repoErr, and verdict are the cached inputs the gates weighed,
	// carried so a caller reporting the lane quotes the same verdicts it turned
	// on instead of asking gh and gt a second time. All are zero when the gates
	// short-circuited before asking.
	repo    *vcs.Repo
	repoErr error
	verdict gtVerdict
}

func (l lane) dir() render.Dir { return render.Dir(l.root) }

func (l lane) label() string {
	switch {
	case l.gt && l.native:
		return "github-stack"
	case l.gt:
		return "gt"
	}
	return kindLabel(l.kind)
}

func (l lane) reportSegment() string {
	if l.note == "" || l.note == gtDisabledNote || strings.HasPrefix(l.note, gtNoAccessNote) {
		return ""
	}
	return fmt.Sprintf("lane %s (%s)", kindLabel(l.kind), l.note)
}

// gtRecord is one repo's cached gt-reachability verdict, stored beside its
// GitHub metadata. Every verdict is written, each on its own TTL, and answers
// only for the Graphite token it was probed with.
type gtRecord struct {
	Schema    int       `json:"schema"`
	Token     string    `json:"token"`
	Verdict   gtVerdict `json:"verdict"`
	Note      string    `json:"note"`
	Transient bool      `json:"transient,omitempty"`
	FetchedAt time.Time `json:"fetched_at"`
}

// errGTUnanswered is a lane check gt auth never answered: a timeout or an
// unreachable server says nothing about the lane, so it fails the command
// rather than demoting it.
var errGTUnanswered = errors.New("graphite did not answer the lane check")

// resolveLane detects the working copy under dir and applies the graphite gates,
// all before any mutation, weighing the gates' inputs from cache. name prefixes
// every returned error, matching each command's existing style.
func resolveLane(ctx context.Context, name, dir string, noGT bool) (lane, error) {
	return resolveLaneRefresh(ctx, name, dir, noGT, false)
}

// resolveWriteLane is resolveLane for a command that moves or publishes the
// branch it runs on.
func resolveWriteLane(ctx context.Context, name, dir string, noGT bool) (lane, error) {
	l, err := resolveLane(ctx, name, dir, noGT)
	if err != nil {
		return lane{}, err
	}
	if err := refuseSharedBranch(ctx, name, l.checkout); err != nil {
		return lane{}, err
	}
	return l, nil
}

// refuseSharedBranch refuses a write from a branch a second working copy also
// holds, which git allows past worktree add --force or switch
// --ignore-other-worktrees: either copy can move the ref under the other, so a
// write from one publishes whatever head the other last left it at.
func refuseSharedBranch(ctx context.Context, name string, ck vcs.Checkout) error {
	if ck.Kind != vcs.Git {
		return nil
	}
	branch, holders, err := vcs.CoHolders(ctx, ck)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if len(holders) < 2 {
		return nil
	}
	return fmt.Errorf("%s: %d working copies hold %s (%s) — a write from one publishes whatever head the others last moved it to; detach all but one first (git switch --detach)",
		name, len(holders), branch, strings.Join(holders, ", "))
}

// resolveLaneRefresh is resolveLane with refresh refetching the inputs the gates
// weigh — the repository's GitHub metadata and gt's reachability verdict — so a
// caller that reports the lane can re-probe the verdict it turns on rather than
// only the line describing it.
//
// A broken checkout is the one error returned alongside a populated lane: the
// backend and the working copy are known even when the repository behind them
// is not, and resolveLaneReport hands that diagnosis on rather than exiting. The
// lane takes them off the partial checkout ResolveCheckout returns with the
// error, so the root it reports is the canonical one the diagnosis names — the
// two lines of that report are one path spelled one way.
func resolveLaneRefresh(ctx context.Context, name, dir string, noGT, refresh bool) (lane, error) {
	ck, err := vcs.ResolveCheckout(dir)
	var broken *vcs.BrokenCheckout
	if errors.As(err, &broken) {
		return lane{kind: ck.Kind, root: ck.Root, broken: broken}, fmt.Errorf("%s: %w", name, err)
	}
	if err != nil {
		return lane{}, fmt.Errorf("%s: %w", name, err)
	}
	if ck.Kind == vcs.None {
		return lane{}, fmt.Errorf("%s: no git or jj repository in the working directory", name)
	}
	root := ck.Root
	l := lane{kind: ck.Kind, root: root, checkout: ck}
	if noGT || ck.CommonDir == "" {
		return l, nil
	}
	graphite, err := vcs.GraphiteRepo(ck)
	if err != nil {
		return lane{}, fmt.Errorf("%s: %w", name, err)
	}
	nativeCatalog, statErr := os.Stat(filepath.Join(ck.CommonDir, "gh-stack"))
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return lane{}, fmt.Errorf("%s: read native stack catalog: %w", name, statErr)
	}
	native, bound := ctx.Value(stackProviderKey{}).(bool)
	provider := "graphite"
	if bound && nativeCatalog == nil {
		if native {
			provider = "github"
		} else if !graphite {
			return l, nil
		}
	} else {
		if !graphite && nativeCatalog == nil {
			configured, code, stderr, err := render.RunCLIExitCode(ctx, render.Dir(root), "git", []string{"config", "--get", "ccx.stack"})
			if err != nil {
				return lane{}, fmt.Errorf("%s: read ccx.stack: %w", name, err)
			}
			if code != 0 && code != 1 {
				return lane{}, fmt.Errorf("%s: read ccx.stack: exit %d: %s", name, code, strings.TrimSpace(stderr))
			}
			if strings.TrimSpace(configured) == "" {
				config, err := readRepositoryVCSConfig(ctx, root)
				if err != nil {
					return lane{}, fmt.Errorf("%s: %w", name, err)
				}
				switch configured = strings.TrimSpace(config.VCS.Stack); configured {
				case "", "github":
				default:
					return lane{}, fmt.Errorf("%s: .claude/ccx.toml [vcs] stack %q is unsupported; the only tracked stack is github", name, configured)
				}
			}
			if configured == "" {
				if name != "stack new" {
					return l, nil
				}
				remote, code, stderr, err := render.RunCLIExitCode(ctx, render.Dir(root), "git", []string{"config", "--get", "remote.origin.url"})
				if err != nil {
					return lane{}, fmt.Errorf("%s: read origin: %w", name, err)
				}
				if code == 1 {
					return l, nil
				}
				if code != 0 {
					return lane{}, fmt.Errorf("%s: read origin: exit %d: %s", name, code, strings.TrimSpace(stderr))
				}
				canonical, err := thinCanonicalRemote(strings.TrimSpace(remote))
				if err != nil || !strings.HasPrefix(strings.ToLower(canonical), "github.com/") {
					return l, nil
				}
			}
		}
		branch, _ := ctx.Value(stackParentKey{}).(string)
		if branch == "" {
			branch, err = gitCurrentBranch(ctx, render.Dir(root), name)
			if err != nil {
				return lane{}, err
			}
		}
		provider, err = gtmeta.Provider(ctx, ck.CommonDir, branch)
		if err != nil {
			return lane{}, fmt.Errorf("%s: %w", name, err)
		}
		if parent, _ := ctx.Value(shipParentKey{}).(string); parent != "" && provider != "github" {
			native, err := gtmeta.NativeMembership(ctx, ck.CommonDir, parent)
			if err != nil {
				return lane{}, fmt.Errorf("%s: %w", name, err)
			}
			if native {
				provider = "github"
			}
		}
	}
	if provider == "github" {
		repo, err := vcs.LookupRepo(ctx, render.Dir(root), refresh)
		if err != nil {
			if errors.Is(err, vcs.ErrNoGitHub) {
				l.repoErr = err
				return l, fmt.Errorf("%s: %w", name, err)
			}
			return lane{}, fmt.Errorf("%s: %w", name, err)
		}
		l.repo = &repo
		if !repo.Mine() {
			l.note = fmt.Sprintf("%s is public and you have %s access", repo.NameWithOwner, strings.ToLower(repo.ViewerPermission))
			return l, nil
		}
		l.gt, l.native, l.verdict = true, true, gtVerdictOK
		return l, nil
	}
	if !graphite {
		return lane{}, fmt.Errorf("%s: Graphite selected without a Graphite repository configuration", name)
	}
	if gtDisabled(ctx, render.Dir(root)) {
		l.note = gtDisabledNote
		return l, nil
	}
	if render.LookPath(ctx, "gt") == "" {
		return lane{}, fmt.Errorf("%s: graphite config found but gt not on PATH — install graphite (brew install graphite) or git config "+nogtKey+" true", name)
	}

	repo, err := vcs.LookupRepo(ctx, render.Dir(root), refresh)
	switch {
	case errors.Is(err, vcs.ErrNoGitHub):
		l.repoErr = err
		// Unknown is not "not yours": the gate only demotes on a positive answer.
	case err != nil:
		return lane{}, fmt.Errorf("%s: %w", name, err)
	default:
		l.repo = &repo
		if !repo.Mine() {
			l.note = fmt.Sprintf("%s is public and you have %s access", repo.NameWithOwner, strings.ToLower(repo.ViewerPermission))
			return l, nil
		}
	}

	verdict, why, transient, err := gtReachability(ctx, root, refresh)
	if err == nil && transient && !refresh {
		verdict, why, transient, err = gtReachability(ctx, root, true)
	}
	if err != nil {
		return lane{}, fmt.Errorf("%s: %w", name, err)
	}
	l.verdict = verdict
	if transient {
		l.note = why
		return l, fmt.Errorf("%s: %w (%s) — the lane is unchanged; retry once graphite answers", name, errGTUnanswered, why)
	}
	if verdict != gtVerdictOK {
		l.note = why
		return l, nil
	}
	l.gt = true
	return l, nil
}

// resolveLaneReport resolves the lane for a reporting command, carrying a broken
// checkout on the lane instead of refusing: a command whose whole output is a
// diagnosis of the working copy is the one caller that must survive one.
func resolveLaneReport(ctx context.Context, name, dir string, noGT, refresh bool) (lane, error) {
	l, err := resolveLaneRefresh(ctx, name, dir, noGT, refresh)
	var broken *vcs.BrokenCheckout
	if errors.As(err, &broken) || errors.Is(err, errGTUnanswered) || errors.Is(err, vcs.ErrNoGitHub) {
		return l, nil
	}
	return l, err
}

// kindLabel names a lane's backend for the report.
func kindLabel(kind vcs.Kind) string {
	switch kind {
	case vcs.JJ:
		return "jj"
	case vcs.Git:
		return "git"
	case vcs.None:
		return "none"
	default:
		panic(fmt.Sprintf("cli: no lane label for vcs kind %d", kind))
	}
}

// gtDisabled reports whether root opts out of the graphite lane. An unset key
// exits nonzero, which is the answer "not disabled", not a failure.
func gtDisabled(ctx context.Context, root render.Dir) bool {
	out, err := render.RunCLI(ctx, root, "git", []string{"config", "--get", nogtKey})
	if err != nil {
		return false
	}
	disabled, err := strconv.ParseBool(strings.TrimSpace(out))
	return err == nil && disabled
}

// gtReachability reports whether gt can drive root, serving a cached verdict
// when one is on disk so a reachable repo pays for the probe at most once a day.
// An unknown answer is cached too, briefly, and the bool reports one gt never
// answered, which the caller re-probes once before failing on it.
func gtReachability(ctx context.Context, root string, refresh bool) (gtVerdict, string, bool, error) {
	path, err := gtCachePath(ctx, root)
	if err != nil {
		return "", "", false, err
	}
	token, err := gtTokenFingerprint(ctx)
	if err != nil {
		return "", "", false, err
	}
	if !refresh {
		if rec, ok := readGTRecord(path, token); ok {
			return rec.Verdict, rec.Note, rec.Transient, nil
		}
	}

	var verdict gtVerdict
	var note string
	var transient bool
	err = cache.WithLock(ctx, filepath.Dir(path), "gt", func() error {
		// Re-read under the lock: a concurrent probe of the same repo has likely
		// already paid for the answer this one was about to ask for.
		if !refresh {
			if rec, ok := readGTRecord(path, token); ok {
				verdict, note, transient = rec.Verdict, rec.Note, rec.Transient
				return nil
			}
		}
		verdict, note, transient = gtReachable(ctx, root)
		data, err := json.Marshal(gtRecord{Schema: gtSchema, Token: token, Verdict: verdict, Note: note, Transient: transient, FetchedAt: time.Now()})
		if err != nil {
			return fmt.Errorf("marshal gt reachability for %q: %w", root, err)
		}
		return cache.Store(path, data, 0o600)
	})
	if err != nil {
		return "", "", false, err
	}
	return verdict, note, transient, nil
}

// gtReachable asks Graphite whether root is submittable, reporting the verdict
// and whether the answer is known at all. Only the server can answer: a live
// .graphite_repo_config carries no repo identity — it holds trunk names and
// fetch timestamps, identical across every repo that has one — so no local file
// can stand in for this round trip.
//
// Bare gt auth is an undocumented status check. It rewrites
// .git/.graphite_pr_info, a small PR cache, and touches nothing else — notably
// not .graphite_repo_config, so the probe cannot flip lane detection on.
func gtReachable(ctx context.Context, root string) (gtVerdict, string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, gtProbeTimeout)
	defer cancel()

	// -q suppresses the ready line while keeping the exit code, so the predicate
	// needs the unquiet form. The probe keeps its own runner rather than gtRun's:
	// only RunCLIProbe puts gt in its own process group, which is what stops an
	// unauthenticated gt from hanging on the terminal it would prompt at, and only
	// it returns what a killed child managed to write.
	stdout, code, stderr, err := render.RunCLIProbe(probeCtx, render.Dir(root), "gt", []string{"auth", "--no-interactive"})
	output := gtJoinStreams(stdout, stderr)
	if err != nil {
		return gtVerdictUnknown, "gt auth could not run: " + err.Error(), false
	}
	// A killed process surfaces as a signal exit, not an error, so the deadline
	// is read off the context rather than the exit code.
	if probeCtx.Err() != nil {
		return gtVerdictUnknown, gtProbeAbortNote(output), true
	}
	verdict, note := classifyGTProbe(output, code)
	return verdict, note, strings.Contains(output, gtProbeUnreadable) || gtProbeLaunchRefused(output)
}

// gtProbeAbortNote reads a reason off a probe that never returned an exit code.
// Offline, gt prints its error and only then hangs, so the output it managed to
// write before the deadline names a cause the deadline alone cannot.
func gtProbeAbortNote(output string) string {
	if strings.Contains(output, gtProbeUnreadable) {
		return "graphite server unreachable"
	}
	return "gt auth did not answer within " + gtProbeTimeout.String()
}

// classifyGTProbe maps the probe's combined output and exit code to a verdict.
// Only gt's own ready line is a yes: an exit 0 that never confirms
// submittability is unknown, not consent. Any nonzero exit gt itself produced is
// a no, recognized or not — gt was asked and declined.
func classifyGTProbe(output string, code int) (gtVerdict, string) {
	switch {
	case code == 0 && strings.Contains(output, gtProbeReady):
		return gtVerdictOK, ""
	case strings.Contains(output, gtProbeUnreadable):
		return gtVerdictUnknown, "graphite server unreachable"
	case gtProbeLaunchRefused(output):
		return gtVerdictUnknown, "gt could not start here: " + gtProbeFallbackNote(output)
	case code == 0:
		return gtVerdictUnknown, "gt auth exited 0 without confirming this repo is submittable"
	case strings.Contains(output, gtProbeNoPerms):
		return gtVerdictDenied, gtProbeDeniedNote(output)
	case strings.Contains(output, gtProbeNoToken):
		return gtVerdictDenied, "graphite has no auth token — run gt auth --token <token>"
	default:
		return gtVerdictDenied, gtProbeFallbackNote(output)
	}
}

// gtProbeLaunchRefused reports whether the probe's output is a launcher's
// refusal to start gt rather than anything gt said.
func gtProbeLaunchRefused(output string) bool {
	return strings.HasPrefix(strings.TrimSpace(output), gtProbeLauncherRefused)
}

// gtProbeFallbackNote summarizes an unrecognized failure as gt's first non-empty
// output line, capped.
func gtProbeFallbackNote(output string) string {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if len(trimmed) > gtProbeNoteBudget {
			return strings.ToValidUTF8(trimmed[:gtProbeNoteBudget], "") + "…"
		}
		return trimmed
	}
	return "gt auth failed without output"
}

// gtProbeDeniedNote names the repository Graphite will not submit for, and what
// grants it. The repo comes off gt's own line and the rest is dropped: this
// verdict is a lane declined before anything mutated, which gt's ERROR: banner
// would report as a failure on every command.
func gtProbeDeniedNote(output string) string {
	_, repo, _ := strings.Cut(gtProbeLine(output, gtProbeNoPerms), gtProbeNoPerms)
	repo = strings.TrimSuffix(strings.TrimSpace(repo), ".")
	return gtNoAccessNote + repo + " — grant it access at " + gtGrantURL + ", or git config " + nogtKey + " true"
}

// gtProbeLine returns the whole output line carrying marker, which is where
// gt's own wording names the repository.
func gtProbeLine(output, marker string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, marker) {
			return strings.TrimSpace(line)
		}
	}
	return marker
}

// gtCachePath resolves the cached reachability verdict for the repository root
// belongs to, a sibling of its GitHub metadata record. The key is the
// repository, not the checkout, so a repository's linked worktrees share one
// verdict and the single probe behind it.
func gtCachePath(ctx context.Context, root string) (string, error) {
	repoPath, err := vcs.RepoCachePath(ctx, root)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(repoPath), "gt.json"), nil
}

// gtTokenFingerprint identifies the Graphite credentials gt authenticates with —
// GRAPHITE_AUTH_TOKEN and gt's auth file — as a sha256 prefix, so a rotated or
// newly written token misses every verdict cached under the one it replaced.
func gtTokenFingerprint(ctx context.Context) (string, error) {
	home, err := render.Home(ctx)
	if err != nil {
		return "", err
	}
	path := filepath.Join(home, ".config", "graphite", "auth")
	auth, err := os.ReadFile(path) //nolint:gosec // the path is gt's own auth file under the user's home
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read graphite auth %s: %w", path, err)
	}
	sum := sha256.New()
	sum.Write([]byte(render.Getenv(ctx, "GRAPHITE_AUTH_TOKEN")))
	sum.Write([]byte{0})
	sum.Write(auth)
	return hex.EncodeToString(sum.Sum(nil)[:8]), nil
}

func readGTRecord(path, token string) (gtRecord, bool) {
	data, err := os.ReadFile(path) //nolint:gosec // path is rooted at the cache dir and keyed by sha256 hex
	if err != nil {
		return gtRecord{}, false
	}
	var rec gtRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.Schema != gtSchema || rec.Token != token {
		return gtRecord{}, false
	}
	ttl := gtUnreachableTTL
	switch rec.Verdict {
	case gtVerdictOK:
		ttl = gtReachableTTL
	case gtVerdictUnknown:
		ttl = gtUnknownTTL
	}
	if time.Since(rec.FetchedAt) >= ttl {
		return gtRecord{}, false
	}
	return rec, true
}
