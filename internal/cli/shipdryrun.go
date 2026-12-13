package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-context/internal/gtapi"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
)

// dryRunPaths caps how many paths one line names, the bound the status report
// puts on its own dirty line.
const dryRunPaths = 8

// shipDryRun is what a ship would do, read out of the state ship already
// resolves before its first mutation and printed instead of doing any of it.
type shipDryRun struct {
	lane    string
	root    string
	branch  string
	trunk   string
	place   string
	parent  string
	because string

	named  []string
	staged []string
	sweeps bool

	plan     branchPlan
	refusals []string
	onto     string
	fork     string

	moves    []dryRunMove
	pushes   []string
	prs      []dryRunPR
	creates  []string
	rewrites []string
	notes    []string
	meta     map[string]prMeta
}

type dryRunMove struct {
	branch string
	head   string
	onto   string
	base   string
	holder string
	why    string
}

// dryRunPR is one open pull request the submit would push, and whether that
// push moves its head or lands on the sha it already carries.
type dryRunPR struct {
	number int
	branch string
	head   string
	moves  bool
	holder string
	author string
}

// runShipDryRun prints the ship and makes none of it. Every read below is one
// ship makes before its first mutation: gt state off disk, commit ancestry, the
// worktree list, the Graphite lookup naming the open pull requests, and the
// fetches that bring a missing base and the history below it into origin's
// remote-tracking refs. It cuts no branch, runs no gt verb, and writes nothing
// else.
func runShipDryRun(ctx context.Context, cmd *cobra.Command, l lane, o shipOpts, c *gtCache) error {
	r := shipDryRun{lane: kindLabel(l.kind), root: l.root}
	if l.gt {
		r.lane = "gt"
		if l.native {
			r.lane = "github-stack"
		}
	}
	if err := dryRunPosition(ctx, l, o, c, &r); err != nil {
		return err
	}
	if err := dryRunNativeStack(ctx, l, o, c, &r); err != nil {
		return err
	}
	meta, err := resolvePRMeta(cmd, o, r.branch)
	if err != nil {
		return err
	}
	r.meta = meta
	if err := dryRunScope(ctx, l, o, &r); err != nil {
		return err
	}
	if err := dryRunRefusals(ctx, l, o, &r); err != nil {
		return err
	}
	if l.gt {
		if err := dryRunStack(ctx, l, o, c, &r); err != nil {
			return err
		}
	} else {
		r.notes = append(r.notes, "the restack, pr head and rewrite lines are graphite-lane facts, and this lane has none")
	}
	switch {
	case o.expectRemote == "":
	case l.gt:
		r.notes = append(r.notes, "push "+r.branch+" under the exact remote lease "+o.expectRemote+", replacing that head")
	default:
		r.notes = append(r.notes, "publish the existing Git commit with exact remote lease "+o.expectRemote+"; no fetch, rebase, or retry")
	}
	cmd.Print(render.Cap(renderShipDryRun(r), o.budget))
	return nil
}

// dryRunPosition resolves where the commit would go, and on the graphite lane
// the parent a track would record — the decision nobody sees until a submit has
// published the branch it landed on.
func dryRunPosition(ctx context.Context, l lane, o shipOpts, c *gtCache, r *shipDryRun) error {
	if l.gt {
		return dryRunPositionGT(ctx, l, o, c, r)
	}
	if l.kind == vcs.JJ {
		names, err := jjBookmarkNames(ctx, l.dir(), "ship", jjNearestBookmarkRevset)
		if err != nil {
			return err
		}
		r.branch = strings.Join(names, " ")
		return nil
	}
	branch, err := shipTargetBranch(ctx, l.dir(), o)
	if err != nil {
		return err
	}
	trunk, err := gitTrunkBranch(ctx, l.dir())
	if err != nil {
		return err
	}
	r.branch, r.trunk = branch, trunk
	return dryRunPlace(ctx, l, o, r)
}

func dryRunPositionGT(ctx context.Context, l lane, o shipOpts, c *gtCache, r *shipDryRun) error {
	branch, err := shipBranch(ctx, l.dir(), o)
	if err != nil {
		return err
	}
	state, err := c.at(ctx)
	if err != nil {
		return err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return err
	}
	r.branch, r.trunk = branch, trunk
	if err := dryRunPlace(ctx, l, o, r); err != nil {
		return err
	}
	if branch == "" || branch == trunk {
		return nil
	}
	cut, err := gtCutFromTrunk(ctx, l.dir(), o, r.plan, state, branch, trunk)
	if err != nil {
		return err
	}
	s, tracked := state[branch]
	switch {
	case cut:
		r.parent, r.because = trunk, "untracked and already in the remote trunk, so ship cuts "+r.plan.name+" with git and records it on "+trunk
		return nil
	case !tracked:
		return dryRunTrack(ctx, l, o, c, state, r)
	case r.plan.action != branchCreate && o.parent != "" && s.Parents[0].Ref != o.parent:
		return dryRunReparent(ctx, l, o, c, state, s.Parents[0].Ref, r)
	}
	r.parent, r.because = s.Parents[0].Ref, "graphite already tracks "+branch+" on it"
	if l.native {
		r.because = "native GitHub stack records " + branch + " on it"
	}
	return nil
}

// dryRunNativeStack plans from the parents the native GitHub stack records,
// through the same read the real run records them with, and names each branch
// whose local record it overrules. The overruled state replaces the run's
// memo, so every later read of the report plans the stack the submit publishes.
func dryRunNativeStack(ctx context.Context, l lane, o shipOpts, c *gtCache, r *shipDryRun) error {
	if !l.native || r.branch == "" || r.branch == r.trunk || len(r.refusals) > 0 {
		return nil
	}
	state, err := c.at(ctx)
	if err != nil {
		return err
	}
	from := nativeStackFrom(state, r.branch, o.parent)
	if _, tracked := state[r.branch]; !tracked && o.parent == "" {
		from = nativeStackFrom(state, r.parent, "")
	}
	moves, planned, err := nativeStackParents(ctx, l, state, from, "origin", false)
	var refusal *shipRefusal
	if errors.As(err, &refusal) {
		r.refusals = append(r.refusals, refusal.Error())
		return nil
	}
	if err != nil || len(moves) == 0 {
		return err
	}
	c.state = planned
	for _, m := range moves {
		r.notes = append(r.notes, "ship records "+m.String())
		if m.branch == r.branch && o.parent == "" {
			r.parent, r.because = m.parent, fmt.Sprintf("native GitHub stack #%d bases #%d on it", m.stack, m.pr)
		}
	}
	return nil
}

// dryRunReparent reports the move ship makes for --parent on a branch graphite
// tracks elsewhere, and the refusal it makes when the move cannot be made.
func dryRunReparent(ctx context.Context, l lane, o shipOpts, c *gtCache, state gtState, was string, r *shipDryRun) error {
	r.parent = o.parent
	state, adopted, ok, err := dryRunRecordedParent(ctx, l, c, state, r)
	if err != nil || !ok {
		return err
	}
	if held := state[r.branch].State; held != "" {
		r.refusals = append(r.refusals, fmt.Sprintf("ship: %s is %s, so ship leaves it on %s — release it, then ship again", r.branch, held, was))
		return nil
	}
	up, err := gtUpstack("ship", state, r.branch)
	if err != nil {
		return err
	}
	if o.parent == r.branch || slices.Contains(up, o.parent) {
		r.refusals = append(r.refusals, fmt.Sprintf("ship: --parent %s names %s or a branch stacked above it, so %s cannot move onto it", o.parent, r.branch, r.branch))
		return nil
	}
	replay, err := dryRunOnto(ctx, l, o, r, gtStackedParent(state, r.branch))
	if err != nil {
		return err
	}
	r.because = "graphite tracks " + r.branch + " on " + was + ", so ship re-parents it" + replay + adopted
	return dryRunLandedParent(ctx, l, state, r)
}

func dryRunRecordedParent(ctx context.Context, l lane, c *gtCache, state gtState, r *shipDryRun) (gtState, string, bool, error) {
	chain, err := gtRecordedChain(ctx, l, state, r.branch, r.parent, false)
	var refusal *shipRefusal
	if errors.As(err, &refusal) {
		r.refusals = append(r.refusals, refusal.Error())
		return state, "", false, nil
	}
	if err != nil || len(chain) == 0 {
		return state, "", err == nil, err
	}
	planned := maps.Clone(state)
	steps := make([]string, 0, len(chain))
	for _, b := range slices.Backward(chain) {
		if planned[b.name], err = gtPlannedOn(ctx, l.dir(), planned, b.name, b.base, r.trunk, "origin"); err != nil {
			return nil, "", false, err
		}
		steps = append(steps, b.onBase())
	}
	c.state = planned
	return planned, ", after ship tracks " + strings.Join(steps, ", then "), true, nil
}

// dryRunOnto names the replay gtOnto would make to put the branch on --parent,
// or records the refusal it would make instead.
func dryRunOnto(ctx context.Context, l lane, o shipOpts, r *shipDryRun, from gtRef) (string, error) {
	m, err := gtOntoPlan(ctx, l, o, r.branch, r.parent, r.trunk, from)
	r.onto = r.parent
	first, err := gtCommitBeforeMove(ctx, l, o, r.plan, err)
	if first {
		return fmt.Sprintf(", replaying it onto %s once the commit takes the edits the replay crosses", r.parent), nil
	}
	var refusal *shipRefusal
	if errors.As(err, &refusal) {
		r.refusals = append(r.refusals, refusal.Error())
		return "", nil
	}
	if err != nil || m.head == "" {
		return "", err
	}
	r.fork = m.fork
	if m.own == 0 {
		return fmt.Sprintf(", moving it up to %s, which it holds no commit of its own above until this one", r.parent), nil
	}
	return fmt.Sprintf(", replaying its %d own commit(s) onto %s, which is no longer in its history", m.own, r.parent), nil
}

// dryRunTrack resolves the parent gt track would record without running it. gt
// track -f takes the most recent tracked ancestor and outranks --parent, so
// ship drops -f when --parent is given: the two spellings resolve to different
// branches, and only one of them was asked for.
func dryRunTrack(ctx context.Context, l lane, o shipOpts, c *gtCache, state gtState, r *shipDryRun) error {
	recorded := gtRecordedParent{}
	if o.parent == "" {
		var err error
		recorded, err = gtNativeTrackParent(ctx, l, r.branch)
		var refusal *shipRefusal
		if errors.As(err, &refusal) {
			r.refusals = append(r.refusals, refusal.Error())
			return nil
		}
		if err != nil {
			return err
		}
		o.parent = recorded.base
	}
	if o.parent != "" {
		r.parent = o.parent
		planned, adopted, ok, err := dryRunRecordedParent(ctx, l, c, state, r)
		if err != nil || !ok {
			return err
		}
		state = planned
		replay := ""
		if _, tracked := state[o.parent]; tracked {
			if replay, err = dryRunOnto(ctx, l, o, r, gtRef{}); err != nil {
				return err
			}
		}
		replay += adopted
		r.because = "untracked, so gt track --parent records it (ship drops -f, which would outrank it)" + replay
		switch {
		case recorded.published && recorded.pr == 0:
			r.because = "untracked, so ship tracks it on " + recorded.base + ", the pushed branch with no pull request it was cut from" + replay
		case recorded.published:
			r.because = fmt.Sprintf("untracked, so ship tracks it on the branch of open #%d it was cut from", recorded.pr) + replay
		case recorded.base != "":
			r.because = fmt.Sprintf("untracked, so ship tracks it on the base of its open #%d", recorded.pr) + replay
		}
		if o.parent == r.trunk && !o.amend {
			head, base, root, err := gtRootBase(ctx, l.dir(), r.branch, r.trunk)
			if err != nil {
				return err
			}
			if root && (base != head || !o.noCommit) {
				r.because = "untracked root at " + shortSHA(base) + ", so ccx records it without gt track" + replay
			}
		}
	} else {
		parent, err := gtNearestTracked(ctx, l.dir(), state, r.trunk, r.branch)
		if err != nil {
			return err
		}
		chain, err := gtUntrackedChain(ctx, l.dir(), "ship", state, r.trunk, parent, r.branch, gtRestackRef(r.branch), false)
		if err != nil {
			return err
		}
		below := chain[:len(chain)-1]
		if len(below) > 0 {
			planned := maps.Clone(state)
			for _, link := range below {
				planned[link.name] = gtBranchState{Head: link.head, Parents: []gtRef{{Ref: link.parent, SHA: link.base}}}
			}
			c.state = planned
		}
		r.parent = chain[len(chain)-1].parent
		r.because = "untracked, so gt track -f takes the nearest tracked ancestor"
		switch {
		case len(below) > 0:
			names := make([]string, len(below))
			for i, link := range below {
				names[i] = link.name
			}
			r.because = "untracked, on untracked " + strings.Join(names, ", ") + ", which ship tracks bottom-up onto " + parent + " first"
		case parent == r.trunk:
			r.because = "untracked, with no tracked branch among its commits above the remote trunk, so ship records it on trunk"
		}
		return nil
	}
	return dryRunLandedParent(ctx, l, state, r)
}

// dryRunLandedParent notes the parent the run would refuse for already being in
// the remote trunk.
func dryRunLandedParent(ctx context.Context, l lane, state gtState, r *shipDryRun) error {
	err := gtRefuseLandedParent(ctx, l.dir(), state, r.branch, r.parent)
	var landed *errLandedParent
	if errors.As(err, &landed) {
		r.notes = append(r.notes, landed.Error())
		return nil
	}
	return err
}

// dryRunPlace names the branch the commit lands on, through the same pure
// resolver the real run uses.
func dryRunPlace(ctx context.Context, l lane, o shipOpts, r *shipDryRun) error {
	repo, err := shipTrunkRepo(ctx, l, o, r.branch, r.trunk)
	if err != nil {
		return err
	}
	plan, err := resolveBranchPlan(l, repo, o, r.branch, r.trunk)
	if err != nil {
		return err
	}
	r.plan = plan
	if plan.action == branchCreate {
		off := r.branch
		if l.gt && plan.parent != "" {
			off = plan.parent
		}
		r.place = "create " + plan.name + " off " + off
		return nil
	}
	r.place = "append to " + plan.name
	if !shipSwitches(l, o, plan) {
		return nil
	}
	here, err := gitCurrentBranch(ctx, l.dir(), "ship")
	if err != nil || here == plan.name {
		return err
	}
	r.place += ", checked out from " + here + " for the commit and left again after it"
	return nil
}

// dryRunRefusals collects the refusals the run would make after the point
// --dry-run stops at. Without them the report answers what a ship would do and
// stays silent on whether it would run at all, which reads as permission: the
// gap that let a --no-commit dry run print a clean plan for a ship that then
// refused on an untracked file. Each one is the real check or the real
// predicate, never a restatement of its wording.
func dryRunRefusals(ctx context.Context, l lane, o shipOpts, r *shipDryRun) error {
	checks := []func() error{}
	elsewhere, err := shipElsewhere(ctx, l, o)
	if err != nil {
		return err
	}
	if o.noCommit && !elsewhere {
		checks = append(checks, func() error { _, err := shipRefuseDirty(ctx, l.dir(), l.kind, o); return err })
	}
	if l.gt {
		checks = append(checks, func() error { return gtTrunkFlagRefusal(o, r.branch, r.trunk) })
	}
	if gitBacked(l) && !o.noCommit && len(o.onlyHunks) == 0 && len(o.skipHunks) == 0 {
		checks = append(checks, func() error { _, err := shipScopeToIndex(ctx, l.dir(), o); return err })
	}
	for _, check := range checks {
		err := check()
		var refusal *shipRefusal
		switch {
		case err == nil:
		case errors.As(err, &refusal):
			r.refusals = append(r.refusals, refusal.Error())
		default:
			return err
		}
	}
	if o.noCommit || o.amend || len(r.named) > 0 {
		return nil
	}
	return dryRunEmptyCommit(ctx, l, o, r)
}

// dryRunEmptyCommit answers what a ship with nothing to commit would do, which
// is not one thing. A branch already carrying commits trunk does not has
// nothing to cut and everything to submit, so the run ships it as --no-commit
// rather than refusing; only where there is nothing to submit either does it
// refuse. Reporting the refusal unconditionally would be the same false
// certainty this report exists to remove, in the other direction.
func dryRunEmptyCommit(ctx context.Context, l lane, o shipOpts, r *shipDryRun) error {
	landed, standing, err := shipAlreadyCommitted(ctx, l.dir(), l.kind, r.plan)
	if err != nil {
		return err
	}
	if landed {
		r.notes = append(r.notes, "nothing to commit"+shipScope(o)+", and the branch carries commits trunk does not — the run ships it as --no-commit")
		return nil
	}
	if standing != "" {
		r.refusals = append(r.refusals, "ship: nothing to commit"+shipScope(o)+", and "+standing+" — nothing to submit")
		return nil
	}
	short, subject, err := shipDescribe(ctx, l.dir(), l.kind)
	if err != nil {
		return err
	}
	r.refusals = append(r.refusals, fmt.Sprintf("ship: nothing to commit%s — did a prior ship already land %s %q?", shipScope(o), short, subject))
	return nil
}

// dryRunScope separates what the caller named from what the index already
// carries. The separation is the point: the graphite commit carries no
// pathspec, so it takes the whole index whatever paths scoped the add, and a
// path-scoped ship over another change's staged work refuses.
func dryRunScope(ctx context.Context, l lane, o shipOpts, r *shipDryRun) error {
	if o.noCommit {
		r.notes = append(r.notes, "--no-commit cuts no commit, so nothing in the working copy is committed")
		return nil
	}
	if !gitBacked(l) {
		r.notes = append(r.notes, "jj has no index, so the commit carries exactly the named paths")
		return nil
	}
	entries, err := vcs.GitStatus(ctx, vcs.GitArgs{Dir: l.dir(), Sub: []string{"status"}})
	if err != nil {
		return fmt.Errorf("ship: %w", err)
	}
	for _, e := range entries {
		if pathWithinShip(ctx, l.root, e.Path, o.paths) {
			r.named = append(r.named, e.Path)
			continue
		}
		if e.X != ' ' && e.X != '?' {
			r.staged = append(r.staged, e.Path)
		}
	}
	r.sweeps = l.gt && len(o.onlyHunks) == 0 && len(o.skipHunks) == 0
	if !r.sweeps {
		return nil
	}
	beside, err := gtStagedBeside(ctx, l.dir(), o)
	if err != nil {
		return err
	}
	if len(beside) > 0 {
		r.refusals = append(r.refusals, stagedBesideRefusal(beside).Error())
	}
	return nil
}

// dryRunStack reads the stack once and answers the three questions a restack
// and a submit raise: which refs move, which pull request heads move with them,
// and which paths the replay resolves anew.
func dryRunStack(ctx context.Context, l lane, o shipOpts, c *gtCache, r *shipDryRun) error {
	if r.branch == "" || r.branch == r.trunk {
		return nil
	}
	state, err := c.at(ctx)
	if err != nil {
		return err
	}
	if state, err = dryRunPlanned(ctx, l, state, r); err != nil {
		return err
	}
	onPublished, err := dryRunOnPublishedParent(ctx, l, o, state, r)
	if err != nil {
		return err
	}
	anchor := dryRunAnchor(state, o.tipOnly, o.parent != "", onPublished, r)
	if anchor == "" {
		return nil
	}
	chain, err := gtDownstack("ship", state, anchor, r.trunk)
	if err != nil {
		return err
	}
	for _, branch := range o.landed {
		if slices.Contains(chain, branch) {
			r.notes = append(r.notes, branch+" is dropped as landed (--landed), so the submit neither pushes it nor opens its pull request")
		}
	}
	chain = slices.DeleteFunc(chain, func(branch string) bool { return slices.Contains(o.landed, branch) })
	holders, err := vcs.BranchHolders(ctx, l.checkout)
	if err != nil {
		return fmt.Errorf("ship: %w", err)
	}
	pin := gtTrunkPinned{name: r.trunk, sha: state[r.trunk].Head}
	if state, err = dryRunBases(ctx, l, o, pin, state, chain, r); err != nil {
		return dryRunRefused(err, r)
	}
	moveState := state
	if o.noPush {
		if moveState, err = gtHoldPublished(ctx, l.dir(), state, chain); err != nil {
			return err
		}
		if !o.restack {
			if moveState, err = gtHoldOnTrunk(ctx, l.dir(), moveState, chain, r.trunk); err != nil {
				return err
			}
		}
	}
	if moveState, err = dryRunKeepMergeable(ctx, l, o, moveState, chain, r); err != nil {
		return err
	}
	tr, err := gtTrunkRefOffline(ctx, l.dir(), "ship", r.trunk)
	if err != nil && !errors.Is(err, vcs.ErrNoTrunk) {
		return err
	}
	line, held, err := shipParentLine(ctx, l, tr, o.parent != "" || onPublished, state, chain, r.branch, o)
	if err != nil {
		return err
	}
	for _, branch := range gtBottomUp(chain) {
		if skip := held[branch]; skip.holder != "" {
			r.notes = append(r.notes, stackHeldBelowLine(branch, skip, false))
		}
	}
	if err := dryRunMoves(ctx, l, pin, moveState, chain, line, holders, o, r); err != nil {
		return dryRunRefused(err, r)
	}
	if !o.noCommit && r.plan.action != branchCreate {
		if !o.tipOnly {
			if err := dryRunRefused(gtRefuseDirtyUpstack(ctx, l, state, r.plan.name), r); err != nil {
				return err
			}
		}
		notes, err := gtHeldChildNotes(ctx, l, state, r.plan.name)
		if err != nil {
			return err
		}
		r.notes = append(r.notes, notes...)
	}
	if err := dryRunRewrites(ctx, l, r); err != nil {
		return err
	}
	return dryRunHeads(ctx, l, o, state, chain, line, holders, r)
}

func dryRunRefused(err error, r *shipDryRun) error {
	var refusal *shipRefusal
	if !errors.As(err, &refusal) {
		return err
	}
	r.refusals = append(r.refusals, refusal.Error())
	return nil
}

// dryRunOnPublishedParent is shipOnPublishedParent over the parent the report
// resolved, read offline like the rest of the report.
func dryRunOnPublishedParent(ctx context.Context, l lane, o shipOpts, state gtState, r *shipDryRun) (bool, error) {
	if !shipInfersParentLine(o) || o.noPush {
		return false, nil
	}
	tr, err := gtTrunkRefOffline(ctx, l.dir(), "ship", r.trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return shipOnPublishedParent(ctx, l.dir(), tr, state, r.branch, r.parent, gtRestackRef(r.branch))
}

// dryRunAnchor is the branch whose stack this ship publishes. For a tracked
// branch that is the branch itself. An untracked one has no stack yet, so the
// answer is the parent a track would adopt it onto — whose whole downstack the
// submit then publishes, which is the surprise the report exists to end. Empty
// means there is no stack to read.
func dryRunAnchor(state gtState, tipOnly, parentNamed, onPublished bool, r *shipDryRun) string {
	if _, tracked := state[r.branch]; tracked {
		return r.branch
	}
	if tipOnly && r.parent != "" && r.parent != r.trunk {
		r.notes = append(r.notes, r.branch+" is untracked; --tip-only records it on "+r.parent+"'s published head and publishes it alone")
		return ""
	}
	if r.parent == "" || r.parent == r.trunk {
		r.notes = append(r.notes, r.branch+" is untracked and would be adopted onto trunk, so the submit publishes it alone")
		return ""
	}
	if _, planned := state[r.parent]; !planned && len(r.refusals) > 0 {
		return ""
	}
	switch {
	case parentNamed:
		r.notes = append(r.notes, r.branch+" is untracked; --parent records it on "+r.parent+" and moves neither "+r.parent+" nor a branch below it")
	case onPublished:
		r.notes = append(r.notes, r.branch+" is untracked and cut from "+r.parent+", which another clone published, so ship records it on "+r.parent+" and moves neither "+r.parent+" nor a branch below it")
	default:
		r.notes = append(r.notes, r.branch+" is untracked, so the submit publishes the downstack of "+r.parent+" along with it")
	}
	return r.parent
}

// dryRunPlanned is state as it stands once the preflight records the branch on
// the parent --parent names, so the stack the report reads is the one the submit
// would publish rather than the one the branch is leaving.
func dryRunPlanned(ctx context.Context, l lane, state gtState, r *shipDryRun) (gtState, error) {
	if r.onto == "" || len(r.refusals) > 0 {
		return state, nil
	}
	head, err := gtRestackHead(ctx, "ship", l.dir(), r.branch)
	if err != nil {
		return nil, err
	}
	planned := maps.Clone(state)
	planned[r.branch] = gtBranchState{Head: head, Parents: []gtRef{{Ref: r.onto, SHA: state[r.onto].Head}}}
	return planned, nil
}

func dryRunBases(ctx context.Context, l lane, o shipOpts, pin gtTrunkPinned, state gtState, chain []string, r *shipDryRun) (gtState, error) {
	if o.noPush {
		return gtOnParentHead(ctx, l.dir(), state, chain)
	}
	based := maps.Clone(state)
	for _, branch := range chain {
		s := state[branch]
		parent := s.Parents[0]
		onto := state[parent.Ref].Head
		candidates := []string{onto, parent.SHA}
		if state[parent.Ref].Trunk {
			fork, err := stackMergeBase(ctx, l.dir(), s.Head, onto)
			if err != nil {
				return nil, err
			}
			candidates[0] = fork
		}
		if o.tipOnly && branch == r.branch && !state[parent.Ref].Trunk {
			remote, err := vcs.GitRemoteFor(ctx, l.dir(), "HEAD")
			if err != nil {
				return nil, fmt.Errorf("ship: %w", err)
			}
			published, err := dryRunPublishedHead(ctx, l.dir(), remote, parent.Ref)
			if err != nil {
				return nil, err
			}
			if published != "" {
				onto, candidates = published, append([]string{published}, candidates...)
			}
		}
		base, err := stackFurthest(ctx, l.dir(), s.Head, candidates)
		if err != nil {
			return nil, err
		}
		if base == "" && !state[parent.Ref].Trunk && (branch != r.branch || r.onto == "") {
			if base, err = gtHeldParentHead(ctx, "ship", l.dir(), pin, branch, parent, onto); err != nil {
				return nil, err
			}
		}
		if base == "" {
			continue
		}
		s.Parents = []gtRef{{Ref: parent.Ref, SHA: base}}
		s.NeedsRestack = base != onto
		based[branch] = s
	}
	return based, nil
}

const dryRunKeptAncestor = "kept at its published head, where its open pull request merges as it stands"

func dryRunKeepMergeable(ctx context.Context, l lane, o shipOpts, state gtState, chain []string, r *shipDryRun) (gtState, error) {
	if o.noPush || o.tipOnly || o.restack {
		return state, nil
	}
	tr, err := gtTrunkRefOffline(ctx, l.dir(), "ship", r.trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	below := gtBottomUp(slices.DeleteFunc(slices.Clone(chain), func(name string) bool { return name == r.branch }))
	published := map[string]string{}
	for _, name := range below {
		if published[name], err = dryRunPublishedHead(ctx, l.dir(), tr.Remote(), name); err != nil {
			return nil, err
		}
	}
	replayed := slices.ContainsFunc(below, func(name string) bool { return published[name] != "" && published[name] != state[name].Head })
	if movers, _ := gtRestackPlan(state, below); len(movers) == 0 && !replayed {
		return state, nil
	}
	pin, err := gtTrunkHead(ctx, l.dir(), "ship", tr)
	if err != nil {
		return nil, err
	}
	prs, err := stackPRs(ctx, l.dir(), r.trunk, below)
	if err != nil {
		r.notes = append(r.notes, "ship: read the pull requests below "+r.branch+": "+err.Error()+" — a restack line may name a branch the run keeps at its published head")
		return state, nil
	}
	held := maps.Clone(state)
	kept := map[string]bool{r.trunk: true}
	inherits := map[string]bool{}
	for _, name := range below {
		s := state[name]
		if s.State != "" {
			continue
		}
		b := &stackRebaseBranch{Name: name, Parent: s.Parents[0].Ref, WasParent: s.Parents[0].Ref, Head: s.Head, Remote: published[name], PR: prs[name]}
		if inherits[name], err = stackInheritsTrunk(ctx, l.dir(), r.trunk, pin, b, inherits); err != nil {
			return nil, err
		}
		if inherits[name] {
			continue
		}
		if kept[name], err = stackKeepsAncestor(ctx, l.dir(), pin, b, kept[b.Parent], false, nil); err != nil {
			return nil, err
		}
		if kept[name] {
			s.State, s.Head = dryRunKeptAncestor, b.Head
			held[name] = s
		}
	}
	for _, name := range gtBottomUp(chain) {
		s := held[name]
		if parent := s.Parents[0].Ref; held[parent].Head != state[parent].Head {
			s.NeedsRestack = s.Parents[0].SHA != held[parent].Head
			held[name] = s
		}
	}
	return held, nil
}

func dryRunPublishedHead(ctx context.Context, dir render.Dir, remote, branch string) (string, error) {
	ref := "refs/remotes/" + remote + "/" + branch
	present, err := gitRefExists(ctx, dir, "ship", ref)
	if err != nil || !present {
		return "", err
	}
	return stackRevParse(ctx, dir, ref)
}

// dryRunMoves names every branch this ship rewrites, in both directions. The
// downstack half is the restack gt asks for, which moves parents whose pull
// requests are already open; the upstack half is what a commit onto this branch
// does to the branches above it, which the run never announces.
func dryRunMoves(ctx context.Context, l lane, pin gtTrunkPinned, state gtState, chain, parentLine []string, holders map[string]string, o shipOpts, r *shipDryRun) error {
	planned := gtBottomUp(chain)
	if o.tipOnly {
		r.notes = append(r.notes, "--tip-only ships "+r.branch+" on its base, or onto its parent's published head when the parent was rewritten, and pushes no ancestor")
		if o.noPush {
			return nil
		}
		planned = slices.DeleteFunc(planned, func(branch string) bool { return tipOnlyAncestor(o.tipOnly, r.branch, branch) })
	}
	planned = slices.DeleteFunc(planned, func(branch string) bool { return slices.Contains(parentLine, branch) })
	movers, held := gtRestackPlan(state, planned)
	for _, branch := range movers {
		why := "its parent moves under it"
		if state[branch].NeedsRestack {
			why = "graphite reads it as off its parent"
			if r.lane == "github-stack" {
				why = "native stack base differs from its parent"
			}
		}
		r.moves = append(r.moves, dryRunMove{
			branch: branch,
			head:   shortSHA(state[branch].Head),
			onto:   state[branch].Parents[0].Ref,
			base:   state[branch].Parents[0].SHA,
			holder: statusHolder(holders[branch], r.root),
			why:    why,
		})
	}
	frozen := make([]string, 0, len(held))
	for branch := range held {
		frozen = append(frozen, branch)
	}
	slices.Sort(frozen)
	for _, branch := range frozen {
		r.notes = append(r.notes, branch+" is "+held[branch]+", so the restack would leave it off its parent")
	}
	if o.noCommit || o.tipOnly || !strings.HasPrefix(r.place, "append") {
		return nil
	}
	up, err := gtUpstack("ship", state, r.branch)
	if err != nil {
		r.notes = append(r.notes, err.Error())
		return nil
	}
	carried := map[string]bool{r.branch: true}
	for _, branch := range up {
		parent := state[branch].Parents[0]
		if !carried[parent.Ref] {
			continue
		}
		if frozen := state[branch].State; frozen != "" {
			r.notes = append(r.notes, branch+" is "+frozen+", so the restack would leave it off its parent")
			continue
		}
		base, err := gtRestackFrom(ctx, "ship", l.dir(), pin, branch, parent, state[parent.Ref].Head)
		if err != nil {
			return err
		}
		carried[branch] = true
		r.moves = append(r.moves, dryRunMove{
			branch: branch,
			head:   shortSHA(state[branch].Head),
			onto:   parent.Ref,
			base:   base,
			holder: statusHolder(holders[branch], r.root),
			why:    "the commit moves " + r.branch + " under it",
		})
	}
	return nil
}

// dryRunRewrites names the paths a replay resolves anew: the ones this branch
// changed above the base it replays from that its parent has changed since.
// They are where a restack returns a different tree from the one measured — a
// generated file re-taken from the base, or a rename detector pairing a
// deletion below with an edit above.
func dryRunRewrites(ctx context.Context, l lane, r *shipDryRun) error {
	seen := map[string]bool{}
	for _, m := range r.moves {
		head, err := gtPlanHead(ctx, l.dir(), m.branch)
		if err != nil {
			return err
		}
		onto, err := gtPlanHead(ctx, l.dir(), m.onto)
		if err != nil {
			return err
		}
		above, err := dryRunDiffNames(ctx, l, m.base, head)
		if err != nil {
			return err
		}
		below, err := dryRunDiffNames(ctx, l, m.base, onto)
		if err != nil {
			return err
		}
		for _, path := range above {
			if slices.Contains(below, path) && !seen[path] {
				seen[path] = true
				r.rewrites = append(r.rewrites, path)
			}
		}
	}
	slices.Sort(r.rewrites)
	return nil
}

func dryRunDiffNames(ctx context.Context, l lane, from, to string) ([]string, error) {
	out, err := render.RunCLI(ctx, l.dir(), "git", []string{"diff", "--name-only", from, to})
	if err != nil {
		return nil, fmt.Errorf("ship: diff --name-only %s %s: %w", from, to, err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\n"), nil
}

func dryRunHeads(ctx context.Context, l lane, o shipOpts, state gtState, chain, parentLine []string, holders map[string]string, r *shipDryRun) error {
	if o.noPush {
		r.notes = append(r.notes, "--no-push moves no remote ref, so no pull request head moves")
		return nil
	}
	if o.tipOnly {
		r.pushes = append(r.pushes, r.branch)
	}
	moving := map[string]bool{r.branch: true}
	for _, m := range r.moves {
		moving[m.branch] = true
	}
	owner, name, err := gtRepoOwnerName(ctx, l, "ship")
	if err != nil {
		r.notes = append(r.notes, "graphite: "+err.Error())
		return nil
	}
	infos, err := gtAPI(ctx).PullRequestInfo(ctx, gtapi.PullRequestInfoRequest{
		RepoOwner:        owner,
		RepoName:         name,
		PRHeadRefNames:   gtBottomUp(chain),
		TrunkBranchNames: []string{r.trunk},
		Callsite:         "ccx",
	})
	if err != nil {
		r.notes = append(r.notes, "graphite: "+err.Error()+" — the pull request lines are unanswered, not empty")
		return nil
	}
	open := map[string]bool{}
	for _, pr := range infos {
		if pr.State != gtapi.PROpen {
			continue
		}
		open[pr.HeadRefName] = true
		if tipOnlyAncestor(o.tipOnly, r.branch, pr.HeadRefName) || slices.Contains(parentLine, pr.HeadRefName) {
			continue
		}
		r.prs = append(r.prs, dryRunPR{
			number: pr.PRNumber,
			branch: pr.HeadRefName,
			head:   shortSHA(state[pr.HeadRefName].Head),
			moves:  moving[pr.HeadRefName],
			holder: statusHolder(holders[pr.HeadRefName], r.root),
			author: pr.AuthorGithubHandle,
		})
	}
	slices.SortFunc(r.prs, func(a, b dryRunPR) int { return a.number - b.number })
	return dryRunCreates(ctx, l, o, state, chain, parentLine, open, r)
}

func dryRunForkOn(ctx context.Context, dir render.Dir, remote, base, branch string) (string, error) {
	refs, err := stackParentRefs(ctx, dir, remote, base)
	if err != nil {
		return "", err
	}
	forks := make([]string, 0, len(refs))
	for _, ref := range refs {
		fork, err := stackMergeBase(ctx, dir, gtRestackRef(branch), ref)
		if err != nil {
			return "", err
		}
		forks = append(forks, fork)
	}
	return stackFurthest(ctx, dir, gtRestackRef(branch), forks)
}

func dryRunCreates(ctx context.Context, l lane, o shipOpts, state gtState, chain, parentLine []string, open map[string]bool, r *shipDryRun) error {
	tr, err := gtTrunkRefOffline(ctx, l.dir(), "ship", r.trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		r.notes = append(r.notes, "no remote trunk ref is fetched yet, so the titles a submit would derive cannot be read without one")
		return nil
	}
	if err != nil {
		return err
	}
	stacked := map[string]bool{}
	for _, branch := range chain {
		stacked[branch] = true
	}
	for _, branch := range gtBottomUp(chain) {
		if open[branch] || len(state[branch].Parents) == 0 || tipOnlyAncestor(o.tipOnly, r.branch, branch) || slices.Contains(parentLine, branch) {
			continue
		}
		if o.noPR {
			r.creates = append(r.creates, branch+shipSep+"pushed, not submitted (--no-pr)")
			continue
		}
		base := state[branch].Parents[0].Ref
		from := string(tr.Ref())
		switch {
		case base == tr.Name():
		case !stacked[base] && base != o.parent:
			base = tr.Name()
		default:
			if from, err = dryRunForkOn(ctx, l.dir(), tr.Remote(), base, branch); err != nil {
				return err
			}
		}
		if branch == r.branch && r.fork != "" {
			from = r.fork
		}
		meta := r.meta[branch]
		var body []byte
		if meta.bodyPath != "" {
			if body, err = os.ReadFile(meta.bodyPath); err != nil {
				return fmt.Errorf("ship: --pr-body-file %s: %w", meta.bodyPath, err)
			}
		}
		text := string(body)
		if branch != r.branch && !(stackShipMeta{Title: meta.title, Body: &text}).complete() {
			r.creates = append(r.creates, branch+shipSep+"pushed, not submitted: no pull request opens without a prepared title and body")
			continue
		}
		title, prBody := meta.title, text
		if title == "" || meta.bodyPath == "" {
			derivedTitle, derivedBody, err := gtCreateMeta(ctx, l.dir(), "ship", branch, branch, from, base)
			if err != nil {
				r.refusals = append(r.refusals, err.Error())
				continue
			}
			title = cmp.Or(title, derivedTitle)
			if meta.bodyPath == "" {
				prBody = derivedBody
			}
		}
		if branch == r.branch && strings.TrimSpace(prBody) == "" {
			r.refusals = append(r.refusals, "ship: "+branch+" has no pull request, and ship opens none without a body — pass --pr-body-file <body.md>")
			continue
		}
		created := branch + shipSep + "opens a pull request titled " + strconv.Quote(title)
		if meta.bodyPath != "" {
			created += shipSep + "body from " + strconv.Quote(meta.bodyPath) + fmt.Sprintf(" (sha256 %x)", sha256.Sum256(body))
		}
		r.creates = append(r.creates, created)
	}
	return nil
}

func renderShipDryRun(r shipDryRun) string {
	var b strings.Builder
	line := func(label, value string) {
		fmt.Fprintf(&b, "%-*s%s\n", infoLabelWidth, label, value)
	}
	line("dry run", "nothing below was done")
	line("lane", r.lane)
	line("root", r.root)
	if r.branch != "" {
		line("branch", r.branch)
	}
	if r.trunk != "" {
		line("trunk", r.trunk)
	}
	if r.place != "" {
		line("lands", r.place)
	}
	if r.parent != "" {
		line("parent", r.parent+shipSep+r.because)
	}
	line("commit", dryRunScopeValue(r))
	for _, m := range r.moves {
		line("restack", dryRunMoveValue(m))
	}
	for _, branch := range r.pushes {
		line("push ref", branch)
	}
	for _, p := range r.prs {
		line("pr head", dryRunPRValue(p))
	}
	for _, c := range r.creates {
		line("pr new", c)
	}
	if len(r.rewrites) > 0 {
		line("rewrites", dryRunPathValue(r.rewrites))
	}
	for _, f := range r.refusals {
		line("refuses", f)
	}
	for _, n := range r.notes {
		line("note", n)
	}
	return b.String()
}

// dryRunScopeValue reports the named paths and the staged ones as two counts,
// never one, since the second set is the one nobody asked for.
func dryRunScopeValue(r shipDryRun) string {
	if len(r.named) == 0 && len(r.staged) == 0 {
		return "nothing to commit"
	}
	segs := []string{fmt.Sprintf("%d %s named", len(r.named), render.Plural(len(r.named), "file", "files"))}
	if len(r.named) > 0 {
		segs = append(segs, dryRunPathValue(r.named))
	}
	if len(r.staged) > 0 {
		verb := "left out: the commit names its own paths"
		if r.sweeps {
			verb = "refused: the graphite commit takes the whole index"
		}
		segs = append(segs, fmt.Sprintf("%d staged elsewhere (%s)", len(r.staged), verb), dryRunPathValue(r.staged))
	}
	return strings.Join(segs, shipSep)
}

func dryRunMoveValue(m dryRunMove) string {
	return strings.Join([]string{m.branch, m.head + " onto " + m.onto, "replays " + shortSHA(m.base) + ".." + m.head, m.holder, m.why}, shipSep)
}

func dryRunPRValue(p dryRunPR) string {
	fate := " force-pushed unchanged"
	if p.moves {
		fate = " moves"
	}
	segs := []string{fmt.Sprintf("#%d", p.number), p.branch, p.head + fate, p.holder}
	if p.author != "" {
		segs = append(segs, "author "+p.author)
	}
	return strings.Join(segs, shipSep)
}

func dryRunPathValue(paths []string) string {
	if len(paths) <= dryRunPaths {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(paths[:dryRunPaths], ", "), len(paths)-dryRunPaths)
}
