package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/cache"
	"github.com/yasyf/cc-context/internal/gtapi"
	"github.com/yasyf/cc-context/internal/gtmeta"
	"github.com/yasyf/cc-context/internal/nativemeta"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
)

const (
	// gtDiverged and its detail forms are gt 1.8.6's standing repo-wide
	// reminder, repeated whole on every invocation, that no flag, env var or
	// config suppresses. gtNoise matches these to drop it and nothing else.
	gtDiverged        = "The following branches have diverged from Graphite's tracking:"
	gtDivergedBullet  = "▸ "
	gtDivergedCause   = "This can happen when a Git command run outside of Graphite changes the commit history of a branch."
	gtDivergedTrack   = "You can use gt track <branch> to remediate a diverged branch."
	gtDivergedUntrack = "To silence reminders about a diverged branch, untrack it with gt untrack <branch>."
)

// gtRef is one parent entry in a gt state branch record.
type gtRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// gtBranchState is one branch's gt state entry. gt omits false/empty fields
// (a trunk entry is just {"trunk":true}), so every field tolerates zero.
type gtBranchState struct {
	Trunk        bool
	NeedsRestack bool `json:"needs_restack"`
	Head         string
	State        string
	Parents      []gtRef
}

// gtState is gt state's parsed output: branch name to its tracked state.
type gtState map[string]gtBranchState

type errGTUntracked struct{ Branch string }

func (e *errGTUntracked) Error() string {
	return "gt state has no parent for " + e.Branch
}

// gtReport re-emits the diagnostics gt printed to errW. It runs on the failure
// path too, and that is the point: every gt failure ship reports replaces gt's
// own sentence with a recovery step, so lines nobody re-emits are lines the
// person who ran ship never sees. A streamed run reports none — they already
// reached the terminal as gt wrote them.
func gtReport(ctx context.Context, errW io.Writer, r gtResult) error {
	blocks := gtUnseen(ctx, gtBlocks(r.Diagnostics()))
	if len(blocks) == 0 {
		return nil
	}
	if _, err := io.WriteString(errW, strings.Join(blocks, "\n")+"\n"); err != nil {
		return fmt.Errorf("ship: report gt diagnostics: %w", err)
	}
	return nil
}

type gtSeenKey struct{}

// gtDedupe scopes a set of already-reported diagnostics to ctx. One ship makes
// four or five gt calls, and gt repeats its repo-wide complaints on every one.
func gtDedupe(ctx context.Context) context.Context {
	return context.WithValue(ctx, gtSeenKey{}, map[string]bool{})
}

func gtUnseen(ctx context.Context, blocks []string) []string {
	seen, ok := ctx.Value(gtSeenKey{}).(map[string]bool)
	if !ok {
		return blocks
	}
	unseen := blocks[:0]
	for _, block := range blocks {
		if seen[block] {
			continue
		}
		seen[block] = true
		unseen = append(unseen, block)
	}
	return unseen
}

func gtStateQuery(ctx context.Context, dir render.Dir, prefix string) (gtState, error) {
	return gtStateQueryFocused(ctx, dir, prefix, "")
}

func gtStateQueryFocused(ctx context.Context, dir render.Dir, prefix, branch string) (gtState, error) {
	commonDir, err := gtCommonDir(ctx, dir, prefix)
	if err != nil {
		return nil, err
	}
	return gtStateAtFocused(ctx, commonDir, prefix, branch, "")
}

func gtStateAt(ctx context.Context, commonDir, prefix string) (gtState, error) {
	return gtStateAtFocused(ctx, commonDir, prefix, "", "")
}

func gtStateAtFocused(ctx context.Context, commonDir, prefix, branch, parent string) (gtState, error) {
	if err := gtmeta.ConvertOnto(ctx, commonDir, branch, parent); err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	read := gtmeta.ReadOriginOrphans
	full := true
	if branch != "" {
		full = false
		branches := []string{branch}
		if parent != "" {
			branches = append(branches, parent)
		}
		read = func(ctx context.Context, commonDir string) (gtmeta.State, []gtmeta.Orphan, error) {
			return gtmeta.ReadOriginOrphansForBranches(ctx, commonDir, branches)
		}
	}
	tracked, orphans, err := read(ctx, commonDir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	if branch != "" {
		if _, known := tracked[branch]; !known && !slices.ContainsFunc(orphans, func(o gtmeta.Orphan) bool { return o.Branch == branch }) {
			full = true
			read = gtmeta.ReadOriginOrphans
			tracked, orphans, err = read(ctx, commonDir)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prefix, err)
			}
		}
		orphans, err = gtRelatedOrphans(ctx, commonDir, prefix, tracked, orphans, branch, parent)
		if err != nil {
			return nil, err
		}
	}
	adopted, err := gtAdoptOrphans(ctx, commonDir, prefix, tracked, orphans)
	if err != nil {
		return nil, err
	}
	if adopted {
		if tracked, _, err = read(ctx, commonDir); err != nil {
			return nil, fmt.Errorf("%s: %w", prefix, err)
		}
	}
	_, branchTracked := tracked[branch]
	_, parentTracked := tracked[parent]
	if !full && (!branchTracked || (parent != "" && !parentTracked)) {
		if tracked, _, err = gtmeta.ReadOriginOrphans(ctx, commonDir); err != nil {
			return nil, fmt.Errorf("%s: %w", prefix, err)
		}
	}
	return gtBranchStates(tracked), nil
}

func gtRequestedState(ctx context.Context, commonDir, prefix string, branches []string, read func(context.Context, string, []string) (gtmeta.State, []gtmeta.Orphan, error)) (gtState, error) {
	if err := gtmeta.Convert(ctx, commonDir, branches...); err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	tracked, orphans, err := read(ctx, commonDir, branches)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	selected := map[string]gtmeta.Orphan{}
	for _, branch := range branches {
		if _, known := tracked[branch]; !known && !slices.ContainsFunc(orphans, func(o gtmeta.Orphan) bool { return o.Branch == branch }) {
			continue
		}
		related, err := gtRelatedOrphans(ctx, commonDir, prefix, tracked, orphans, branch, "")
		if err != nil {
			return nil, err
		}
		for _, orphan := range related {
			selected[orphan.Branch] = orphan
		}
	}
	var related []gtmeta.Orphan
	for _, branch := range slices.Sorted(maps.Keys(selected)) {
		related = append(related, selected[branch])
	}
	adopted, err := gtAdoptOrphans(ctx, commonDir, prefix, tracked, related)
	if err != nil {
		return nil, err
	}
	if adopted {
		if tracked, _, err = read(ctx, commonDir, branches); err != nil {
			return nil, fmt.Errorf("%s: %w", prefix, err)
		}
	}
	return gtBranchStates(tracked), nil
}

func gtBranchStates(tracked gtmeta.State) gtState {
	state := make(gtState, len(tracked))
	for branch, s := range tracked {
		entry := gtBranchState{Trunk: s.Trunk, NeedsRestack: s.NeedsRestack, Head: s.Head, State: s.State}
		for _, parent := range s.Parents {
			entry.Parents = append(entry.Parents, gtRef{Ref: parent.Ref, SHA: parent.SHA})
		}
		state[branch] = entry
	}
	return state
}

func gtRelatedOrphans(ctx context.Context, commonDir, prefix string, tracked gtmeta.State, orphans []gtmeta.Orphan, branch, parent string) ([]gtmeta.Orphan, error) {
	byBranch := make(map[string]gtmeta.Orphan, len(orphans))
	for _, orphan := range orphans {
		byBranch[orphan.Branch] = orphan
	}
	seeds := []string{branch, parent}
	if _, known := tracked[branch]; !known && byBranch[branch].Branch == "" && parent == "" && len(orphans) > 0 {
		var refs strings.Builder
		for _, orphan := range orphans {
			refs.WriteString(gtRestackRef(orphan.Branch) + "\n")
		}
		out, err := render.RunCLIStdin(ctx, render.Dir(commonDir), "git", []string{"for-each-ref", "--merged=" + gtRestackRef(branch), "--format=%(refname:lstrip=2)", "--stdin"}, []byte(refs.String()))
		if err != nil {
			return nil, fmt.Errorf("%s: list orphan ancestors of %s: %w", prefix, branch, err)
		}
		seeds = append(seeds, strings.Fields(out)...)
	}
	selected := make(map[string]bool)
	for _, seed := range seeds {
		for name := seed; name != "" && !selected[name]; {
			selected[name] = true
			if orphan, ok := byBranch[name]; ok {
				name = orphan.Parent
			} else if state, ok := tracked[name]; ok && len(state.Parents) > 0 {
				name = state.Parents[0].Ref
			} else {
				break
			}
		}
	}
	relevant := make([]gtmeta.Orphan, 0, len(selected))
	for _, orphan := range orphans {
		if selected[orphan.Branch] {
			relevant = append(relevant, orphan)
		}
	}
	return relevant, nil
}

// gtAdoptOrphans re-records onto trunk each branch whose parent's ref was
// deleted after the parent landed, the equivalent of gt track -p <trunk>. A
// parent revision the remote trunk holds, as an ancestor or as the content a
// squash carried, is one that landed; any other orphan is left as it is.
func gtAdoptOrphans(ctx context.Context, commonDir, prefix string, tracked gtmeta.State, orphans []gtmeta.Orphan) (bool, error) {
	if len(orphans) == 0 {
		return false, nil
	}
	trunk := ""
	for name, s := range tracked {
		if s.Trunk {
			trunk = name
		}
	}
	dir := render.Dir(commonDir)
	remote := "refs/remotes/origin/" + trunk
	present, err := gitRefExists(ctx, dir, prefix, remote)
	if err != nil || !present {
		return false, err
	}
	moves := map[string]string{}
	for _, o := range orphans {
		landed, err := gtLandedIn(ctx, dir, prefix, o.ParentRevision, remote)
		if err != nil {
			return false, err
		}
		if landed {
			moves[o.Branch] = trunk
		}
	}
	if err := gtmeta.Reparent(ctx, commonDir, moves); err != nil {
		return false, fmt.Errorf("%s: %w", prefix, err)
	}
	return len(moves) > 0, nil
}

// gtLandedIn reports whether trunk already holds rev: as an ancestor, or as a
// squash whose merge into trunk changes nothing.
func gtLandedIn(ctx context.Context, dir render.Dir, prefix, rev, trunk string) (bool, error) {
	if rev == "" {
		return false, nil
	}
	held, err := gitIsAncestor(ctx, dir, prefix, rev, trunk)
	if err != nil {
		if _, missing := render.RunCLI(ctx, dir, "git", []string{"cat-file", "-e", rev + "^{commit}"}); missing != nil {
			return false, nil
		}
		return false, err
	}
	if held {
		return true, nil
	}
	merged, code, _, err := render.RunCLIExitCode(ctx, dir, "git", []string{"merge-tree", "--write-tree", trunk, rev})
	if err != nil || code != 0 {
		return false, err
	}
	tree, err := render.RunCLI(ctx, dir, "git", []string{"rev-parse", trunk + "^{tree}"})
	if err != nil {
		return false, fmt.Errorf("%s: git rev-parse %s^{tree}: %w", prefix, trunk, err)
	}
	return strings.TrimSpace(strings.SplitN(merged, "\n", 2)[0]) == strings.TrimSpace(tree), nil
}

func gtCommonDir(ctx context.Context, dir render.Dir, prefix string) (string, error) {
	argv := []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}
	out, err := render.RunCLI(ctx, dir, "git", argv)
	if err != nil {
		return "", fmt.Errorf("%s: git rev-parse --git-common-dir: %w", prefix, err)
	}
	return strings.TrimSpace(out), nil
}

// gtCache memoizes one run's reads of gt's metadata: the git common dir, which
// never moves, and the tracked state at it, which does. A ship otherwise re-reads
// that state once per caller that asks — six times over for an untracked branch
// that needs a restack. It never persists beyond the run.
type gtCache struct {
	dir       render.Dir
	prefix    string
	commonDir string
	state     gtState

	checkoutCommonDir string

	restack *stackRebaseRun
	focus   string
	parent  string
}

func newGTCache(l lane, prefix string) *gtCache {
	return &gtCache{dir: l.dir(), prefix: prefix, checkoutCommonDir: l.checkout.CommonDir}
}

func gitCommonDirOverridden(ctx context.Context) bool {
	if _, set := os.LookupEnv("GIT_COMMON_DIR"); set {
		return true
	}
	for _, entry := range render.EnvFrom(ctx) {
		if strings.HasPrefix(entry, "GIT_DIR=") || strings.HasPrefix(entry, "GIT_COMMON_DIR=") {
			return true
		}
	}
	return false
}

// common resolves the git common dir on the first read that needs one, rather
// than when the cache is built: a run that never reads gt's metadata should not
// pay the lookup, and resolving it eagerly would put it ahead of the branch
// lookup whose failure names the more useful command.
func (c *gtCache) common(ctx context.Context) (string, error) {
	if c.commonDir == "" {
		commonDir := c.checkoutCommonDir
		if gitCommonDirOverridden(ctx) {
			commonDir = ""
		}
		if commonDir == "" {
			var err error
			commonDir, err = gtCommonDir(ctx, c.dir, c.prefix)
			if err != nil {
				return "", err
			}
		}
		c.commonDir = commonDir
	}
	return c.commonDir, nil
}

// at answers from the memo, reading gt's metadata on a miss.
func (c *gtCache) at(ctx context.Context) (gtState, error) {
	if c.state != nil {
		return c.state, nil
	}
	commonDir, err := c.common(ctx)
	if err != nil {
		return nil, err
	}
	state, err := gtStateAtFocused(ctx, commonDir, c.prefix, c.focus, c.parent)
	if err != nil {
		return nil, err
	}
	c.state = state
	return state, nil
}

// forget drops the memoized state, which every step that moves a head or
// rewrites gt's rows must do: a state read before one names refs that have since
// moved, and every reader downstream takes it for the truth.
func (c *gtCache) forget() { c.state = nil }

// gtTrunkBranch returns the one branch state marks Trunk.
func gtTrunkBranch(prefix string, state gtState) (string, error) {
	for name, s := range state {
		if s.Trunk {
			return name, nil
		}
	}
	return "", fmt.Errorf("%s: gt state named no trunk branch", prefix)
}

func gtTrunkForBranch(prefix string, state gtState, branch string) (string, error) {
	for range len(state) {
		entry, known := state[branch]
		if !known {
			break
		}
		if entry.Trunk {
			return branch, nil
		}
		if len(entry.Parents) == 0 {
			break
		}
		branch = entry.Parents[0].Ref
	}
	return gtTrunkBranch(prefix, state)
}

// gtDownstack walks branch to trunk via each entry's first parent, returning
// every branch visited (branch first), excluding trunk. Any entry gt marks
// trunk ends the walk.
func gtDownstack(prefix string, state gtState, branch, trunk string) ([]string, error) {
	var chain []string
	seen := make(map[string]bool)
	cur := branch
	for cur != trunk && !state[cur].Trunk {
		if seen[cur] {
			return nil, fmt.Errorf("%s: gt state parent chain cycles at %s", prefix, cur)
		}
		seen[cur] = true
		chain = append(chain, cur)
		s, ok := state[cur]
		switch {
		case ok && len(s.Parents) > 0:
			cur = s.Parents[0].Ref
		case cur == branch:
			return nil, fmt.Errorf("%s: %w", prefix, &errGTUntracked{Branch: cur})
		default:
			return nil, fmt.Errorf("%s: gt state has no parent for %s, an ancestor of %s — the stack is unresolvable; repair its parent with gt track %s, then run ccx vcs stack submit", prefix, cur, branch, cur)
		}
	}
	return chain, nil
}

func gtStackChain(ctx context.Context, c *gtCache, branch string) (gtState, []string, error) {
	state, err := c.at(ctx)
	if err != nil {
		return nil, nil, err
	}
	trunk, err := gtTrunkBranch(c.prefix, state)
	if err != nil {
		return nil, nil, err
	}
	if branch == trunk {
		return state, nil, nil
	}
	chain, err := gtDownstack(c.prefix, state, branch, trunk)
	if err != nil {
		return nil, nil, err
	}
	return state, chain, nil
}

// stackBranches lists the current downstack chain — current branch first, up
// to (excluding) trunk — or nil when the current branch is trunk.
func stackBranches(ctx context.Context, c *gtCache) ([]string, error) {
	branch, err := gitCurrentBranch(ctx, c.dir, c.prefix)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		return nil, fmt.Errorf("%s: detached HEAD; no stack to resolve", c.prefix)
	}
	if c.focus != branch {
		c.focus, c.parent = branch, ""
		c.forget()
	}
	_, chain, err := gtStackChain(ctx, c, branch)
	return chain, err
}

func shipPreflightGT(ctx context.Context, errW io.Writer, l lane, o shipOpts, c *gtCache) (plan branchPlan, seg string, err error) {
	var undo *gtMoveUndo
	defer func() {
		if err != nil && undo != nil {
			err = undo.restore(ctx, l, c, err)
		}
	}()
	branch, err := shipBranch(ctx, l.dir(), o)
	if err != nil {
		return branchPlan{}, "", err
	}
	c.focus, c.parent = branch, o.parent
	state, err := c.at(ctx)
	if err != nil {
		return branchPlan{}, "", err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return branchPlan{}, "", err
	}

	if err := gtTrunkFlagRefusal(o, branch, trunk); err != nil {
		return branchPlan{}, "", err
	}

	repo, err := shipTrunkRepo(ctx, l, o, branch, trunk)
	if err != nil {
		return branchPlan{}, "", err
	}
	plan, err = resolveBranchPlan(l, repo, o, branch, trunk)
	if err != nil {
		return branchPlan{}, "", err
	}
	if branch == "" || branch == trunk {
		return plan, "", nil
	}
	switch cut, err := gtCutFromTrunk(ctx, l.dir(), o, plan, state, branch, trunk); {
	case err != nil:
		return branchPlan{}, "", err
	case cut:
		plan.moveOntoParent, plan.commitBeforeMove = true, true
		return plan, "", nil
	}
	if o.parent, err = gtOffLandedParent(ctx, errW, l, o, plan, state, branch, trunk); err != nil {
		return branchPlan{}, "", err
	}
	plan.parent = o.parent

	moves := false
	switch s, tracked := state[branch]; {
	case !tracked && o.parent != "":
		err = gtAdoptRefusal(ctx, l, o, state, branch, o.parent, c)
		moves = true
	case !tracked:
		head, headErr := gtRestackHead(ctx, "ship", l.dir(), branch)
		if headErr != nil {
			return branchPlan{}, "", headErr
		}
		var adopted gtState
		if adopted, seg, err = gtTrack(ctx, errW, l, o, branch, c); err != nil {
			break
		}
		state = adopted
		moved, movedErr := gtRestackHead(ctx, "ship", l.dir(), branch)
		if movedErr != nil {
			return branchPlan{}, seg, movedErr
		}
		if moved != head {
			undo = &gtMoveUndo{branch: branch, parent: state[branch].Parents[0].Ref, head: head, moved: moved}
		}
	case plan.action != branchCreate && o.parent != "" && s.Parents[0].Ref != o.parent:
		_, err = gtReparentRefusal(ctx, l, o, state, branch, o.parent, c)
		moves = true
	}
	if plan.commitBeforeMove, err = gtCommitBeforeMove(ctx, l, o, plan, err); err != nil {
		return branchPlan{}, "", err
	}
	nativeMoves, planned, err := nativeStackParents(ctx, l, state, nativeStackFrom(state, branch, o.parent), "origin", true)
	if err != nil {
		return branchPlan{}, "", err
	}
	recorded, err := nativeStackRecord(ctx, c, state, nativeMoves)
	seg += recorded
	if err != nil {
		return branchPlan{}, seg, err
	}
	state = planned
	plan.undo = undo
	if moves || plan.commitBeforeMove {
		plan.moveOntoParent = true
		return plan, seg, nil
	}
	plan.needsRestack, err = gtNeedsRestack(state, branch, trunk)
	return plan, seg, err
}

// gtOffLandedParent is the parent a pushing ship moves branch onto when the one
// gt records is another lane's and its pull request landed: trunk, as --parent
// <trunk> would, replaying only the commits above the head branch was cut from.
// The submit leaves another lane's branch out of its push and bases the pull
// request on it, and a landing deletes that branch.
func gtOffLandedParent(ctx context.Context, errW io.Writer, l lane, o shipOpts, plan branchPlan, state gtState, branch, trunk string) (string, error) {
	s, tracked := state[branch]
	if !tracked || o.noPush || o.allLanes || plan.action == branchCreate {
		return o.parent, nil
	}
	parent := s.Parents[0].Ref
	if parent == trunk || o.parent != "" && o.parent != parent {
		return o.parent, nil
	}
	others, err := stackOtherLanes(ctx, l.dir(), "ship", branch, []string{parent})
	if err != nil || !others[parent] {
		return o.parent, err
	}
	pr, err := stackLandedParent(ctx, l.dir(), "ship", trunk, parent)
	if err != nil || pr == nil {
		return o.parent, err
	}
	_, err = fmt.Fprintf(errW, "ship: %s's pull request #%d landed, so %s moves onto %s and its pull request bases there\n", parent, pr.Number, branch, trunk)
	return trunk, err
}

func gtCutFromTrunk(ctx context.Context, dir render.Dir, o shipOpts, plan branchPlan, state gtState, branch, trunk string) (bool, error) {
	if _, tracked := state[branch]; tracked || o.parent != "" || !gtCreates(o, plan) {
		return false, nil
	}
	head, base, root, err := gtRootBase(ctx, dir, branch, trunk)
	return root && base == head, err
}

// gtNeedsRestack reports whether any branch of branch's downstack is off its
// parent.
func gtNeedsRestack(state gtState, branch, trunk string) (bool, error) {
	chain, err := gtDownstack("ship", state, branch, trunk)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(chain, func(b string) bool { return state[b].NeedsRestack }), nil
}

// gtMoveOntoParent applies the move the preflight cleared: an untracked branch
// is adopted onto --parent, a tracked one re-parented onto it. It runs after
// every other preflight refusal, and returns the record a later refusal puts
// the branch back from.
func gtMoveOntoParent(ctx context.Context, errW io.Writer, l lane, o shipOpts, c *gtCache, fetch *gtTrunkFetch) (string, bool, *gtMoveUndo, error) {
	if fetch != nil {
		if _, err := fetch.join(); err != nil {
			return "", false, nil, err
		}
	}
	branch, err := shipBranch(ctx, l.dir(), o)
	if err != nil {
		return "", false, nil, err
	}
	state, err := c.at(ctx)
	if err != nil {
		return "", false, nil, err
	}
	undo := &gtMoveUndo{branch: branch, parent: o.parent}
	if undo.head, err = gtRestackHead(ctx, "ship", l.dir(), branch); err != nil {
		return "", false, nil, err
	}
	var seg string
	if s, tracked := state[branch]; tracked {
		undo.from, undo.base = s.Parents[0].Ref, s.Parents[0].SHA
		state, seg, err = gtReparent(ctx, errW, l, o, branch, o.parent, c)
	} else {
		state, seg, err = gtTrack(ctx, errW, l, o, branch, c)
	}
	if err != nil {
		return "", false, nil, err
	}
	if undo.moved, err = gtRestackHead(ctx, "ship", l.dir(), branch); err != nil {
		return "", false, nil, err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return "", false, nil, err
	}
	needsRestack, err := gtNeedsRestack(state, branch, trunk)
	return seg, needsRestack, undo, err
}

type gtMoveUndo struct {
	branch, parent string
	head, moved    string
	from, base     string
}

func (u *gtMoveUndo) restore(ctx context.Context, l lane, c *gtCache, err error) error {
	head, headErr := gtRestackHead(ctx, "ship", l.dir(), u.branch)
	if headErr != nil {
		return errors.Join(err, headErr)
	}
	if head != u.moved {
		return fmt.Errorf("%w\nship: %s stays on %s at %.12s, past the move — it was at %.12s before it", err, u.branch, u.parent, head, u.head)
	}
	if head != u.head {
		holders, holdersErr := vcs.BranchHolders(ctx, l.checkout)
		if holdersErr != nil {
			return errors.Join(err, holdersErr)
		}
		if _, alignErr := gtRestackAlign(ctx, "ship", holders, []restackMove{{branch: u.branch, head: u.head, parent: u.from, previous: head}}); alignErr != nil {
			return fmt.Errorf("%w\nship: %s stays on %s at %.12s — its working copy could not be put back at %.12s: %w", err, u.branch, u.parent, head, u.head, alignErr)
		}
		if _, moveErr := render.RunCLI(ctx, l.dir(), "git", []string{"update-ref", gtRestackRef(u.branch), u.head, head}); moveErr != nil {
			return errors.Join(err, fmt.Errorf("ship: put %s back at %.12s: %w", u.branch, u.head, moveErr))
		}
	}
	commonDir, commonErr := c.common(ctx)
	if commonErr != nil {
		return errors.Join(err, commonErr)
	}
	c.forget()
	if u.from == "" {
		if forgetErr := gtmeta.Forget(ctx, commonDir, []string{u.branch}); forgetErr != nil {
			return errors.Join(err, forgetErr)
		}
		return fmt.Errorf("%w\nship: put %s back at %.12s, untracked as it was before the move onto %s", err, u.branch, u.head, u.parent)
	}
	if recordErr := errors.Join(gtmeta.Reparent(ctx, commonDir, map[string]string{u.branch: u.from}), gtmeta.RecordRestacked(ctx, commonDir, map[string]string{u.branch: u.base})); recordErr != nil {
		return errors.Join(err, recordErr)
	}
	return fmt.Errorf("%w\nship: put %s back at %.12s on %s, where it was before the move onto %s", err, u.branch, u.head, u.from, u.parent)
}

// gtTrunkFlagRefusal is the refusal a flag earns on trunk in the graphite lane,
// and nil where it earns none. It is a pure predicate over state both callers
// already hold, so --dry-run reports the same refusal the run would make
// without reaching the preflight that makes it.
func gtTrunkFlagRefusal(o shipOpts, branch, trunk string) error {
	if branch != trunk {
		return nil
	}
	switch {
	case o.noCommit:
		return refuse("ship: --no-commit on trunk is refused in the graphite lane — there is no stacked branch to submit")
	case o.amend:
		return refuse("ship: --amend on trunk is refused in the graphite lane — create a stacked branch instead (gt create)")
	}
	return nil
}

func gtResumeCmd(o shipOpts) string {
	if o.noPush {
		return ""
	}
	argv := []string{"ccx vcs ship --no-commit"}
	if o.tipOnly {
		argv = append(argv, "--tip-only")
	}
	if o.draft {
		argv = append(argv, "--draft")
	}
	if o.publish {
		argv = append(argv, "--publish")
	}
	for _, value := range o.prTitle {
		argv = append(argv, "--pr-title "+strconv.Quote(value))
	}
	for _, value := range o.prTitleFile {
		argv = append(argv, "--pr-title-file "+strconv.Quote(value))
	}
	for _, value := range o.prBodyFile {
		argv = append(argv, "--pr-body-file "+strconv.Quote(value))
	}
	if o.replacePRText {
		argv = append(argv, "--replace-pr-text")
	}
	for _, branch := range o.newPRs {
		argv = append(argv, "--new-pr "+strconv.Quote(branch))
	}
	return strings.Join(argv, " ")
}

// gtStuckSuffix states what the run left behind and how to pick it back up. A
// --no-commit run cut nothing, so the same invocation is the way back in and
// naming a resume line would only restate the command the caller just ran.
func gtStuckSuffix(o shipOpts) string {
	if o.noCommit {
		return ". Nothing was committed and the working copy is untouched, so re-run this same command once it is fixed."
	}
	resume := gtResumeCmd(o)
	if resume == "" {
		return ". The commit already landed and nothing was pushed, so there is nothing left to re-run."
	}
	return ". The commit already landed, so a plain re-run refuses as an empty commit — submit it with: " + resume
}

// gtSubmit is one submit's parameters, shared by ship and stack submit: which
// command is speaking, what its refusals append about the work already done,
// and the two switches gt's own --draft and --no-verify flags map to. draft
// sets the state of every pull request the submit opens and converts the tip's
// open one, or every open one under draftAll; a nil draft opens pull requests
// published and leaves every open one's draft state as it stands.
type gtSubmit struct {
	native      bool
	prefix      string
	suffix      string
	draft       *bool
	draftAll    bool
	noVerify    bool
	leases      map[string]string
	trunkHead   string
	publication *stackRebaseRun
	otherLanes  []string
	shipTip     string
	prepared    map[string]stackShipMeta
	noPR        bool
	target      shipTarget
}

type shipTarget struct {
	branch  string
	head    string
	remote  string
	adopted string
}

func shipReadTarget(ctx context.Context, dir render.Dir, branch string) (shipTarget, error) {
	local, tracking := "refs/heads/"+branch, "refs/remotes/origin/"+branch
	out, err := render.RunCLI(ctx, dir, "git", []string{"for-each-ref", "--format=%(refname) %(objectname)", local, tracking})
	if err != nil {
		return shipTarget{}, fmt.Errorf("ship: git for-each-ref %s %s: %w", local, tracking, err)
	}
	t := shipTarget{branch: branch}
	for line := range strings.Lines(out) {
		switch ref, sha, _ := strings.Cut(strings.TrimSpace(line), " "); ref {
		case local:
			t.head = sha
		case tracking:
			t.remote = sha
		}
	}
	if t.head == "" {
		return shipTarget{}, refuse("ship: --branch %s names no local branch", branch)
	}
	return t, nil
}

func (t *shipTarget) held(head string) error {
	if head != t.head {
		return refuse("ship: %s moved from %.12s to %.12s while ship read it — ship again once the working copy holding it is done with it", t.branch, t.head, head)
	}
	return nil
}

// settle checks the target against origin's live head. A head origin moved
// to that the local branch already holds, as a raw force-push of this branch
// leaves it before any fetch, becomes the lease in place of the one this
// repository last saw; a head carrying commits the branch lacks is refused.
func (t *shipTarget) settle(ctx context.Context, dir render.Dir, head, remote string) error {
	if err := t.held(head); err != nil || remote == t.remote {
		return err
	}
	if remote != "" {
		holds, err := gitIsAncestor(ctx, dir, "ship", remote, head)
		if err != nil {
			return err
		}
		if holds {
			t.adopted = fmt.Sprintf("ship: adopted origin's %s at %.12s as the lease in place of the %.12s this repository last saw; %s already holds it", t.branch, remote, cmp.Or(t.remote, "nothing"), t.branch)
			t.remote = remote
			return nil
		}
	}
	return refuse("ship: origin's %s is at %.12s, not the %.12s this repository last saw, and holds commits %s lacks — fetch it and fold in what it added, then ship again", t.branch, cmp.Or(remote, "nothing"), cmp.Or(t.remote, "nothing"), t.branch)
}

func gtPinTarget(s gtSubmit, plan []gtSubmitBranch) error {
	for i, b := range plan {
		switch {
		case b.name != s.target.branch:
			return refuse("%s: --branch %s pushes only %s, and this submit would push %s too — ship it from a working copy holding it", s.prefix, s.target.branch, s.target.branch, b.name)
		case s.publication == nil:
			if err := s.target.held(b.head); err != nil {
				return err
			}
		}
		plan[i].lease, plan[i].leaseSet = s.target.remote, true
	}
	return nil
}

func shipDraft(o shipOpts) *bool {
	if !o.draft && !o.publish {
		return nil
	}
	return &o.draft
}

func (s gtSubmit) createDraft() *bool {
	if s.draft == nil {
		return new(false)
	}
	return s.draft
}

func (s gtSubmit) updateDraft(tip string) func(branch string) *bool {
	return func(branch string) *bool {
		if s.draftAll || branch == tip {
			return s.draft
		}
		return nil
	}
}

func gtStuck(prefix, problem, suffix string) string {
	return prefix + ": " + problem + suffix
}

func gtRestack(ctx context.Context, l lane, suffix, branch string, restack bool, c *gtCache) (string, error) {
	state, chain, err := gtStackChain(ctx, c, branch)
	if err != nil {
		return "", err
	}
	commonDir, err := c.common(ctx)
	if err != nil {
		return "", err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return "", err
	}
	if state, err = gtOnParentHead(ctx, l.dir(), state, chain); err != nil {
		return "", err
	}
	if state, err = gtHoldPublished(ctx, l.dir(), state, chain); err != nil {
		return "", err
	}
	if !restack {
		if state, err = gtHoldOnTrunk(ctx, l.dir(), state, chain, trunk); err != nil {
			return "", err
		}
	}
	result, err := gtRestackChain(ctx, "ship", l.checkout, l.dir(), commonDir, state, gtBottomUp(chain), false)
	c.forget()
	if err != nil {
		var conflict *errRestackConflict
		if errors.As(err, &conflict) {
			return "", errors.New(gtStuck("ship", gtRestackStopped(err, conflict), suffix))
		}
		return "", err
	}
	state, chain, err = gtStackChain(ctx, c, branch)
	if err != nil {
		return "", err
	}
	if state, err = gtOnParentHead(ctx, l.dir(), state, chain); err != nil {
		return "", err
	}
	var segs, left []string
	for _, b := range chain {
		if !state[b].NeedsRestack {
			continue
		}
		switch held := result.held[b]; {
		case held == gtHeldOnTrunk:
			segs = append(segs, fmt.Sprintf("kept %s on %s@%.12s — --restack replays it onto %s's head", b, trunk, state[b].Parents[0].SHA, trunk))
		case b == branch && held == gtHeldPublished:
			segs = append(segs, gtKeptOffMovedParent(b, state[b].Parents[0].Ref))
		case strings.HasPrefix(held, gtHeldElsewhere) || held == gtHeldPublished:
			left = append(left, b+" ("+held+")")
		default:
			return "", errors.New(gtStuck("ship", gtOffParent(b, held), suffix))
		}
	}
	if len(left) > 0 {
		segs = append(segs, "left "+strings.Join(left, ", ")+" off its parent for its own lane to restack")
	}
	if len(result.moved) > 0 || len(segs) == 0 {
		segs = append([]string{gtRestackSegment(result)}, segs...)
	}
	return strings.Join(segs, " · "), nil
}

func gtKeptOffMovedParent(branch, parent string) string {
	return "kept " + branch + " on its published base though " + parent + " moved — run ccx vcs stack rebase to replay it onto " + parent
}

// gtRestackStopped leads with the failure that explains the rest and still
// carries the rest. A conflict stops the replay, but the alignment and metadata
// passes run anyway, and a working copy left stale or a database left disagreeing
// with the refs is not something to hide behind the conflict that caused it.
func gtRestackStopped(err error, lead error) string {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return lead.Error()
	}
	problem := lead.Error()
	for _, also := range joined.Unwrap() {
		if also != nil && !errors.Is(also, lead) {
			problem += "; also " + also.Error()
		}
	}
	return problem
}

// gtOffParent explains a branch the restack left where it was. A branch gt is
// holding — gt freeze, a merge in progress — is one the restack was never
// allowed to move, and saying so is the difference between a state the user
// chose and a failure. Anything else is a branch gt still reads as unrestacked
// after a pass that should have moved it, which nothing here can explain.
func gtOffParent(branch, held string) string {
	if held != "" {
		return branch + " is " + held + ", so the restack left it off its parent — release it, or run ccx vcs stack submit"
	}
	return "restack left " + branch + " off its parent — run ccx vcs stack submit"
}

// gtTrack adopts an untracked branch, reporting the parent it landed on. gt
// track -f "sets the parent to the most recent tracked ancestor of the branch
// being tracked to skip prompts" and takes precedence over --parent, so a branch
// cut off another feature branch is adopted onto it and gt submit then publishes
// that unrelated branch too; --parent therefore drops -f, and either way the
// resolved parent is read back out of gt state and named in the report.
//
// A track that fails is reported as the one step that fixes it, so gt's own
// sentence would otherwise vanish twice over: the advice replaces it, and a
// canned message hides it from errors.Is. Both are kept — the diagnostics reach
// errW, and gt's failure stays the advice's cause.
//
// A --parent gt track would refuse, because the parent was rewritten after the
// branch was cut from it, first has the branch's own commits replayed onto it.
func gtTrack(ctx context.Context, errW io.Writer, l lane, o shipOpts, branch string, c *gtCache) (gtState, string, error) {
	chained := ""
	if o.parent == "" {
		recorded, err := gtNativeTrackParent(ctx, l, branch)
		if err != nil {
			return nil, "", err
		}
		o.parent = recorded.base
	}
	if o.parent == "" {
		parent, stacked, err := gtTrunkParent(ctx, l, c, branch)
		if err != nil {
			return nil, "", err
		}
		if stacked {
			if parent, err = gtInferParent(ctx, c, branch); err != nil {
				return nil, "", err
			}
		}
		if parent != "" {
			state, err := c.at(ctx)
			if err != nil {
				return nil, "", err
			}
			if parent, chained, err = gtAdoptBelow(ctx, c.dir, "ship", state, parent, branch); err != nil {
				return nil, "", err
			}
			if chained != "" {
				c.forget()
			}
		}
		o.parent = parent
	}
	argv := []string{"track", branch, "-f", "--no-interactive"}
	replayed, adopted := "", ""
	untracked := fmt.Errorf("ship: gt track could not adopt %s — name the branch it was cut from with --parent <branch>, or pass --no-gt", branch)
	if o.parent != "" {
		argv = []string{"track", branch, "--parent", o.parent, "--no-interactive"}
		untracked = fmt.Errorf("ship: gt track could not adopt %s onto %s — pass --no-gt to ship it without graphite", branch, o.parent)
		state, err := c.at(ctx)
		if err != nil {
			return nil, "", err
		}
		if adopted, err = gtAdoptRecordedParent(ctx, errW, l, c, state, branch, o.parent); err != nil {
			return nil, "", err
		}
		if !l.native {
			retracked, err := gtRetrackDiverged(ctx, errW, c, o.parent)
			if err != nil {
				return nil, "", err
			}
			adopted += retracked
		}
		if adopted != "" {
			if state, err = c.at(ctx); err != nil {
				return nil, "", err
			}
		}
		if err := gtAdoptRefusal(ctx, l, o, state, branch, o.parent, c); err != nil {
			return nil, "", err
		}
		trunk, err := gtTrunkBranch("ship", state)
		if err != nil {
			return nil, "", err
		}
		replaying, err := gtReplayable(ctx, c.dir, state, o.parent)
		if err != nil {
			return nil, "", err
		}
		if replaying {
			var onto string
			if replayed, onto, _, err = gtOnto(ctx, l, o, branch, o.parent, trunk, gtRef{}); err != nil {
				return nil, "", err
			}
			if o.tipOnly || o.parent != trunk {
				if published, err := gtAdoptOntoPublished(ctx, c, state, branch, o.parent, onto); err != nil || published != nil {
					at := "'s published head "
					if o.parent == trunk {
						at = " at "
					}
					return published, chained + adopted + "tracked " + branch + " onto " + o.parent + at + shortSHA(onto) + replayed, err
				}
			}
		}
		if !o.amend {
			if o.parent == trunk {
				head, base, root, err := gtRootBase(ctx, l.dir(), branch, trunk)
				if err != nil {
					return nil, "", err
				}
				if root && (base != head || !o.noCommit) {
					commonDir, err := gtCommonDir(ctx, l.dir(), "ship")
					if err != nil {
						return nil, "", err
					}
					if err := gtmeta.AdoptRoot(ctx, commonDir, branch, trunk, base, head); err != nil {
						return nil, "", err
					}
					c.forget()
					state, err := c.at(ctx)
					return state, chained + "tracked " + branch + " onto " + trunk + replayed, err
				}
			}
		}
	}
	r, runErr := gtRun(ctx, c.dir, argv, errW)
	c.forget()
	if err := gtReport(ctx, errW, r); err != nil {
		return nil, "", err
	}
	if runErr != nil {
		return nil, "", gtTrackFailed(l, branch, untracked.Error(), runErr)
	}
	state, err := c.at(ctx)
	if err != nil {
		return nil, "", err
	}
	s, tracked := state[branch]
	if !tracked {
		return nil, "", untracked
	}
	seg := chained + adopted + "tracked " + branch
	if len(s.Parents) > 0 {
		seg += " onto " + s.Parents[0].Ref
	}
	return state, seg + replayed, nil
}

// gtAdoptOntoPublished records branch on parent at onto when parent's local
// head is not in branch's history, which gt track refuses. Nil state leaves the
// adoption to gt track.
func gtAdoptOntoPublished(ctx context.Context, c *gtCache, state gtState, branch, parent, onto string) (gtState, error) {
	held, err := gitIsAncestor(ctx, c.dir, "ship", gtRestackRef(parent), gtRestackRef(branch))
	if err != nil || held {
		return nil, err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return nil, err
	}
	head, err := gtRestackHead(ctx, "ship", c.dir, branch)
	if err != nil {
		return nil, err
	}
	commonDir, err := c.common(ctx)
	if err != nil {
		return nil, err
	}
	if err := gtmeta.AdoptRoot(ctx, commonDir, branch, trunk, onto, head); err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}
	if err := gtmeta.Reparent(ctx, commonDir, map[string]string{branch: parent}); err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}
	c.forget()
	return c.at(ctx)
}

// gtRetrackDiverged runs gt's own remedy, gt track onto the parent it records,
// on a parent Graphite calls diverged, which happens when another lane or the
// landing runner rewrote it under this clone; gt refuses to track any branch
// onto a diverged parent. It returns the segment naming the re-track, empty when
// the parent was not diverged.
func gtRetrackDiverged(ctx context.Context, errW io.Writer, c *gtCache, parent string) (string, error) {
	commonDir, err := c.common(ctx)
	if err != nil {
		return "", err
	}
	recorded, diverged, err := gtmeta.Diverged(ctx, commonDir, parent)
	if err != nil {
		return "", fmt.Errorf("ship: %w", err)
	}
	if !diverged || recorded == "" {
		return "", nil
	}
	onto, err := gtTrackableParent(ctx, c, commonDir, parent, recorded)
	if err != nil {
		return "", err
	}
	r, runErr := gtRun(ctx, c.dir, []string{"track", parent, "--parent", onto, "--no-interactive"}, errW)
	c.forget()
	if err := gtReport(ctx, errW, r); err != nil {
		return "", err
	}
	if runErr != nil {
		return "", &gtAdvice{advice: fmt.Sprintf("ship: %s has diverged from Graphite's record and gt track could not re-track it onto %s — rebase %s onto %s, then ship again", parent, onto, parent, onto), cause: runErr}
	}
	if onto != recorded {
		return "re-tracked " + parent + " onto " + onto + ", since its recorded parent " + recorded + " is no longer in its history" + shipSep, nil
	}
	return "re-tracked " + parent + " onto " + recorded + ", which had diverged from Graphite's record" + shipSep, nil
}

// gtTrackableParent walks up the parents Graphite records from recorded to the
// first branch still in branch's history, ending at trunk, which gt tracks onto
// whatever the history; gt refuses any other parent that is not an ancestor.
func gtTrackableParent(ctx context.Context, c *gtCache, commonDir, branch, recorded string) (string, error) {
	trunk, err := gtmeta.ReadTrunk(ctx, commonDir)
	if err != nil {
		return "", fmt.Errorf("ship: %w", err)
	}
	seen := map[string]bool{}
	for onto := recorded; onto != trunk && !seen[onto]; {
		seen[onto] = true
		exists, err := gitRefExists(ctx, c.dir, "ship", gtRestackRef(onto))
		if err != nil {
			return "", err
		}
		if exists {
			held, err := gitIsAncestor(ctx, c.dir, "ship", gtRestackRef(onto), gtRestackRef(branch))
			if err != nil || held {
				return onto, err
			}
		}
		if onto, _, err = gtmeta.Diverged(ctx, commonDir, onto); err != nil {
			return "", fmt.Errorf("ship: %w", err)
		}
		if onto == "" {
			return trunk, nil
		}
	}
	return trunk, nil
}

type gtRecordedParent struct {
	name, base string
	pr         int
	published  bool
}

func (p gtRecordedParent) onBase() string {
	if p.pr == 0 {
		return p.name + " onto " + p.base
	}
	return fmt.Sprintf("%s onto %s, the base of its open #%d", p.name, p.base, p.pr)
}

func gtAdoptRecordedParent(ctx context.Context, errW io.Writer, l lane, c *gtCache, state gtState, branch, parent string) (string, error) {
	chain, err := gtRecordedChain(ctx, l, state, branch, parent, true)
	if err != nil || len(chain) == 0 {
		return "", err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return "", err
	}
	var segs []string
	for _, b := range slices.Backward(chain) {
		if b.pr == 0 {
			links, err := gtUntrackedChain(ctx, c.dir, "ship", state, trunk, b.base, b.name, gtRestackRef(b.name), true)
			if err != nil {
				return "", err
			}
			adopted, err := gtAdoptChain(ctx, c.dir, "ship", links)
			c.forget()
			if err != nil {
				return "", err
			}
			for _, seg := range adopted {
				segs = append(segs, seg+shipSep)
			}
			continue
		}
		r, runErr := gtRun(ctx, c.dir, []string{"track", b.name, "--parent", b.base, "--no-interactive"}, errW)
		c.forget()
		if err := gtReport(ctx, errW, r); err != nil {
			return "", err
		}
		if runErr != nil {
			return "", gtTrackFailed(l, b.name, fmt.Sprintf("ship: gt track could not adopt %s onto %s, the base of its open #%d — pass --no-gt to ship without graphite", b.name, b.base, b.pr), runErr)
		}
		segs = append(segs, "tracked "+b.onBase()+shipSep)
	}
	return strings.Join(segs, ""), nil
}

func gtRecordedChain(ctx context.Context, l lane, state gtState, branch, parent string, cut bool) ([]gtRecordedParent, error) {
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return nil, err
	}
	var chain []gtRecordedParent
	for name, child := parent, branch; name != trunk; {
		if _, tracked := state[name]; tracked {
			break
		}
		here, err := gitRefExists(ctx, l.dir(), "ship", gtRestackRef(name))
		if err != nil {
			return nil, err
		}
		local := here
		if !local {
			if local, err = gtBaseFromRemote(ctx, l.dir(), "ship", "origin", name, cut); err != nil {
				return nil, err
			}
		}
		if !local && name == parent {
			return nil, nil
		}
		if !local {
			return nil, refuse("ship: %s, the parent Graphite records for %s, is a branch neither this checkout nor origin holds — pass --no-gt", name, child)
		}
		recorded, err := gtRecordedBase(ctx, l, name)
		if err != nil {
			return nil, err
		}
		if recorded.base == "" {
			tip := gtRestackRef(name)
			if !here && !cut {
				tip = "refs/remotes/origin/" + name
			}
			base, err := gtNearestTrackedAt(ctx, l.dir(), state, trunk, name, tip)
			return append(chain, gtRecordedParent{name: name, base: base}), err
		}
		chain = append(chain, recorded)
		name, child = recorded.base, name
	}
	return chain, nil
}

// gtBranchFromRemote cuts a local branch at remote's head of name, the only
// copy of a branch another lane pushed with plain git, and reports whether
// remote holds one.
func gtBranchFromRemote(ctx context.Context, dir render.Dir, prefix, remote, name string) (bool, error) {
	heads, err := stackRemoteHeads(ctx, dir, prefix, remote, []string{name}, "")
	if err != nil || heads[name] == "" {
		return false, err
	}
	if _, err := render.RunCLI(ctx, dir, "git", []string{"branch", "--no-track", name, heads[name]}); err != nil {
		return false, fmt.Errorf("%s: git branch %s %s: %w", prefix, name, shortOID(heads[name]), err)
	}
	return true, nil
}

// gtBaseFromRemote fetches remote's head of name into its remote-tracking ref,
// where a dry run plans from it, and cuts the local branch ship records only
// when cut; it reports whether remote holds one.
func gtBaseFromRemote(ctx context.Context, dir render.Dir, prefix, remote, name string, cut bool) (bool, error) {
	if cut {
		return gtBranchFromRemote(ctx, dir, prefix, remote, name)
	}
	heads, err := stackRemoteHeads(ctx, dir, prefix, remote, []string{name}, "")
	return heads[name] != "", err
}

// gtPlanHead is the head a plan reads branch at: its local branch, or origin's
// copy of a base a dry run fetched without cutting it, where ship cuts it.
func gtPlanHead(ctx context.Context, dir render.Dir, branch string) (string, error) {
	out, code, stderr, err := render.RunCLIExitCode(ctx, dir, "git", []string{"rev-parse", "--verify", "--quiet", gtRestackRef(branch)})
	if err != nil {
		return "", fmt.Errorf("ship: git rev-parse %s: %w", branch, err)
	}
	switch code {
	case 0:
		return strings.TrimSpace(out), nil
	case 1:
		return gitRevParse(ctx, dir, "ship", "refs/remotes/origin/"+branch)
	default:
		return "", fmt.Errorf("ship: git rev-parse %s: exit %d: %s", branch, code, strings.TrimSpace(stderr))
	}
}

func gtTrackFailed(l lane, branch, advice string, runErr error) error {
	if l.native {
		return fmt.Errorf("ship: record %s in the native stack: %w", branch, runErr)
	}
	return &gtAdvice{advice: advice, cause: runErr}
}

// gtNativeTrackParent is the parent an untracked branch is tracked onto on the
// native lane when no --parent names one: the base of its open pull request
// when that is not trunk, else the nearest branch below it pushed with an open
// pull request or none, since a closed or landed one bases nothing. A branch cut from another lane's push carries no
// commit of a branch this checkout tracks, so history alone reads it as cut
// from trunk and a restack replays the other lane's commits into it.
func gtNativeTrackParent(ctx context.Context, l lane, branch string) (gtRecordedParent, error) {
	if !l.native {
		return gtRecordedParent{}, nil
	}
	trunk, err := nativemeta.ReadTrunk(ctx, l.checkout.CommonDir)
	if err != nil {
		return gtRecordedParent{}, err
	}
	below, err := gtPublishedBelow(ctx, l.dir(), trunk, branch)
	if err != nil {
		return gtRecordedParent{}, err
	}
	owner, repo, err := gtRepoOwnerName(ctx, l, "ship")
	if err != nil {
		return gtRecordedParent{}, err
	}
	infos, err := gtAPI(ctx).PullRequestInfo(ctx, gtapi.PullRequestInfoRequest{RepoOwner: owner, RepoName: repo, PRHeadRefNames: append([]string{branch}, below...), Callsite: "ccx"})
	if err != nil {
		return gtRecordedParent{}, fmt.Errorf("ship: read the pull request of %s: %w", branch, err)
	}
	open := map[string]gtapi.PullRequestInfo{}
	proposed := map[string]bool{}
	for _, info := range infos {
		proposed[info.HeadRefName] = true
		if info.State == gtapi.PROpen {
			open[info.HeadRefName] = info
		}
	}
	recorded := gtRecordedParent{}
	if info, ok := open[branch]; ok {
		recorded = gtRecordedParent{name: branch, base: info.BaseRefName, pr: info.PRNumber}
	} else if i := slices.IndexFunc(below, func(name string) bool { _, ok := open[name]; return ok || !proposed[name] }); i >= 0 {
		recorded = gtRecordedParent{name: branch, base: below[i], pr: open[below[i]].PRNumber, published: true}
	}
	if recorded.base == "" || recorded.base == trunk {
		return gtRecordedParent{}, nil
	}
	return recorded, nil
}

// gtPublishedBelow names the remote branches whose heads are among branch's
// commits above the remote trunk, nearest first.
func gtPublishedBelow(ctx context.Context, dir render.Dir, trunk, branch string) ([]string, error) {
	tr, err := gtTrunkRefOffline(ctx, dir, "ship", trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, err := render.RunCLI(ctx, dir, "git", []string{"for-each-ref", "--format=%(objectname) %(refname:lstrip=3)", "refs/remotes/" + tr.Remote() + "/"})
	if err != nil {
		return nil, fmt.Errorf("ship: list %s's branches: %w", tr.Remote(), err)
	}
	at := map[string][]string{}
	for line := range strings.Lines(out) {
		head, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != branch && name != trunk && name != "HEAD" && !strings.HasPrefix(name, "graphite-base/") && !strings.HasPrefix(name, gtSegmentPrefix) {
			at[head] = append(at[head], name)
		}
	}
	if len(at) == 0 {
		return nil, nil
	}
	out, err = render.RunCLI(ctx, dir, "git", []string{"rev-list", string(tr.Ref()) + ".." + gtRestackRef(branch)})
	if err != nil {
		return nil, fmt.Errorf("ship: list %s's commits above %s: %w", branch, tr.Ref(), err)
	}
	var below []string
	for _, commit := range strings.Fields(out) {
		below = append(below, at[commit]...)
	}
	return below, nil
}

func gtRecordedBase(ctx context.Context, l lane, branch string) (gtRecordedParent, error) {
	owner, repo, err := gtRepoOwnerName(ctx, l, "ship")
	if err != nil {
		return gtRecordedParent{}, err
	}
	infos, err := gtAPI(ctx).PullRequestInfo(ctx, gtapi.PullRequestInfoRequest{RepoOwner: owner, RepoName: repo, PRHeadRefNames: []string{branch}, Callsite: "ccx"})
	if err != nil {
		return gtRecordedParent{}, fmt.Errorf("ship: read Graphite's record of %s: %w", branch, err)
	}
	for _, info := range infos {
		if info.State == gtapi.PROpen && info.HeadRefName == branch {
			return gtRecordedParent{name: branch, base: info.Newest().BaseName, pr: info.PRNumber}, nil
		}
	}
	return gtRecordedParent{name: branch}, nil
}

func gtRootBase(ctx context.Context, dir render.Dir, branch, trunk string) (head, base string, root bool, err error) {
	remoteTrunk, err := gtTrunkRefOffline(ctx, dir, "ship", trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	head, err = gtRestackHead(ctx, "ship", dir, branch)
	if err != nil {
		return "", "", false, err
	}
	contained, err := gitIsAncestor(ctx, dir, "ship", head, string(remoteTrunk.Ref()))
	if err != nil {
		return "", "", false, err
	}
	if contained {
		return head, head, true, nil
	}
	parents, err := render.RunCLI(ctx, dir, "git", []string{"show", "-s", "--format=%P", gtRestackRef(branch)})
	if err != nil {
		return "", "", false, fmt.Errorf("ship: git show parents of %s: %w", branch, err)
	}
	fields := strings.Fields(parents)
	if len(fields) != 1 {
		return head, "", false, nil
	}
	base = fields[0]
	contained, err = gitIsAncestor(ctx, dir, "ship", base, string(remoteTrunk.Ref()))
	if err != nil {
		return "", "", false, err
	}
	return head, base, contained, nil
}

// gtTrunkParent names trunk as the parent of a branch with no tracked branch
// among its commits above the remote trunk, none at all included: a branch cut
// straight from trunk belongs there, whatever else gt tracks at that commit.
// stacked reports a tracked branch among them. gt track -f walks every
// tracked branch for the nearest ancestor, which took seven minutes in a
// repository tracking hundreds and then failed on a branch cut from trunk.
func gtTrunkParent(ctx context.Context, l lane, c *gtCache, branch string) (parent string, stacked bool, err error) {
	state, err := c.at(ctx)
	if err != nil {
		return "", false, err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return "", false, err
	}
	tr, err := gtTrunkRefOffline(ctx, l.dir(), "ship", trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	out, err := render.RunCLI(ctx, c.dir, "git", []string{"rev-list", string(tr.Ref()) + ".." + gtRestackRef(branch)})
	if err != nil {
		return "", false, fmt.Errorf("ship: git rev-list %s..%s: %w", tr.Ref(), branch, err)
	}
	above := map[string]bool{}
	for line := range strings.Lines(out) {
		above[strings.TrimSpace(line)] = true
	}
	if len(above) == 0 {
		return trunk, false, nil
	}
	for name, s := range state {
		if name != trunk && name != branch && above[s.Head] {
			return "", true, nil
		}
	}
	return trunk, false, nil
}

// gtInferParent names the parent gt track -f would pick for a branch stacked
// on a tracked one: its nearest tracked ancestor above the remote trunk, read
// from branches whose refs exist at their local or published heads, rather than
// gt's own walk over every tracked branch, which dies on one another lane just
// deleted.
func gtInferParent(ctx context.Context, c *gtCache, branch string) (string, error) {
	state, err := c.at(ctx)
	if err != nil {
		return "", err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return "", err
	}
	return gtNearestTracked(ctx, c.dir, state, trunk, branch)
}

func gtNearestTracked(ctx context.Context, dir render.Dir, state gtState, trunk, branch string) (string, error) {
	return gtNearestTrackedAt(ctx, dir, state, trunk, branch, gtRestackRef(branch))
}

func gtNearestTrackedAt(ctx context.Context, dir render.Dir, state gtState, trunk, branch, tip string) (string, error) {
	above := gtRecordedDescendants(state, branch)
	var candidates []string
	for name := range state {
		if name != branch && name != trunk && !above[name] {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return trunk, nil
	}
	slices.Sort(candidates)
	floor, remote := gtRestackRef(trunk), ""
	tr, err := gtTrunkRefOffline(ctx, dir, "ship", trunk)
	switch {
	case err == nil:
		floor, remote = string(tr.Ref()), tr.Remote()
	case !errors.Is(err, vcs.ErrNoTrunk):
		return "", err
	}
	heads := make(map[string]string, len(candidates))
	published := make(map[string]string, len(candidates))
	type lookup struct {
		name, ref string
		into      map[string]string
	}
	var lookups []lookup
	var refs strings.Builder
	for _, name := range candidates {
		lookups = append(lookups, lookup{name: name, ref: gtRestackRef(name), into: heads})
		if remote != "" {
			lookups = append(lookups, lookup{name: name, ref: "refs/remotes/" + remote + "/" + name, into: published})
		}
	}
	for _, l := range lookups {
		refs.WriteString(l.ref + "\n")
	}
	out, err := render.RunCLIStdin(ctx, dir, "git", []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"}, []byte(refs.String()))
	if err != nil {
		return "", fmt.Errorf("ship: resolve tracked parent refs: %w", err)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(lookups) {
		return "", fmt.Errorf("ship: resolve tracked parent refs: got %d results for %d refs", len(lines), len(lookups))
	}
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 || (fields[1] != "commit" && (fields[0] != lookups[i].ref || fields[1] != "missing")) {
			return "", fmt.Errorf("ship: resolve tracked parent ref %s: %q", lookups[i].ref, line)
		}
		if fields[1] == "commit" {
			lookups[i].into[lookups[i].name] = fields[0]
		}
	}
	out, err = render.RunCLI(ctx, dir, "git", []string{"rev-list", floor + ".." + tip})
	if err != nil {
		return "", fmt.Errorf("ship: list %s's commits above %s: %w", branch, floor, err)
	}
	contained := make(map[string]bool)
	for _, head := range strings.Fields(out) {
		contained[head] = true
	}
	if len(contained) == 0 {
		return trunk, nil
	}
	present := slices.DeleteFunc(slices.Clone(candidates), func(name string) bool { return heads[name] == "" })
	rewritten := slices.DeleteFunc(slices.Clone(present), func(name string) bool { return contained[heads[name]] })
	former, err := gtReflogHeads(ctx, dir, "ship", rewritten, true)
	if err != nil {
		return "", err
	}
	out, err = render.RunCLI(ctx, dir, "git", []string{"for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/"})
	if err != nil {
		return "", fmt.Errorf("ship: git for-each-ref refs/heads/: %w", err)
	}
	live := map[string]bool{}
	for _, name := range strings.Fields(out) {
		live[name] = true
	}
	present = slices.DeleteFunc(present, func(name string) bool { return !live[name] })
	nearest, nearestAt := "", ""
	for _, name := range present {
		held := append([]string{heads[name]}, former[name]...)
		var at []string
		if i := slices.IndexFunc(held, func(head string) bool { return contained[head] }); i >= 0 {
			at = append(at, held[i])
		}
		if contained[published[name]] {
			at = append(at, published[name])
		}
		for _, head := range at {
			if nearest != "" {
				ahead, err := gitIsAncestor(ctx, dir, "ship", nearestAt, head)
				if err != nil {
					return "", err
				}
				if !ahead {
					continue
				}
			}
			nearest, nearestAt = name, head
		}
	}
	return cmp.Or(nearest, trunk), nil
}

func gtReflogHeads(ctx context.Context, dir render.Dir, prefix string, branches []string, own bool) (map[string][]string, error) {
	former := map[string][]string{}
	if len(branches) == 0 {
		return former, nil
	}
	argv := []string{"log", "--walk-reflogs", "--ignore-missing", "--format=%gD %H %gs"}
	for _, branch := range branches {
		argv = append(argv, gtRestackRef(branch))
	}
	out, err := render.RunCLI(ctx, dir, "git", append(argv, "--"))
	if err != nil {
		return nil, fmt.Errorf("%s: git log --walk-reflogs: %w", prefix, err)
	}
	for row := range strings.Lines(out) {
		selector, entry, _ := strings.Cut(strings.TrimSpace(row), " ")
		head, subject, _ := strings.Cut(entry, " ")
		if own && (strings.HasPrefix(subject, "branch: Created from ") || strings.HasPrefix(subject, "branch: Reset to ")) {
			continue
		}
		ref, _, _ := strings.Cut(selector, "@{")
		name := strings.TrimPrefix(ref, "refs/heads/")
		former[name] = append(former[name], head)
	}
	return former, nil
}

func gtRecordedDescendants(state gtState, branch string) map[string]bool {
	children := make(map[string][]string, len(state))
	for name, s := range state {
		if len(s.Parents) > 0 {
			parent := s.Parents[0].Ref
			children[parent] = append(children[parent], name)
		}
	}
	above := make(map[string]bool, len(state))
	queue := make([]string, 1, len(state)+1)
	queue[0] = branch
	for i := 0; i < len(queue); i++ {
		for _, child := range children[queue[i]] {
			if !above[child] {
				above[child] = true
				queue = append(queue, child)
			}
		}
	}
	return above
}

// gtAdoptRefusal is every refusal adopting an untracked branch onto parent
// can make before gt track runs: a parent the remote trunk already contains,
// and a parent rewritten after the branch was cut from it whose replay would
// fail. A parent gt does not know is left for gt track to refuse in its own
// words.
func gtAdoptRefusal(ctx context.Context, l lane, o shipOpts, state gtState, branch, parent string, c *gtCache) error {
	replaying, err := gtReplayable(ctx, c.dir, state, parent)
	if err != nil || !replaying {
		return err
	}
	if err := gtRefuseLandedParent(ctx, c.dir, state, branch, parent); err != nil {
		return err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return err
	}
	_, err = gtOntoPlan(ctx, l, o, branch, parent, trunk, gtRef{})
	return err
}

// gtReplayable reports whether parent is a branch gt tracks and git holds, the
// only kind a branch can be replayed onto before gt records it there.
func gtReplayable(ctx context.Context, dir render.Dir, state gtState, parent string) (bool, error) {
	if _, tracked := state[parent]; !tracked {
		return false, nil
	}
	return gitRefExists(ctx, dir, "ship", gtRestackRef(parent))
}

// gtReparentRefusal is every refusal moving a tracked branch onto parent can
// make, checked before anything moves; it returns the move's replay. A parent
// gt does not track is left for gtReparent to adopt, then check again.
func gtReparentRefusal(ctx context.Context, l lane, o shipOpts, state gtState, branch, parent string, c *gtCache) (gtOntoMove, error) {
	if held := state[branch].State; held != "" {
		return gtOntoMove{}, refuse("ship: %s is %s, so ship leaves it on %s — release it, then ship again", branch, held, state[branch].Parents[0].Ref)
	}
	up, err := gtUpstack("ship", state, branch)
	if err != nil {
		return gtOntoMove{}, err
	}
	if parent == branch || slices.Contains(up, parent) {
		return gtOntoMove{}, refuse("ship: --parent %s names %s or a branch stacked above it, so %s cannot move onto it", parent, branch, branch)
	}
	if _, tracked := state[parent]; !tracked {
		return gtOntoMove{}, nil
	}
	if err := gtRefuseLandedParent(ctx, c.dir, state, branch, parent); err != nil {
		return gtOntoMove{}, err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return gtOntoMove{}, err
	}
	return gtOntoPlan(ctx, l, o, branch, parent, trunk, gtStackedParent(state, branch))
}

// gtReparent moves a tracked branch onto the parent --parent names, which gt
// has no verb for short of an untrack and a re-track: its own commits are
// replayed onto the parent when the parent is no longer in its history, and the
// record then names the parent at the head the branch now sits on. The branches
// above it are left for their own lanes to restack.
func gtReparent(ctx context.Context, errW io.Writer, l lane, o shipOpts, branch, parent string, c *gtCache) (gtState, string, error) {
	state, err := c.at(ctx)
	if err != nil {
		return nil, "", err
	}
	adopted, err := gtAdoptRecordedParent(ctx, errW, l, c, state, branch, parent)
	if err != nil {
		return nil, "", err
	}
	if adopted != "" {
		if state, err = c.at(ctx); err != nil {
			return nil, "", err
		}
	}
	if _, tracked := state[parent]; !tracked {
		return nil, "", refuse("ship: --parent %s names a branch neither this checkout nor origin holds, so %s cannot be recorded on it", parent, branch)
	}
	if _, err := gtReparentRefusal(ctx, l, o, state, branch, parent, c); err != nil {
		return nil, "", err
	}
	commonDir, err := c.common(ctx)
	if err != nil {
		return nil, "", err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return nil, "", err
	}
	was := state[branch].Parents[0].Ref
	replayed, onto, moved, ontoErr := gtOnto(ctx, l, o, branch, parent, trunk, gtStackedParent(state, branch))
	if ontoErr != nil && !moved {
		return nil, "", ontoErr
	}
	if err := gtmeta.Reparent(ctx, commonDir, map[string]string{branch: parent}); err != nil {
		return nil, "", fmt.Errorf("ship: %w", err)
	}
	if err := gtmeta.RecordRestacked(ctx, commonDir, map[string]string{branch: onto}); err != nil {
		return nil, "", fmt.Errorf("ship: %w", err)
	}
	c.forget()
	if ontoErr != nil {
		return nil, "", ontoErr
	}
	if state, err = c.at(ctx); err != nil {
		return nil, "", err
	}
	return state, adopted + "reparented " + branch + " from " + was + " onto " + parent + replayed, nil
}

// gtStackedParent is the parent gt records for a tracked branch when it is a
// stacked branch rather than trunk: the one whose commits a move elsewhere
// leaves behind.
func gtStackedParent(state gtState, branch string) gtRef {
	from := state[branch].Parents[0]
	if state[from.Ref].Trunk {
		return gtRef{}
	}
	return from
}

// gtOntoMove is the replay that puts a branch on its parent's head, computed
// without moving anything: git replay writes objects, never refs. A zero head
// means the branch stays where it is: it already carries the parent's head, or
// its own work starts on a commit the remote trunk holds, which onto then
// names.
type gtOntoMove struct {
	onto    string
	fork    string
	was     string
	head    string
	own     int
	holders map[string]string
}

// gtOntoPlan computes the replay gtOnto makes and refuses the ones it cannot:
// a working copy with a rebase in progress, own commits among copies of the
// parent's, a conflicting replay, and one that would overwrite uncommitted
// work where the branch is held. Only the commits parent has no patch of, the
// branch's own, are replayed; a branch moving off the stacked parent from names
// none of from's commits as its own either, and an untracked branch cut from a
// parent rewritten since names only its commits above the head it was cut on,
// unless a remote holds one of them. Trunk only moves forward, so ship replays
// nothing onto it while the branch's own work starts on a commit the remote
// trunk holds, a branch with no commit of its own yet included: the step after
// the commit decides that base, keeping the branch on it unless --restack asks
// to move it or it conflicts with trunk.
func gtOntoPlan(ctx context.Context, l lane, o shipOpts, branch, parent, trunk string, from gtRef) (gtOntoMove, error) {
	if stackRebasing(ctx, l.dir()) {
		return gtOntoMove{}, refuse("ship: a rebase is in progress in %s: finish it with ccx vcs stack continue or drop it with git rebase --abort, then ship again", l.root)
	}
	onto, err := gtOntoHead(ctx, l.dir(), o, branch, parent, trunk)
	if err != nil {
		return gtOntoMove{}, err
	}
	if _, err := gtMergeBaseDeepening(ctx, l.dir(), "ship", "origin", onto, gtRestackRef(branch)); err != nil {
		return gtOntoMove{}, err
	}
	on, err := gitIsAncestor(ctx, l.dir(), "ship", onto, gtRestackRef(branch))
	if err == nil && on && from.Ref != "" && from.Ref != parent {
		on, err = gitIsAncestor(ctx, l.dir(), "ship", from.SHA, onto)
	}
	if err != nil || on {
		return gtOntoMove{onto: onto}, err
	}
	upstream := onto
	var offTrunk map[string]bool
	if parent == trunk {
		upstream, onto, err = gtRemoteTrunkOnto(ctx, l.dir(), parent, upstream, onto)
	} else {
		offTrunk, err = gtOffTrunk(ctx, l.dir(), trunk, branch)
		if err == nil && from.Ref == "" {
			from, err = gtRewrittenParent(ctx, l.dir(), branch, parent)
		}
	}
	if err != nil {
		return gtOntoMove{}, err
	}
	above, err := gtOwnAbove(ctx, l.dir(), branch, from)
	if err != nil {
		return gtOntoMove{}, err
	}
	fork, own, err := gtOwnFork(ctx, l.dir(), o, branch, parent, upstream, above, offTrunk)
	if err != nil {
		return gtOntoMove{}, err
	}
	if parent == trunk {
		onTrunk, err := gitIsAncestor(ctx, l.dir(), "ship", fork, onto)
		if err != nil {
			return gtOntoMove{}, err
		}
		if onTrunk {
			base, err := gitRevParse(ctx, l.dir(), "ship", fork)
			return gtOntoMove{onto: base}, err
		}
	}
	was, err := gtRestackHead(ctx, "ship", l.dir(), branch)
	if err != nil {
		return gtOntoMove{}, err
	}
	head, err := gtReplay(ctx, "ship", l.dir(), onto, fork, branch, gtBranchState{Head: was})
	if errors.Is(err, errReplayConflict) {
		return gtOntoMove{}, refuse("ship: %s's own commits do not replay onto %s cleanly — rebase them onto %s by hand, then ship again", branch, parent, parent)
	}
	if err != nil {
		return gtOntoMove{}, err
	}
	holders, err := vcs.BranchHolders(ctx, l.checkout)
	if err != nil {
		return gtOntoMove{}, fmt.Errorf("ship: %w", err)
	}
	if holder := holders[branch]; holder != "" {
		if holder != l.checkout.Root {
			return gtOntoMove{}, refuse("ship: moving %s onto %s replays its own commits, and %s has it checked out — ship moves no other working copy's checkout, so rebase it there, then ship again", branch, parent, holder)
		}
		if _, err := render.RunCLI(ctx, render.Dir(holder), "git", []string{"read-tree", "-m", "-u", "-n", was, head}); err != nil {
			return gtOntoMove{}, &errReplayDirty{
				shipRefusal: &shipRefusal{msg: fmt.Sprintf("ship: replaying %s onto %s would overwrite uncommitted changes in %s (%v) — commit or set them aside, then ship again", branch, parent, holder, err)},
				was:         was,
				head:        head,
			}
		}
	}
	return gtOntoMove{onto: onto, fork: fork, was: was, head: head, own: own, holders: holders}, nil
}

type errReplayDirty struct {
	*shipRefusal
	was  string
	head string
}

func (e *errReplayDirty) Unwrap() error { return e.shipRefusal }

func gtCommitBeforeMove(ctx context.Context, l lane, o shipOpts, plan branchPlan, moveErr error) (bool, error) {
	var dirty *errReplayDirty
	if !errors.As(moveErr, &dirty) || plan.action != branchAppend || len(o.skipHunks) > 0 || len(o.onlyHunks) > 0 {
		return false, moveErr
	}
	pending, err := gtCommitsPending(ctx, l.dir(), o)
	if err != nil {
		return false, err
	}
	if !pending {
		return false, moveErr
	}
	out, err := render.RunCLI(ctx, l.dir(), "git", []string{"diff", "--name-only", "-z", "--no-renames", dirty.was, dirty.head})
	if err != nil {
		return false, fmt.Errorf("ship: git diff %s %s: %w", shortSHA(dirty.was), shortSHA(dirty.head), err)
	}
	replayed := map[string]bool{}
	for _, path := range strings.Split(out, "\x00") {
		if path != "" {
			replayed[path] = true
		}
	}
	if len(replayed) == 0 {
		return true, nil
	}
	paths := slices.Sorted(maps.Keys(replayed))
	entries, err := vcs.GitStatus(ctx, vcs.GitArgs{Dir: l.dir(), Sub: []string{"status", "--untracked-files=all"}, Paths: paths})
	if err != nil {
		return false, fmt.Errorf("ship: %w", err)
	}
	for _, e := range entries {
		if e.Y != ' ' && !pathWithinShip(ctx, l.root, e.Path, o.paths) && (replayed[e.Path] || replayed[e.Orig]) {
			return false, moveErr
		}
	}
	return true, nil
}

// gtOnto puts branch on parent's head before gt records parent under it,
// moving the ref and the working copy holding it by the replay gtOntoPlan
// computes. It returns the report segment, the parent head the branch now sits
// on, and whether the branch ref moved.
func gtOnto(ctx context.Context, l lane, o shipOpts, branch, parent, trunk string, from gtRef) (string, string, bool, error) {
	m, err := gtOntoPlan(ctx, l, o, branch, parent, trunk, from)
	if err != nil || m.head == "" {
		return "", m.onto, false, err
	}
	if _, err := render.RunCLI(ctx, l.dir(), "git", []string{"update-ref", gtRestackRef(branch), m.head, m.was}); err != nil {
		return "", "", false, fmt.Errorf("ship: move %s onto %s: %w", branch, parent, err)
	}
	if _, err := gtRestackAlign(ctx, "ship", m.holders, []restackMove{{branch: branch, head: m.head, parent: m.onto, previous: m.was}}); err != nil {
		return "", m.onto, true, err
	}
	if m.own == 0 {
		return fmt.Sprintf(" (moved up to %s, holding no commit of its own until this one)", parent), m.onto, true, nil
	}
	return fmt.Sprintf(" (replayed its %d own commit(s))", m.own), m.onto, true, nil
}

// gtOntoHead is the parent head a branch moves onto: under --tip-only, which
// pushes no ancestor, the parent's published head when it has one, read from
// the remote and fetched, since a clone whose fetch refspec names only trunk
// never refreshes the parent's tracking ref; else the head gtPlanHead reads,
// or, off trunk, the published head branch sits on when that head trails it.
func gtOntoHead(ctx context.Context, dir render.Dir, o shipOpts, branch, parent, trunk string) (string, error) {
	if !o.tipOnly {
		head, err := gtPlanHead(ctx, dir, parent)
		if err != nil || parent == trunk {
			return head, err
		}
		published, err := gtOnPublished(ctx, dir, "origin", parent, head, gtRestackRef(branch))
		return cmp.Or(published, head), err
	}
	remote, err := vcs.GitRemoteFor(ctx, dir, "HEAD")
	if err != nil {
		return "", fmt.Errorf("ship: %w", err)
	}
	ref := "refs/heads/" + parent
	out, err := runRemoteGit(ctx, dir, []string{"ls-remote", "--heads", remote, ref})
	if err != nil {
		return "", fmt.Errorf("ship: git ls-remote %s %s: %w", remote, ref, err)
	}
	tip, _, _ := strings.Cut(strings.TrimSpace(out), "\t")
	if tip == "" {
		return gtRestackHead(ctx, "ship", dir, parent)
	}
	if err := gitFetch(ctx, dir, "--no-tags", remote, "+"+ref+":refs/remotes/"+remote+"/"+parent); err != nil {
		return "", fmt.Errorf("ship: fetch %s's published head: %w", parent, err)
	}
	return tip, nil
}

func gtOnPublished(ctx context.Context, dir render.Dir, remote, parent, local, tip string) (string, error) {
	published := "refs/remotes/" + remote + "/" + parent
	if present, err := gitRefExists(ctx, dir, "ship", published); err != nil || !present {
		return "", err
	}
	if held, err := gitIsAncestor(ctx, dir, "ship", published, local); err != nil || held {
		return "", err
	}
	if trails, err := gtTrailsPublished(ctx, dir, "ship", published, local); err != nil || !trails {
		return "", err
	}
	if on, err := gitIsAncestor(ctx, dir, "ship", published, tip); err != nil || !on {
		return "", err
	}
	return gitRevParse(ctx, dir, "ship", published)
}

func gtTrailsPublished(ctx context.Context, dir render.Dir, prefix, published, local string) (bool, error) {
	behind, err := gitIsAncestor(ctx, dir, prefix, local, published)
	if err != nil || behind {
		return behind, err
	}
	return gitReflogHolds(ctx, dir, prefix, published, local)
}

// gtRemoteTrunkOnto is the ref a replay onto trunk measures the branch's own
// commits against and the head it replays them onto: the remote trunk, so a
// local trunk left behind it, or carrying commits it never got, is never a
// base. A repository with no remote trunk ref keeps the local one.
func gtRemoteTrunkOnto(ctx context.Context, dir render.Dir, trunk, local, head string) (string, string, error) {
	tr, err := gtTrunkRefOffline(ctx, dir, "ship", trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return local, head, nil
	}
	if err != nil {
		return "", "", err
	}
	remote, err := gtTrunkHead(ctx, dir, "ship", tr)
	return string(tr.Ref()), remote, err
}

func gtOffTrunk(ctx context.Context, dir render.Dir, trunk, branch string) (map[string]bool, error) {
	tr, err := gtTrunkRefOffline(ctx, dir, "ship", trunk)
	if errors.Is(err, vcs.ErrNoTrunk) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	span := string(tr.Ref()) + ".." + gtRestackRef(branch)
	out, err := render.RunCLI(ctx, dir, "git", []string{"rev-list", span})
	if err != nil {
		return nil, fmt.Errorf("ship: git rev-list %s: %w", span, err)
	}
	off := map[string]bool{}
	for _, sha := range strings.Fields(out) {
		off[sha] = true
	}
	return off, nil
}

// gtOwnAbove is the set of branch's commits above the stacked parent from, by
// its recorded base and by patch against from's head, so a copy of a commit
// from was rewritten under counts as from's; nil when from is unset, which
// leaves every commit to the comparison against the new parent.
func gtOwnAbove(ctx context.Context, dir render.Dir, branch string, from gtRef) (map[string]bool, error) {
	if from.Ref == "" {
		return nil, nil
	}
	bases := []string{from.SHA}
	exists, err := gitRefExists(ctx, dir, "ship", gtRestackRef(from.Ref))
	if err != nil {
		return nil, err
	}
	if exists {
		bases = append(bases, gtRestackRef(from.Ref))
	}
	var above map[string]bool
	for _, base := range bases {
		marks, err := gtCherryMarks(ctx, "ship", dir, base, gtRestackRef(branch))
		if err != nil {
			return nil, err
		}
		own := map[string]bool{}
		for _, m := range marks {
			if m.own && (above == nil || above[m.sha]) {
				own[m.sha] = true
			}
		}
		above = own
	}
	return above, nil
}

func gtRewrittenParent(ctx context.Context, dir render.Dir, branch, parent string) (gtRef, error) {
	refs, err := stackParentRefs(ctx, dir, "origin", parent)
	if err != nil {
		return gtRef{}, err
	}
	head := gtRestackRef(branch)
	fork, err := stackFurthestFork(ctx, dir, head, refs)
	if err != nil || fork == "" {
		return gtRef{}, err
	}
	span := fork + ".." + head
	own, err := gtRevCount(ctx, "ship", dir, span)
	if err != nil {
		return gtRef{}, err
	}
	unpublished, err := gtRevCount(ctx, "ship", dir, span, "--not", "--remotes")
	if err != nil || unpublished != own {
		return gtRef{}, err
	}
	return gtRef{Ref: parent, SHA: fork}, nil
}

// gtOwnFork finds where branch's own work starts above parent: the commit below
// the first one parent carries no patch of and, when above is set, above holds.
// A branch with no work of its own forks at its head when the ship is about to
// commit some, and is refused otherwise, as is one whose own commits have a
// copy of parent's among them, which no single replay range can leave out.
func gtOwnFork(ctx context.Context, dir render.Dir, o shipOpts, branch, parent, upstream string, above, offTrunk map[string]bool) (string, int, error) {
	marks, err := gtCherryMarks(ctx, "ship", dir, upstream, gtRestackRef(branch))
	if err != nil {
		return "", 0, err
	}
	if above != nil {
		for i := range marks {
			marks[i].own = marks[i].own && above[marks[i].sha]
		}
	}
	onTrunk := func(m gtCherryMark) bool { return offTrunk != nil && !offTrunk[m.sha] }
	first := slices.IndexFunc(marks, func(m gtCherryMark) bool { return m.own && !onTrunk(m) })
	if first < 0 {
		pending, err := gtCommitsPending(ctx, dir, o)
		if err != nil {
			return "", 0, err
		}
		if pending {
			head, err := gtRestackHead(ctx, "ship", dir, branch)
			return head, 0, err
		}
		return "", 0, refuse("ship: %s holds no commit of its own above %s — every commit on it is already on %s under another sha, or on the remote trunk", branch, parent, parent)
	}
	var copies, landed []string
	for _, m := range marks[first:] {
		switch {
		case !m.own:
			copies = append(copies, shortSHA(m.sha))
		case onTrunk(m):
			landed = append(landed, shortSHA(m.sha))
		}
	}
	if len(landed) > 0 {
		return "", 0, refuse("ship: %s carries commits the remote trunk already holds (%s) among its own above %s, so no replay onto %s leaves them out — rebase it onto %s by hand with git rebase -i %s, then ship again",
			branch, strings.Join(landed, ", "), parent, parent, parent, parent)
	}
	if len(copies) > 0 {
		receipt, err := stackReadPublication(ctx, dir, parent)
		if err != nil {
			return "", 0, err
		}
		if receipt != nil {
			head, err := stackRevParse(ctx, dir, gtRestackRef(branch))
			if err != nil {
				return "", 0, err
			}
			if head == receipt.Head {
				return "", 0, refuse("ship: %s starts at %s's published head rather than its local source; run ccx vcs stack repair-published-child --parent %s from the child worktree, then ccx vcs stack submit", branch, parent, parent)
			}
		}
		return "", 0, refuse("ship: %s is not in the history of %s, and %s interleaves copies of %s's commits (%s) with its own, so no replay onto %s leaves them out — rebase it onto %s by hand with git rebase -i %s, then ship again",
			parent, branch, branch, parent, strings.Join(copies, ", "), parent, parent, parent)
	}
	return marks[first].sha + "^", len(marks) - first, nil
}

// gtCherryMark is one commit on the branch side of a comparison against its
// parent, and whether it is the branch's own — no commit on the parent side
// carries the same patch.
type gtCherryMark struct {
	sha string
	own bool
}

// gtCherryMarks walks the commits head holds and parent does not, oldest first,
// marking each by patch identity against the commits parent holds and head does
// not: the one comparison that recognizes a parent's commit after a rewrite gave
// it a new sha.
// gtCommitsPending reports whether the ship commits work the working copy holds
// before it submits: changes under its paths, or anywhere when unscoped.
func gtCommitsPending(ctx context.Context, dir render.Dir, o shipOpts) (bool, error) {
	if o.noCommit || o.amend {
		return false, nil
	}
	argv := []string{"status", "--porcelain"}
	if len(o.rootPaths) > 0 {
		argv = append(argv, "--")
		argv = append(argv, o.rootPaths...)
	}
	out, err := render.RunCLI(ctx, dir, "git", argv)
	if err != nil {
		return false, fmt.Errorf("ship: git status: %w", err)
	}
	return strings.TrimSpace(out) != "", nil
}

// gtRefuseQueuedCommit refuses, before the commit forms, a pushing ship that
// would commit onto a branch whose pull request sits in the merge queue: the
// push evicts it, and the stack rebase guard that refuses the move runs only
// after the commit, leaving it unpushed on the queued branch. Only a branch
// this clone has submitted, by gt's record or ccx's receipt, is asked about.
func gtRefuseQueuedCommit(ctx context.Context, l lane, o shipOpts, selected bool, plan branchPlan, c *gtCache) error {
	common, err := c.common(ctx)
	if err != nil {
		return err
	}
	submitted, err := gtmeta.LastSubmitted(ctx, common)
	if err != nil {
		return fmt.Errorf("ship: %w", err)
	}
	if _, ok := submitted[plan.name]; !ok {
		published, err := stackHasPublication(ctx, l.dir(), []string{plan.name})
		if err != nil || !published {
			return err
		}
	}
	owner, name, err := gtRepoOwnerName(ctx, l, "ship")
	if err != nil {
		return err
	}
	infos, err := gtAPI(ctx).PullRequestInfo(ctx, gtapi.PullRequestInfoRequest{RepoOwner: owner, RepoName: name, PRHeadRefNames: []string{plan.name}, Consistent: true, Callsite: "ccx"})
	if err != nil {
		return fmt.Errorf("ship: read the merge queue before committing: %w", err)
	}
	infos = slices.DeleteFunc(infos, func(info gtapi.PullRequestInfo) bool {
		return info.State != gtapi.PROpen || info.HeadRefName != plan.name
	})
	if len(infos) == 0 {
		return nil
	}
	queue, err := stackQueueOf(ctx, owner, name, infos, nil)
	if err != nil || queue[plan.name] != prQueueQueued {
		return err
	}
	if !selected && !o.amend {
		pending, err := gtCommitsPending(ctx, l.dir(), o)
		if err != nil || !pending {
			return err
		}
	}
	remote, err := vcs.GitRemoteFor(ctx, l.dir(), "HEAD")
	if err != nil {
		return fmt.Errorf("ship: %w", err)
	}
	pushed, trunk := string(vcs.RemoteBranchRef(remote, plan.name)), string(vcs.RemoteBranchRef(remote, plan.trunk))
	published, err := gitRefExists(ctx, l.dir(), "ship", pushed)
	if err != nil {
		return err
	}
	fetched, err := gitRefExists(ctx, l.dir(), "ship", trunk)
	if err != nil {
		return err
	}
	if published && fetched {
		b := &stackRebaseBranch{Name: plan.name}
		if b.Remote, err = gitRevParse(ctx, l.dir(), "ship", pushed); err != nil {
			return err
		}
		pin, err := gitRevParse(ctx, l.dir(), "ship", trunk)
		if err != nil {
			return err
		}
		lands, err := stackQueueCanLand(ctx, l.dir(), pin, b)
		if err != nil || !lands {
			return err
		}
	}
	return fmt.Errorf("ship: %s is in the merge queue as #%d, and pushing a commit onto it would evict it, so nothing was committed — take it out of the queue first, pass --evict-queued to push it anyway, or commit the change onto a branch stacked on it with ccx vcs ship --new-branch <name>", plan.name, infos[0].PRNumber)
}

func gtCherryMarks(ctx context.Context, prefix string, dir render.Dir, parent, head string) ([]gtCherryMark, error) {
	span := parent + "..." + head
	out, err := render.RunCLI(ctx, dir, "git", []string{"rev-list", "--cherry-mark", "--right-only", "--no-merges", "--reverse", "--topo-order", span})
	if err != nil {
		return nil, fmt.Errorf("%s: git rev-list --cherry-mark %s: %w", prefix, span, err)
	}
	var marks []gtCherryMark
	for _, line := range strings.Fields(out) {
		marks = append(marks, gtCherryMark{sha: line[1:], own: line[0] == '+'})
	}
	return marks, nil
}

// gtRefuseLandedParent stops an adopt that landed on a branch the remote trunk
// already contains. gt track -f takes the most recent tracked ancestor, which in
// a repository carrying stale worktree branches is routinely one with no commit
// of its own left; every submit built on it then proposes a pull request holding
// no commits, which graphite refuses.
func gtRefuseLandedParent(ctx context.Context, dir render.Dir, state gtState, branch, parent string) error {
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return err
	}
	if parent == trunk {
		return nil
	}
	tr, err := gtTrunkRefOffline(ctx, dir, "ship", trunk)
	// A repository that has never fetched its trunk carries no ref to measure
	// containment against, and the submit fetches one before it needs the answer.
	if errors.Is(err, vcs.ErrNoTrunk) {
		return nil
	}
	if err != nil {
		return err
	}
	head, err := gtPlanHead(ctx, dir, parent)
	if err != nil {
		return err
	}
	contained, err := gitIsAncestor(ctx, dir, "ship", head, string(tr.Ref()))
	if err != nil {
		return err
	}
	if !contained {
		return nil
	}
	return fmt.Errorf("ship: %w", &errLandedParent{Branch: branch, Parent: parent, Remote: tr.Remote(), Trunk: tr.Name()})
}

// errLandedParent is an adopt that landed on a parent the remote trunk already
// contains. It is typed because --dry-run reports the same finding as a note
// rather than a refusal, and matching the message would be the only other way
// to tell it apart from a failure reading the trunk.
type errLandedParent struct {
	Branch string
	Parent string
	Remote string
	Trunk  string
}

func (e *errLandedParent) Error() string {
	return fmt.Sprintf("gt track adopted %s onto %s, which %s/%s already contains — that parent holds no commit of its own, so a stack built on it submits a pull request graphite refuses; name a real parent with --parent <branch>, or clear the stale branch out with ccx vcs prune", e.Branch, e.Parent, e.Remote, e.Trunk)
}

// gtCreates reports whether this commit starts a branch, the one commit gt
// itself still runs: a new branch needs a branch_metadata row, and gtmeta has
// no insert. An amend forms no new commit and so never creates.
func gtCreates(o shipOpts, plan branchPlan) bool {
	return !o.amend && plan.action == branchCreate
}

// gtCommitArgv is gt create's argv. It always names the branch explicitly — gt
// would otherwise "generate a branch name from the commit message", which by
// then carries the Claude-Session-Id trailer — and gets --no-ai.
func gtCommitArgv(o shipOpts, plan branchPlan) []string {
	argv := []string{"create", plan.name}
	if plan.parent != "" {
		argv = append(argv, "--onto", plan.parent)
	}
	argv = append(argv, "-m", o.message, "--no-ai", "--no-interactive")
	if o.noVerify || o.hooksRan {
		argv = append(argv, "--no-verify")
	}
	return argv
}

// gtModifyArgv is git's spelling of the commit gt modify makes. It carries no
// pathspec, exactly as gt carries none: shipGitAdd staged the ship's paths
// already, and the commit is of the index.
func gtModifyArgv(o shipOpts) []string {
	var argv []string
	switch {
	case o.amend && o.message != "":
		argv = []string{"commit", "--amend", "-m", o.message}
	case o.amend:
		argv = []string{"commit", "--amend", "--no-edit"}
	default:
		argv = []string{"commit", "-m", o.message}
	}
	if o.noVerify || o.hooksRan {
		argv = append(argv, "--no-verify")
	}
	return argv
}

func gtCommit(ctx context.Context, l lane, errW io.Writer, o shipOpts, plan branchPlan, env []string) error {
	if gtCreates(o, plan) && plan.commitBeforeMove {
		if _, err := render.RunCLI(ctx, l.dir(), "git", []string{"switch", "-c", plan.name}); err != nil {
			return fmt.Errorf("ship: git switch -c %s: %w", plan.name, err)
		}
		if _, err := render.RunCLIEnv(ctx, l.dir(), "git", gtModifyArgv(o), env); err != nil {
			return errors.Join(fmt.Errorf("ship: git commit: %w", err), shipRestoreBranch(ctx, l.dir(), plan.from, plan.name))
		}
		return nil
	}
	if gtCreates(o, plan) {
		r, runErr := gtRun(ctx, l.dir(), gtCommitArgv(o, plan), errW, env...)
		if err := gtReport(ctx, errW, r); err != nil {
			return err
		}
		if runErr != nil {
			return fmt.Errorf("ship: %w", runErr)
		}
		return nil
	}
	if _, err := render.RunCLIEnv(ctx, l.dir(), "git", gtModifyArgv(o), env); err != nil {
		return fmt.Errorf("ship: git commit: %w", err)
	}
	if o.tipOnly {
		return nil
	}
	return gtModifyRestack(ctx, l, o, plan.from)
}

func gtPublishedUpstack(ctx context.Context, dir render.Dir, state gtState, branch string) ([]string, error) {
	up, err := gtUpstack("ship", state, branch)
	if err != nil {
		return nil, err
	}
	carried := map[string]bool{branch: true}
	var published []string
	for _, name := range up {
		if !carried[state[name].Parents[0].Ref] {
			continue
		}
		present, err := stackHasPublication(ctx, dir, []string{name})
		if err != nil {
			return nil, err
		}
		if present {
			carried[name] = true
			published = append(published, name)
		}
	}
	return published, nil
}

func gtRefuseDirtyUpstack(ctx context.Context, l lane, state gtState, branch string) error {
	up, err := gtUpstack("ship", state, branch)
	if err != nil || len(up) == 0 {
		return err
	}
	holders, err := vcs.BranchHolders(ctx, l.checkout)
	if err != nil {
		return fmt.Errorf("ship: %w", err)
	}
	moving := map[string]bool{branch: true}
	for _, name := range up {
		s := state[name]
		if !moving[s.Parents[0].Ref] || s.State != "" {
			continue
		}
		if holder := holders[name]; holder != "" && holder != l.checkout.Root {
			dirty, err := gitUncommitted(ctx, holder)
			if err != nil {
				return fmt.Errorf("ship: git status in %s: %w", holder, err)
			}
			empty := s.Head == s.Parents[0].SHA
			if dirty && empty {
				continue
			}
			if dirty {
				return refuse("ship: %s, stacked on %s, is checked out in %s with uncommitted work, and this commit would move it — commit or stash that work, then ship again", name, branch, holder)
			}
		}
		moving[name] = true
	}
	return nil
}

// gtHeldChildNotes says a commit about to land on branch sits under branches
// other working copies hold. Stack new leaves its calling tree on the parent, so
// the next ship from that tree can put a child's work on the parent.
func gtHeldChildNotes(ctx context.Context, l lane, state gtState, branch string) ([]string, error) {
	up, err := gtUpstack("ship", state, branch)
	if err != nil || len(up) == 0 {
		return nil, err
	}
	holders, err := vcs.BranchHolders(ctx, l.checkout)
	if err != nil {
		return nil, fmt.Errorf("ship: %w", err)
	}
	carried := map[string]bool{branch: true}
	var notes []string
	for _, name := range up {
		if !carried[state[name].Parents[0].Ref] {
			continue
		}
		if holder := holders[name]; holder != "" && holder != l.checkout.Root {
			notes = append(notes, fmt.Sprintf("this commit lands on %s, and %s, stacked on it, is in %s; cd there if the work is %s's", branch, name, holder, name))
			continue
		}
		carried[name] = true
	}
	return notes, nil
}

// gtModifyRestack replays the branches above the one just committed onto its new
// head, the other half of what gt modify does. State is re-read after the commit:
// each child's recorded parent revision now names a head its parent has left,
// which is the "needs restack" gtRestackPlan reads.
func gtModifyRestack(ctx context.Context, l lane, o shipOpts, branch string) error {
	commonDir, err := gtCommonDir(ctx, l.dir(), "ship")
	if err != nil {
		return err
	}
	state, err := gtStateAtFocused(ctx, commonDir, "ship", branch, "")
	if err != nil {
		return err
	}
	up, err := gtUpstack("ship", state, branch)
	if err != nil {
		return err
	}
	if _, err := gtRestackChain(ctx, "ship", l.checkout, l.dir(), commonDir, state, up, true); err != nil {
		var conflict *errRestackConflict
		if errors.As(err, &conflict) {
			return errors.New(gtStuck("ship", gtRestackStopped(err, conflict), gtStuckSuffix(o)))
		}
		return err
	}
	return nil
}

// shipCommitGT stages, refuses an empty commit, runs pre-commit hooks (or
// reports "hooks hunk-skip" for a hunk selection), then places the commit.
// Staging is shipGitAdd's job on both lanes, since gt add is a git-add
// passthrough that costs a whole gt startup. A new branch the lane cuts with
// git is cut before the hooks run, so a hook guarding trunk sees the branch the
// commit lands on; gt create cuts and commits in one call, so legacy Graphite's
// hooks still run where ship started.
func shipCommitGT(ctx context.Context, l lane, errW io.Writer, o shipOpts, sel *shipSelection, plan branchPlan) (seg string, err error) {
	message, err := withSessionTrailer(ctx, l.root, o.message)
	if err != nil {
		return "", err
	}
	o.message = message
	if sel != nil {
		var segs []string
		if !o.noVerify && shipHasHookConfig(l.root) {
			segs = append(segs, "hooks hunk-skip")
		}
		return strings.Join(segs, shipSep), shipCommitGTSelect(ctx, l, errW, o, sel, plan)
	}
	if o, err = shipScopeToIndex(ctx, l.dir(), o); err != nil {
		return "", err
	}
	beside, err := gtStagedBeside(ctx, l.dir(), o)
	if err != nil {
		return "", err
	}
	if len(beside) > 0 {
		return "", stagedBesideRefusal(beside)
	}
	defer func() { err = shipUnstage(ctx, l.dir(), o, err) }()
	sweptSeg, err := shipGitAdd(ctx, l.dir(), o)
	if err != nil {
		return "", err
	}
	if !o.amend {
		if err := shipRefuseEmptyGit(ctx, l.dir(), o, plan); err != nil {
			return "", err
		}
	}
	native, _ := ctx.Value(stackProviderKey{}).(bool)
	parent := cmp.Or(plan.parent, plan.from)
	cut, landed := gtCreates(o, plan) && (native || plan.commitBeforeMove), false
	if cut {
		argv := []string{"switch", "-c", plan.name}
		if native {
			argv = append(argv, parent)
		}
		if _, err := render.RunCLI(ctx, l.dir(), "git", argv); err != nil {
			return "", fmt.Errorf("ship: git switch -c %s: %w", plan.name, err)
		}
		defer func() {
			if err != nil && !landed {
				err = errors.Join(err, shipRestoreBranch(ctx, l.dir(), plan.from, plan.name))
			}
		}()
	}
	hookSeg, hooksRan, err := shipRunHooks(ctx, errW, l.dir(), vcs.Git, o)
	if err != nil {
		return "", err
	}
	o.hooksRan = hooksRan
	switch {
	case cut:
		if _, err := render.RunCLI(ctx, l.dir(), "git", gtModifyArgv(o)); err != nil {
			return "", fmt.Errorf("ship: git commit: %w", err)
		}
		landed = true
		if native {
			r, runErr := gtRun(ctx, l.dir(), []string{"track", plan.name, "--parent", parent}, errW)
			if err := gtReport(ctx, errW, r); err != nil {
				return "", err
			}
			if runErr != nil {
				return "", fmt.Errorf("ship: %w", runErr)
			}
		}
	default:
		if err := gtCommit(ctx, l, errW, o, plan, nil); err != nil {
			return "", err
		}
	}
	segs := make([]string, 0, 2)
	for _, seg := range []string{sweptSeg, hookSeg} {
		if seg != "" {
			segs = append(segs, seg)
		}
	}
	return strings.Join(segs, shipSep), nil
}

func gtStagedBeside(ctx context.Context, dir render.Dir, o shipOpts) ([]string, error) {
	if len(o.rootPaths) == 0 || slices.Contains(o.rootPaths, ".") || len(o.onlyHunks) > 0 || len(o.skipHunks) > 0 {
		return nil, nil
	}
	argv := []string{"diff", "--cached", "--name-only", "--no-renames", "-z", "--", ":/"}
	for _, p := range o.rootPaths {
		argv = append(argv, ":(top,exclude,literal)"+p)
	}
	return gitPathsZ(ctx, dir, argv...)
}

func stagedBesideRefusal(beside []string) error {
	return refuse("ship: the graphite commit takes the whole index, and the index stages %s outside the named paths — unstage them with git restore --staged, or name them to ship them too", strings.Join(beside, ", "))
}

// shipCommitGTSelect commits a hunk selection through the same throwaway-index
// technique as shipCommitGitSelect — gt shells out to git, which honors
// GIT_INDEX_FILE, so running the commit under the same env commits only the temp
// index. gt's only hunk surface is interactive -p, so staging stays on git.
func shipCommitGTSelect(ctx context.Context, l lane, errW io.Writer, o shipOpts, sel *shipSelection, plan branchPlan) error {
	idxFile, err := os.CreateTemp("", "ccx-ship-index-*")
	if err != nil {
		return fmt.Errorf("ship: create temp index: %w", err)
	}
	idxPath := idxFile.Name()
	_ = idxFile.Close()
	defer func() { _ = os.Remove(idxPath) }()
	env := []string{"GIT_INDEX_FILE=" + idxPath}

	if _, err := render.RunCLIEnv(ctx, l.dir(), "git", []string{"read-tree", "HEAD"}, env); err != nil {
		return fmt.Errorf("ship: git read-tree: %w", err)
	}
	if err := gitSelectAdd(ctx, l.dir(), o.rootPaths, sel, env); err != nil {
		return err
	}
	for _, path := range sortedSelectionFiles(sel) {
		if err := gitStageSelected(ctx, l.dir(), path, sel, env); err != nil {
			return err
		}
	}
	if err := gtCommit(ctx, l, errW, o, plan, env); err != nil {
		return err
	}

	restoreArgv := append([]string{"restore", "--staged", "--"}, gitRestorePaths(o.rootPaths)...)
	if _, err := render.RunCLI(ctx, l.dir(), "git", restoreArgv); err != nil {
		return fmt.Errorf("ship: git restore --staged: %w", err)
	}
	return nil
}

type gtAPIKey struct{}

// withGTAPI returns ctx carrying client in place of api.graphite.com, for a
// test pairing one httptest server with one test rather than with the process.
func withGTAPI(ctx context.Context, client *gtapi.Client) context.Context {
	return context.WithValue(ctx, gtAPIKey{}, client)
}

// gtAPIDefault is the client a context carrying none falls back to. Only
// TestMain replaces it, before any test runs, so that a test reaching the real
// api.graphite.com panics instead of submitting with the developer's token.
var (
	gtAPIDefault       = gtapi.Default
	gtAPINativeDefault = sync.OnceValue(gtapi.NewNative)
)

func gtAPI(ctx context.Context) *gtapi.Client {
	if client, ok := ctx.Value(gtAPIKey{}).(*gtapi.Client); ok {
		return client
	}
	native, err := nativeProvider(ctx, render.Dir(workingDir(ctx)))
	if err != nil {
		return gtAPINativeDefault().WithProviderError(err)
	}
	var client *gtapi.Client
	if native {
		client = gtAPINativeDefault()
	} else {
		client = gtAPIDefault()
	}
	provider, code, stderr, err := render.RunCLIExitCode(ctx, render.Dir(workingDir(ctx)), "git", []string{"config", "--get", "ccx.queue"})
	if err != nil {
		return client.WithProviderError(err)
	}
	if code == 0 {
		client = client.WithQueueProvider(strings.TrimSpace(provider))
		if client.QueueProvider() != "trunk" {
			return client
		}
	} else if code != 1 || stderr != "" {
		return client.WithProviderError(fmt.Errorf("read ccx.queue: exit %d: %s", code, strings.TrimSpace(stderr)))
	}
	checkout, err := vcs.ResolveCheckout(workingDir(ctx))
	if err != nil {
		return client.WithProviderError(err)
	}
	config, err := readRepositoryVCSConfig(ctx, checkout.Root)
	if err != nil {
		return client.WithProviderError(err)
	}
	if code == 1 {
		client = client.WithQueueProvider(strings.TrimSpace(config.VCS.Queue))
	}
	return client.WithTrunkSSM(config.Trunk)
}

// shipPushGT submits the downstack of the branch the commit landed on, over
// Graphite's HTTP API plus ccx's own git push in place of a gt submit process.
// The downstack is re-read here, after the commit, because a gt create adds a
// branch to it. It joins the trunk-ref fetch and reaches the network for nothing
// else, and never rebases or retries — gt owns restacking.
// The resolved downstack it returns is the one the pull request step then
// backfills into, so the stack is walked and its pull requests fetched once.
func shipPushGT(ctx context.Context, errW io.Writer, l lane, o shipOpts, meta map[string]prMeta, fetch *gtTrunkFetch, branch, suffix string, c *gtCache, target shipTarget) (submitted string, bodyless []string, stack []stackEntry, err error) {
	state, err := c.at(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	trunk, err := gtTrunkBranch("ship", state)
	if err != nil {
		return "", nil, nil, err
	}
	tr, err := fetch.join()
	if err != nil {
		return "", nil, nil, err
	}
	if c.restack != nil {
		state = stackPublicationState(state, c.restack)
	}
	chain, err := gtDownstack("ship", state, branch, trunk)
	if err != nil {
		return "", nil, nil, err
	}
	landed, err := gitIsAncestor(ctx, l.dir(), "ship", state[branch].Head, string(tr.Ref()))
	if err != nil {
		return "", nil, nil, err
	}
	if landed {
		problem := fmt.Sprintf("%s/%s already contains %s, so it has no commit left to submit — clear it out with ccx vcs prune, or ship a branch carrying commits of its own", tr.Remote(), tr.Name(), branch)
		return "", nil, nil, errors.New(gtStuck("ship", problem, suffix))
	}
	prepared, err := stackShipPrepared(meta)
	if err != nil {
		return "", nil, nil, err
	}
	sub := gtSubmit{prefix: "ship", suffix: suffix, draft: shipDraft(o), draftAll: o.draft || o.publish, noVerify: o.noVerify, shipTip: branch, prepared: prepared, noPR: o.noPR, target: target}
	if c.restack != nil {
		sub.publication = c.restack
		sub.trunkHead = c.restack.Pin
		sub.leases = stackPublicationLeases(c.restack)
	} else if !o.allLanes {
		others, err := stackOtherLanes(ctx, l.dir(), "ship", branch, chain)
		if err != nil {
			return "", nil, nil, err
		}
		held, err := shipHeldBelow(ctx, l, o, state, chain, branch)
		if err != nil {
			return "", nil, nil, err
		}
		sub.otherLanes = slices.DeleteFunc(slices.Clone(chain), func(name string) bool {
			return held[name].holder == "" && (!others[name] || slices.Contains(o.include, name))
		})
	}
	if o.expectRemote != "" {
		sub.leases = maps.Clone(sub.leases)
		if sub.leases == nil {
			sub.leases = map[string]string{}
		}
		sub.leases[branch] = o.expectRemote
	}
	commonDir, err := c.common(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	members := gtBottomUp(chain)
	if c.restack != nil {
		for _, b := range c.restack.Branches {
			if b.Landed == "" && !slices.Contains(members, b.Name) {
				members = append(members, b.Name)
			}
		}
	}
	_, entries, err := gtSubmitStack(ctx, l, errW, sub, commonDir, state, tr, members, branch)
	if err != nil {
		return "", nil, nil, err
	}
	if o.noPR {
		return "pushed " + branch + gtStackSegment(chain) + shipSep + "not submitted (--no-pr)", nil, nil, nil
	}
	submitted, bodyless, stack = gtPRSegment(branch, chain, meta, entries)
	var above []string
	for _, name := range members[len(chain):] {
		if _, ok := entries[name]; ok {
			above = append(above, name)
		}
	}
	if len(above) > 0 {
		submitted += shipSep + "resubmitted " + strings.Join(above, ", ") + " above " + branch
	}
	return submitted, bodyless, stack, nil
}

// gtSubmitBranch is one branch of an API submit, fully resolved before any
// network or push side effect.
type gtSubmitBranch struct {
	name     string
	head     string
	base     string
	baseSha  string
	pr       int
	title    string
	body     string
	prepared bool
	lease    string
	// leaseSet pins lease even when empty, where an empty lease means the
	// branch must not exist on the remote yet.
	leaseSet bool
	// parkedOn is the graphite-base branch Graphite's pre-submit moved the pull
	// request onto. Graphite retargets it back to base only when that branch
	// already sits at baseSha, so the push moves it there under parkedLease.
	parkedOn    string
	parkedLease string
}

// gtSubmitStack drives one submit over Graphite's API: drop the branches the
// remote trunk already holds, confirm the repo is synced, learn each branch's
// open PR, force-push the rest in one atomic push, then post one entry per
// branch bottom-up, as real gt does, reporting the branches that got one. The
// push comes first so the headSha Graphite records is the one on the remote. A
// branch other than tip whose open pull request already carries exactly this
// head and base is left out of both, so another lane's pull request is never
// resubmitted unchanged.
//
// Every branch's pull request comes back as Graphite answered for it, so the
// report step never asks GitHub the same question again.
func gtSubmitStack(ctx context.Context, l lane, errW io.Writer, s gtSubmit, commonDir string, state gtState, tr vcs.Trunk, branches []string, tip string) ([]string, map[string]stackEntry, error) {
	s.native = l.native
	if s.trunkHead == "" {
		pin, err := gtTrunkHead(ctx, l.dir(), s.prefix, tr)
		if err != nil {
			return nil, nil, err
		}
		s.trunkHead = pin
	}
	state = maps.Clone(state)
	trunk := state[tr.Name()]
	trunk.Head = s.trunkHead
	state[tr.Name()] = trunk
	rewound, err := stackClaimRewound(ctx, l.dir(), state, slices.Sorted(maps.Keys(state)))
	if err != nil {
		return nil, nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(rewound)) {
		if !slices.Contains(branches, name) {
			continue
		}
		if _, err := fmt.Fprintf(errW, "%s: took the commits of %s above %s as its own — gt recorded its parent revision at its own head, and %s was since reset below it\n", s.prefix, name, rewound[name], rewound[name]); err != nil {
			return nil, nil, err
		}
	}
	branches, contained, err := gtDropContained(ctx, l.dir(), s.prefix, tr, state, branches)
	if err != nil {
		return nil, nil, err
	}
	if err := gtAnnounceContained(errW, s.prefix, tr, contained); err != nil {
		return nil, nil, err
	}
	branches, held := gtDropHeld(state, branches)
	if others := slices.DeleteFunc(slices.Clone(branches), func(name string) bool { return !slices.Contains(s.otherLanes, name) }); len(others) > 0 {
		branches = slices.DeleteFunc(branches, func(name string) bool { return slices.Contains(others, name) })
		held = append(held, others...)
		if _, err := fmt.Fprintf(errW, "%s: not pushing %s — another lane's; --all-lanes pushes them\n", s.prefix, strings.Join(others, ", ")); err != nil {
			return nil, nil, fmt.Errorf("%s: name the other lanes' branches: %w", s.prefix, err)
		}
	}
	if len(branches) == 0 {
		if s.publication != nil {
			if err := stackRecordPublication(ctx, l.dir(), s.publication, nil); err != nil {
				return nil, nil, err
			}
		}
		return nil, nil, nil
	}
	owner, name, err := gtRepoOwnerName(ctx, l, s.prefix)
	if err != nil {
		return nil, nil, err
	}
	var reopened map[string]dropPR
	if s.publication != nil {
		if reopened, err = stackReopenBaseGone(ctx, l, owner+"/"+name, tr.Remote(), s.publication); err != nil {
			return nil, nil, err
		}
	}
	client := gtAPI(ctx)
	var synced gtapi.RepoSync
	var infos []gtapi.PullRequestInfo
	var infoErr error
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		if client.IsNative() {
			synced = gtapi.RepoSync{Status: gtapi.RepoSynced}
			return nil
		}
		synced, err = gtRepoSynced(gctx, client, l.root, owner, name)
		return err
	})
	// pull-request-info's failure is held out of the group so an unsynced repo —
	// the diagnosis worth reporting — is read first whichever call returns first.
	g.Go(func() error {
		infos, infoErr = client.PullRequestInfo(gctx, gtapi.PullRequestInfoRequest{
			RepoOwner:        owner,
			RepoName:         name,
			PRHeadRefNames:   branches,
			TrunkBranchNames: []string{tr.Name()},
			Callsite:         "ccx",
		})
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, nil, gtSubmitFailure(err, s)
	}
	if synced.Status != gtapi.RepoSynced {
		problem := fmt.Sprintf("graphite does not sync %s/%s (%s) — add the repo at app.graphite.dev, or stack it on GitHub with git config ccx.stack github", owner, name, synced.Status)
		return nil, nil, &gtAdvice{advice: gtStuck(s.prefix, problem, s.suffix), cause: fmt.Errorf("gtapi: is-repo-synced: %s %s", synced.Status, synced.Message)}
	}
	if infoErr != nil {
		return nil, nil, gtSubmitFailure(infoErr, s)
	}
	known := make(map[string]gtapi.PullRequestInfo, len(infos))
	open := map[string]int{}
	entries := map[string]stackEntry{}
	for _, pr := range infos {
		if pr.State == gtapi.PROpen {
			known[pr.HeadRefName] = pr
			open[pr.HeadRefName] = pr.PRNumber
			entries[pr.HeadRefName] = stackEntry{Branch: pr.HeadRefName, PR: pr.PRNumber, URL: pr.URL, HasBody: strings.TrimSpace(pr.Body) != "", State: string(pr.State)}
		}
	}
	for branch, pr := range reopened {
		if _, listed := open[branch]; !listed {
			open[branch] = pr.Number
			entries[branch] = stackEntry{Branch: branch, PR: pr.Number, URL: pr.URL, HasBody: true, State: string(gtapi.PROpen)}
		}
	}

	last, err := gtmeta.LastSubmitted(ctx, commonDir)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", s.prefix, err)
	}
	plan, err := gtSubmitPlan(ctx, l.dir(), s.prefix, state, tr, branches, held, open, last)
	if err != nil {
		return nil, nil, err
	}
	plan = gtPreparedPlan(plan, s.prepared)
	if s.publication != nil && s.publication.TipOnly {
		plan, err = gtTipOnlyPlan(plan, s.publication)
		if err != nil {
			return nil, nil, err
		}
	}
	if s.publication != nil {
		plan = slices.DeleteFunc(plan, func(b gtSubmitBranch) bool {
			published := s.publication.branch(b.name)
			return published != nil && published.Pinned
		})
	}
	for i, b := range plan {
		if lease, ok := s.leases[b.name]; ok {
			plan[i].lease, plan[i].leaseSet = lease, true
		}
	}
	if client.IsNative() {
		if err := nativeRefuseQueuedChanges(ctx, client, owner, name, s.prefix, plan, known); err != nil {
			return nil, nil, err
		}
	} else {
		tracked, err := gtTrackedOf(commonDir, known)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", s.prefix, err)
		}
		if err := gtRefuseQueueRestack(ctx, l.dir(), client, owner, name, s.prefix, tr, plan, tracked); err != nil {
			return nil, nil, err
		}
		if err := gtParkedBases(ctx, l.dir(), plan, known, s.trunkHead); err != nil {
			return nil, nil, err
		}
	}
	if s.target.branch != "" && s.publication == nil {
		live, err := stackRemoteHeads(ctx, l.dir(), s.prefix, "origin", []string{s.target.branch}, s.trunkHead)
		if err != nil {
			return nil, nil, err
		}
		if err := s.target.settle(ctx, l.dir(), s.target.head, live[s.target.branch]); err != nil {
			return nil, nil, err
		}
		if s.target.adopted != "" {
			if _, err := fmt.Fprintln(errW, s.target.adopted); err != nil {
				return nil, nil, err
			}
		}
	}
	if s.target.branch != "" {
		if err := gtPinTarget(s, plan); err != nil {
			return nil, nil, err
		}
	}
	var unrecorded map[string]bool
	if !client.IsNative() {
		unrecorded, err = gtUnrecordedOf(commonDir, plan)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", s.prefix, err)
		}
	}
	submit, unchanged := gtDropUnchanged(plan, last, known, unrecorded, tip, tr.Name(), s.updateDraft(tip), client.IsNative())
	posted, unopened := gtHoldUnopened(submit, s)
	if slices.ContainsFunc(posted, func(b gtSubmitBranch) bool {
		return b.pr == 0 && b.name == s.shipTip && strings.TrimSpace(b.body) == ""
	}) {
		return nil, nil, errors.New(gtStuck(s.prefix, s.shipTip+" has no pull request, and ship opens none without a body — pass --pr-body-file <body.md>", s.suffix))
	}
	if err := gtAnnounceUnchanged(errW, s.prefix, unchanged); err != nil {
		return nil, nil, err
	}
	if err := gtAnnounceStack(errW, s.prefix, gtPlanNames(posted)); err != nil {
		return nil, nil, err
	}
	if err := gtAnnounceUnopened(errW, s, unopened); err != nil {
		return nil, nil, err
	}
	if err := gtRefuseInherited(ctx, s.prefix, l.dir(), tr, s.trunkHead, plan); err != nil {
		return nil, nil, err
	}
	for _, branch := range branches {
		if s.publication != nil && s.publication.branch(branch) != nil && (s.publication.branch(branch).Kept || s.publication.branch(branch).Stays) {
			continue
		}
		parent := state[branch].Parents[0].Ref
		parentHead := state[parent].Head
		if parent == tr.Name() && s.trunkHead != "" {
			parentHead = s.trunkHead
		}
		contains, err := gitIsAncestor(ctx, l.dir(), s.prefix, parentHead, state[branch].Head)
		if err != nil {
			return nil, nil, err
		}
		if !contains {
			return nil, nil, errors.New(gtStuck(s.prefix, gtOffParent(branch, state[branch].State), s.suffix))
		}
		if pr := open[branch]; pr != 0 && state[branch].Head == parentHead {
			problem := fmt.Sprintf("%s sits at %s's head %s, so pull request #%d %s would carry no commits over its base %s, and GitHub closes a pull request with none — put %s's own commits back first (git reflog %s lists the heads it held), or close #%d if its work already landed",
				branch, parent, shortOID(parentHead), pr, entries[branch].URL, parent, branch, branch, pr)
			return nil, nil, errors.New(gtStuck(s.prefix, problem, s.suffix))
		}
	}
	if len(submit) == 0 {
		if s.publication != nil {
			if err := stackRecordPublication(ctx, l.dir(), s.publication, plan); err != nil {
				return nil, nil, err
			}
		}
		return nil, entries, nil
	}

	if s.publication == nil || !s.publication.Pushed {
		pushed := gtPushedHeads(plan)
		var children []pushChild
		for _, b := range plan {
			if pushed[b.base] == "" {
				children = append(children, pushChild{branch: b.name, head: b.head, parent: b.base})
			}
		}
		if err := refuseOffParentPush(ctx, l.dir(), s.prefix, "origin", tr.Name(), children); err != nil {
			return nil, nil, err
		}
	}
	if err := gtRetargetMergingPushes(ctx, errW, l.dir(), client, owner, name, s, tr, plan, known); err != nil {
		return nil, nil, err
	}

	pre := make([]gtapi.PreSubmitBranch, 0, len(posted))
	for _, b := range posted {
		pre = append(pre, gtapi.PreSubmitBranch{HeadRefName: b.name, PRNumber: b.pr})
	}
	if len(pre) > 0 && !client.IsNative() {
		if _, err := client.PreSubmitPullRequests(ctx, owner, name, pre); err != nil {
			return nil, nil, gtSubmitFailure(err, s)
		}
	}

	heads := cciHeadsBeforePush(ctx, errW, l.dir(), s.prefix, plan)
	if s.publication != nil {
		if err := stackPushPublication(ctx, l.dir(), s, plan); err != nil {
			return nil, nil, err
		}
		if err := stackRecordPublication(ctx, l.dir(), s.publication, plan); err != nil {
			return nil, nil, err
		}
		pushed := gtPushedHeads(plan)
		for i := range posted {
			posted[i].head = pushed[posted[i].name]
		}
	} else {
		if err := gtPushStack(ctx, l.dir(), s, plan); err != nil {
			return nil, nil, err
		}
		if err := gtRecordPushedPublication(ctx, l.dir(), plan); err != nil {
			return nil, nil, err
		}
	}
	heads.post(ctx, errW, l.dir(), s, owner+"/"+name, plan, known)
	versions := make(map[string]gtmeta.Version, len(posted))
	for _, b := range posted {
		versions[b.name] = gtmeta.Version{HeadSha: b.head, BaseSha: b.baseSha, BaseName: b.base}
	}
	if err := gtmeta.RecordSubmitted(ctx, commonDir, versions); err != nil {
		return nil, nil, gtSubmitFailure(err, s)
	}

	var landed []gtapi.SubmittedPR
	var submitted, recorded []gtSubmitBranch
	var unrecordable []string
	defer func() { gtClaimPosted(ctx, errW, l.dir(), s.prefix, owner+"/"+name, submitted, entries) }()
	for i, pr := range gtSubmitPRs(posted, s.createDraft(), s.updateDraft(tip)) {
		pr.InPlace = s.publication != nil && s.publication.retargetsInPlace(pr.Head)
		pr.Move = pr.InPlace || s.publication != nil && slices.Contains(s.publication.Moves, pr.Head)
		out, err := client.SubmitPullRequests(ctx, gtapi.SubmitRequest{
			RepoOwner:       owner,
			RepoName:        name,
			TrunkBranchName: tr.Name(),
			PRs:             []gtapi.SubmitPR{pr},
		})
		if client.IsNative() && err != nil {
			return nil, nil, gtSubmitFailure(gtSubmitPartial(err, pr.Head, landed), s)
		}
		segmented := posted[i]
		var submitErr *gtapi.SubmitError
		if err != nil && errors.As(err, &submitErr) && gtStackCapped(submitErr) {
			segmented.base = gtSegmentBase(pr.Head)
			out, err = gtSubmitOnSegment(ctx, errW, client, l.dir(), s.prefix, owner, name, tr.Name(), posted[i], pr)
			var segmentErr *gtapi.SubmitError
			if err != nil && errors.As(err, &segmentErr) {
				entry, keepErr := gtKeepOnSegment(ctx, l.dir(), commonDir, owner+"/"+name, pr)
				if keepErr != nil {
					return nil, nil, errors.Join(gtSubmitFailure(gtSubmitPartial(err, pr.Head, landed), s), keepErr)
				}
				entries[pr.Head] = entry
				unrecordable = append(unrecordable, fmt.Sprintf("#%d %s (%s)", entry.PR, pr.Head, gtSubmitSplitFailed(segmentErr)))
				submitted = append(submitted, posted[i])
				continue
			}
		}
		if err != nil {
			refusal := gtSubmitFailure(gtSubmitPartial(err, pr.Head, landed), s)
			if !errors.As(err, &submitErr) {
				return nil, nil, refusal
			}
			if posted[i].parkedOn == gtSegmentBase(pr.Head) {
				pr.Base = posted[i].parkedOn
			}
			pull, served, lookupErr := gtServedOnGitHub(ctx, l.dir(), owner+"/"+name, pr)
			if lookupErr != nil {
				return nil, nil, errors.Join(refusal, lookupErr)
			}
			if !served {
				return nil, nil, refusal
			}
			moved, err := gtRetargetOnGitHub(ctx, l.dir(), owner+"/"+name, &pull, pr.Base)
			if err != nil {
				return nil, nil, errors.Join(refusal, err)
			}
			if moved {
				if err := gtMarkUnrecorded(commonDir, pr.Head); err != nil {
					return nil, nil, err
				}
				if _, err := fmt.Fprintf(errW, "%s: warning: graphite refused %s, so ccx moved GitHub's PR #%d %s carrying the pushed head %s onto %s through GitHub alone; Graphite does not track it, so run ccx vcs stack submit after each parent lands to re-set its base\n",
					s.prefix, gtSubmitSplitFailed(submitErr), pull.Number, pull.HTMLURL, shortOID(pr.HeadSha), pr.Base); err != nil {
					return nil, nil, fmt.Errorf("%s: name the pull request Graphite does not track: %w", s.prefix, err)
				}
			} else if _, err := fmt.Fprintf(errW, "%s: graphite refused %s, but GitHub's PR #%d %s already carries the pushed head %s on %s, so the push alone submitted it\n",
				s.prefix, gtSubmitSplitFailed(submitErr), pull.Number, pull.HTMLURL, shortOID(pr.HeadSha), pr.Base); err != nil {
				return nil, nil, fmt.Errorf("%s: name the pull request GitHub already serves: %w", s.prefix, err)
			}
			entries[pr.Head] = stackEntry{Branch: pr.Head, PR: pull.Number, URL: pull.HTMLURL, HasBody: strings.TrimSpace(pull.Body) != "", State: string(gtapi.PROpen)}
			submitted = append(submitted, posted[i])
			continue
		}
		if client.IsNative() {
			publishedRefs := make(map[string]nativemeta.PullRequest, len(out))
			for _, created := range out {
				publishedRefs[created.Head] = nativemeta.PullRequest{Number: created.PRNumber, ID: created.PRID, URL: created.PRURL, StackNumber: created.StackNumber}
				for _, warning := range created.Warnings {
					if _, err := fmt.Fprintf(errW, "%s: warning: %s\n", s.prefix, warning); err != nil {
						return nil, nil, fmt.Errorf("%s: report %s: %w", s.prefix, created.Head, err)
					}
				}
			}
			if err := nativemeta.RecordPullRequests(ctx, commonDir, publishedRefs); err != nil {
				return nil, nil, gtSubmitFailure(gtSubmitPartial(fmt.Errorf("record native stack PR references: %w", err), pr.Head, append(landed, out...)), s)
			}
		}
		if !client.IsNative() {
			if err := gtClearUnrecorded(commonDir, posted[i].name); err != nil {
				return nil, nil, err
			}
			if segmented.base != gtSegmentBase(pr.Head) {
				if err := gtDropSegment(ctx, errW, l.dir(), s.prefix, owner+"/"+name, posted[i]); err != nil {
					return nil, nil, err
				}
			}
		}
		recorded = append(recorded, segmented)
		landed = append(landed, out...)
		submitted = append(submitted, posted[i])
		if posted[i].pr != 0 {
			for _, moved := range out {
				if moved.PRNumber == posted[i].pr {
					continue
				}
				if _, err := fmt.Fprintf(errW, "%s: moved %s's pull request #%d out of its native GitHub stack into #%d %s on %s, and closed #%d with a comment naming it\n", s.prefix, moved.Head, posted[i].pr, moved.PRNumber, moved.PRURL, pr.Base, posted[i].pr); err != nil {
					return nil, nil, fmt.Errorf("%s: report the moved pull request of %s: %w", s.prefix, moved.Head, err)
				}
				entries[moved.Head] = stackEntry{Branch: moved.Head, PR: moved.PRNumber, URL: moved.PRURL, HasBody: entries[moved.Head].HasBody, State: string(gtapi.PROpen)}
				submitted[len(submitted)-1].pr = 0
			}
			continue
		}
		for _, created := range out {
			entries[created.Head] = stackEntry{Branch: created.Head, PR: created.PRNumber, URL: created.PRURL, HasBody: strings.TrimSpace(posted[i].body) != "", State: string(gtapi.PROpen), metaApplied: posted[i].prepared}
		}
	}
	if !client.IsNative() {
		if err := gtConfirmVersions(ctx, client, owner, name, tr.Name(), recorded, s.updateDraft(tip)); err != nil {
			return nil, nil, gtSubmitFailure(err, s)
		}
	}
	gtRecordPushed(ctx, errW, owner+"/"+name, posted, entries)
	if len(unrecordable) > 0 {
		return nil, nil, fmt.Errorf("%s: graphite refused to record %s even on a segment base, so each stays open through GitHub alone on that copy of its parent, which no landing deletes; run ccx vcs stack submit again once the branches below it land", s.prefix, strings.Join(unrecordable, ", "))
	}
	return gtPlanNames(posted), entries, nil
}

// gtServedOnGitHub reports whether GitHub's open pull request for a branch
// Graphite refused carries the pushed head and draft state the refused entry
// asked for, leaving the base to move through GitHub. Graphite answers "Pull
// request not found" for an open pull request it has no record of, and the
// push alone has then already moved the pull request's head on GitHub.
func gtServedOnGitHub(ctx context.Context, dir render.Dir, nwo string, pr gtapi.SubmitPR) (ghPull, bool, error) {
	pull, found, err := gtOpenPull(ctx, dir, nwo, pr.Head)
	if err != nil || !found {
		return ghPull{}, false, err
	}
	served := pull.Head.SHA == pr.HeadSha &&
		(pr.PRNumber == 0 || pull.Number == pr.PRNumber) &&
		(pr.Draft == nil || *pr.Draft == pull.Draft)
	return pull, served, nil
}

func gtHoldUnopened(submit []gtSubmitBranch, s gtSubmit) (posted []gtSubmitBranch, held []string) {
	if s.noPR {
		return nil, nil
	}
	for _, b := range submit {
		if b.pr == 0 && b.name != s.shipTip && !s.prepared[b.name].complete() {
			held = append(held, b.name)
			continue
		}
		posted = append(posted, b)
	}
	return posted, held
}

func gtAnnounceUnopened(errW io.Writer, s gtSubmit, held []string) error {
	for _, branch := range held {
		open := "ccx vcs ship --no-commit --tip-only"
		if s.publication != nil && slices.Contains(s.publication.NewPRs, branch) {
			open += " --new-pr " + branch
		}
		if _, err := fmt.Fprintf(errW, "%s: pushed, not submitted: %s has no pull request, and none opens without a prepared title and body — open it from its checkout with %s --pr-title <title> --pr-body-file <body.md>\n", s.prefix, branch, open); err != nil {
			return fmt.Errorf("%s: name the branches left without a pull request: %w", s.prefix, err)
		}
	}
	return nil
}

const (
	gtVersionAttempts = 3
	gtVersionSettle   = time.Second
)

// gtConfirmVersions reads back each updated pull request and re-posts the ones
// whose newest Graphite version still names another head. A submit can land
// before Graphite records the push it describes, leaving the merge queue to
// read the pull request's head as moved until something submits it again.
func gtConfirmVersions(ctx context.Context, client *gtapi.Client, owner, name, trunk string, submit []gtSubmitBranch, update func(branch string) *bool) error {
	stale := slices.DeleteFunc(slices.Clone(submit), func(b gtSubmitBranch) bool { return b.pr == 0 })
	for attempt := 1; len(stale) > 0; attempt++ {
		infos, err := client.PullRequestInfo(ctx, gtapi.PullRequestInfoRequest{
			RepoOwner:        owner,
			RepoName:         name,
			PRHeadRefNames:   gtPlanNames(stale),
			TrunkBranchNames: []string{trunk},
			Callsite:         "ccx",
		})
		if err != nil {
			return err
		}
		recorded := map[string]string{}
		for _, pr := range infos {
			if pr.State == gtapi.PROpen {
				recorded[pr.HeadRefName] = pr.Newest().HeadSha
			}
		}
		stale = slices.DeleteFunc(stale, func(b gtSubmitBranch) bool {
			head, open := recorded[b.name]
			return !open || head == b.head
		})
		if len(stale) == 0 {
			return nil
		}
		if attempt == gtVersionAttempts {
			behind := make([]string, len(stale))
			for i, b := range stale {
				at := "no version"
				if head := recorded[b.name]; head != "" {
					at = shortOID(head)
				}
				behind[i] = fmt.Sprintf("#%d at %s, pushed %s", b.pr, at, shortOID(b.head))
			}
			return fmt.Errorf("graphite still records %s after %d submits — rerun ccx vcs stack submit so the merge queue reads the pushed head", strings.Join(behind, "; "), attempt)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * gtVersionSettle):
		}
		for _, pr := range gtSubmitPRs(stale, nil, update) {
			if _, err := client.SubmitPullRequests(ctx, gtapi.SubmitRequest{RepoOwner: owner, RepoName: name, TrunkBranchName: trunk, PRs: []gtapi.SubmitPR{pr}}); err != nil {
				return err
			}
		}
	}
	return nil
}

// gtRecordPushed writes each pushed head into the shared pull request cache so
// a status read before GitHub shows the push answers with the head that was
// pushed; the cache is advisory, so a write that fails only warns.
func gtRecordPushed(ctx context.Context, errW io.Writer, repo string, submit []gtSubmitBranch, entries map[string]stackEntry) {
	heads := map[int]string{}
	for _, b := range submit {
		if e := entries[b.name]; e.PR != 0 {
			heads[e.PR] = b.head
		}
	}
	if len(heads) == 0 {
		return
	}
	store, err := openPRState(ctx, repo, errW)
	if err == nil {
		err = store.Pushed(ctx, heads)
	}
	if err != nil {
		_, _ = fmt.Fprintf(errW, "ship: record the pushed heads in the pull request cache: %v\n", err)
	}
}

// gtPreparedPlan opens each new pull request with the title and body its
// caller prepared, so a description never starts life as the commit message
// and never depends on a restate after the submit.
func gtPreparedPlan(plan []gtSubmitBranch, prepared map[string]stackShipMeta) []gtSubmitBranch {
	for i, b := range plan {
		meta, ok := prepared[b.name]
		if !ok || b.pr != 0 {
			continue
		}
		if meta.Title != "" {
			plan[i].title = meta.Title
		}
		if meta.Body != nil {
			plan[i].body = *meta.Body
		}
		plan[i].prepared = true
	}
	return plan
}

func gtTipOnlyPlan(plan []gtSubmitBranch, run *stackRebaseRun) ([]gtSubmitBranch, error) {
	if run.Tip == "" {
		return nil, errors.New("ship: --tip-only has no child publication")
	}
	for _, branch := range plan {
		if branch.name == run.Tip {
			return []gtSubmitBranch{branch}, nil
		}
	}
	return nil, fmt.Errorf("ship: --tip-only child %s is absent from the publication plan", run.Tip)
}

// gtDropUnchanged leaves out a branch whose open pull request already carries
// this head and base, whose newest version records the same parent, and, on a
// native lane, which sits right above its parent's in one native stack, or in
// none when another open pull request already follows its parent there. Off a
// native lane it keeps a branch whose parent is resubmitted: Graphite's
// pre-submit moves every open child the submit leaves out onto a graphite-base.
func gtDropUnchanged(plan []gtSubmitBranch, last map[string]gtmeta.Version, known map[string]gtapi.PullRequestInfo, unrecorded map[string]bool, tip, trunk string, update func(branch string) *bool, native bool) (submit []gtSubmitBranch, unchanged []string) {
	resubmitted := map[string]bool{}
	for _, b := range plan {
		now := gtmeta.Version{HeadSha: b.head, BaseSha: b.baseSha, BaseName: b.base}
		pr, open := known[b.name]
		newest := pr.Newest()
		draft := update(b.name)
		base := b.base
		if !native && pr.BaseRefName == gtSegmentBase(b.name) && !unrecorded[b.name] {
			base = pr.BaseRefName
		}
		parent, parented := known[b.base]
		linked := !native || b.base == trunk || !parented && pr.StackNumber != 0 || nativeStackLinksAbove(pr, b.base, parent.PRNumber) || nativeLoneFork(pr, parent)
		if b.name != tip && (native || !resubmitted[b.base]) && b.pr != 0 && open && linked && (draft == nil || pr.IsDraft == *draft) && last[b.name] == now && pr.BaseRefName == base && newest.BaseName == base && newest.HeadSha == b.head && newest.BaseSha == b.baseSha {
			unchanged = append(unchanged, b.name)
			continue
		}
		resubmitted[b.name] = true
		submit = append(submit, b)
	}
	return submit, unchanged
}

// gtRestackSettle is how long graphite-app's pushed restack of every pull
// request still reading REBASING must stand untouched before the status counts
// as stale: a pull request can read REBASING for 25 minutes after graphite-app
// pushed the whole stack, with its second pass coming six minutes after the first.
const gtRestackSettle = 10 * time.Minute

// gtRestackPublished reports whether graphite-app already pushed its restack of
// every pull request in rebasing: each one's newest version is graphite-app's
// own, authorless and onto the base the pull request names, origin still holds
// that head, and the newest of them is at least gtRestackSettle old.
func gtRestackPublished(ctx context.Context, dir render.Dir, prefix, remote string, rebasing []gtapi.PullRequestInfo, now time.Time) (bool, error) {
	var settled time.Time
	branches := make([]string, 0, len(rebasing))
	for _, pr := range rebasing {
		v := pr.Newest()
		if !v.IsGraphiteGenerated || v.AuthorGithubHandle != "" || v.BaseName != pr.BaseRefName {
			return false, nil
		}
		at, err := time.Parse(time.RFC3339, v.CreatedAt)
		if err != nil {
			return false, fmt.Errorf("%s: #%d's newest Graphite version has createdAt %q: %w", prefix, pr.PRNumber, v.CreatedAt, err)
		}
		if at.After(settled) {
			settled = at
		}
		branches = append(branches, pr.HeadRefName)
	}
	if now.Sub(settled) < gtRestackSettle {
		return false, nil
	}
	heads, err := stackListRemoteHeads(ctx, dir, prefix, remote, branches)
	if err != nil {
		return false, err
	}
	for _, pr := range rebasing {
		if heads[pr.HeadRefName] != pr.Newest().HeadSha {
			return false, nil
		}
	}
	return true, nil
}

// gtRefuseQueueRestack refuses a submit over a pull request the merge queue
// parked on graphite-base/N after its parent landed while Graphite still
// restacks it: moving that branch drops the new parent's commits, and a push
// onto trunk races graphite-app's force-push. One Graphite reads as anything
// else has no restack coming and would otherwise sit parked indefinitely.
func gtRefuseQueueRestack(ctx context.Context, dir render.Dir, client *gtapi.Client, owner, name, prefix string, tr vcs.Trunk, plan []gtSubmitBranch, known map[string]gtapi.PullRequestInfo) error {
	if len(plan) == 0 || len(known) == 0 {
		return nil
	}
	stack := make([]gtapi.PullRequestInfo, 0, len(known))
	for _, branch := range slices.Sorted(maps.Keys(known)) {
		stack = append(stack, known[branch])
	}
	statuses, err := shipQueueStatuses(ctx, client, owner, name, stack)
	if err != nil {
		return fmt.Errorf("%s: read whether Graphite is restacking the stack's pull requests: %w", prefix, err)
	}
	rerun := "re-run"
	if prefix == stackRebasePrefix {
		rerun = "run ccx vcs stack continue, which publishes the saved run without redoing a resolution"
	}
	var rebasing []gtapi.PullRequestInfo
	var named []string
	for _, branch := range slices.Sorted(maps.Keys(known)) {
		if pr := known[branch]; !pr.IsBaseRefGraphiteBase && statuses[pr.PRNumber] == gtapi.MergeabilityRebasing {
			rebasing = append(rebasing, pr)
			named = append(named, fmt.Sprintf("#%d (%s)", pr.PRNumber, branch))
		}
	}
	if len(rebasing) > 0 {
		published, err := gtRestackPublished(ctx, dir, prefix, tr.Remote(), rebasing, time.Now())
		if err != nil {
			return err
		}
		if !published {
			return fmt.Errorf("%s: Graphite is restacking %s after a parent landed (mergeability REBASING), and force-pushes its own restack of each one and of every pull request stacked on it; pushing now races that restack and leaves origin on a mix of both — wait until Graphite reports none of them REBASING, or until the restack it pushed of each has stood on origin for %s, then %s",
				prefix, strings.Join(named, ", "), gtRestackSettle, rerun)
		}
	}
	from := map[string]string{}
	var parents []string
	for _, b := range plan {
		pr := known[b.name]
		parent := pr.Newest().BaseName
		if !pr.IsBaseRefGraphiteBase || parent == "" || parent == tr.Name() {
			continue
		}
		from[b.name] = parent
		if !slices.Contains(parents, parent) {
			parents = append(parents, parent)
		}
	}
	if len(parents) == 0 {
		return nil
	}
	infos, err := client.PullRequestInfo(ctx, gtapi.PullRequestInfoRequest{
		RepoOwner:        owner,
		RepoName:         name,
		PRHeadRefNames:   parents,
		TrunkBranchNames: []string{tr.Name()},
		Callsite:         "ccx",
	})
	if err != nil {
		return fmt.Errorf("%s: read the parents Graphite parked pull requests off: %w", prefix, err)
	}
	landed := map[string]int{}
	for _, info := range infos {
		if pruneLanded(ctx, dir, tr.Name(), info) {
			landed[info.HeadRefName] = info.PRNumber
		}
	}
	for _, b := range plan {
		parent := from[b.name]
		number, ok := landed[parent]
		pr := known[b.name]
		if parent == "" || !ok || !gtapi.Restacking(statuses[pr.PRNumber]) {
			continue
		}
		race := fmt.Sprintf("drops commits from #%d", pr.PRNumber)
		if b.base == tr.Name() {
			race = fmt.Sprintf("graphite-app force-pushes its own restack over this push — wait until #%d's base leaves %s, then %s; if no restack comes, retarget it off with %s and %s",
				pr.PRNumber, pr.BaseRefName, rerun, ghCommand(ghPatchPullArgv(owner+"/"+name, pr.PRNumber, "-f", "base="+tr.Name())), rerun)
		} else {
			race += fmt.Sprintf(" — wait until #%d's base leaves %s, then %s", pr.PRNumber, pr.BaseRefName, rerun)
		}
		return fmt.Errorf("%s: #%d sits on %s while Graphite's merge queue restacks it onto %s after its parent %s landed as #%d; submitting %s onto %s now races that restack and %s",
			prefix, pr.PRNumber, pr.BaseRefName, tr.Name(), parent, number, b.name, b.base, race)
	}
	return nil
}

// gtParkedBases marks each branch whose pull request Graphite parked on a
// graphite-base branch, leased on where that branch stands on the remote now.
func gtParkedBases(ctx context.Context, dir render.Dir, plan []gtSubmitBranch, known map[string]gtapi.PullRequestInfo, trunkHead string) error {
	for i, b := range plan {
		if pr := known[b.name]; pr.IsBaseRefGraphiteBase || pr.BaseRefName == gtSegmentBase(b.name) {
			plan[i].parkedOn = pr.BaseRefName
		}
	}
	return gtLeaseParked(ctx, dir, plan, trunkHead)
}

// gtLeaseParked leases each parked graphite-base branch on where it stands on
// the remote now, and drops the move of one Graphite already deleted.
func gtLeaseParked(ctx context.Context, dir render.Dir, plan []gtSubmitBranch, negotiationTip string) error {
	var parked []string
	for _, b := range plan {
		if b.parkedOn != "" {
			parked = append(parked, b.parkedOn)
		}
	}
	if len(parked) == 0 {
		return nil
	}
	heads, err := stackRemoteHeads(ctx, dir, stackRebasePrefix, "origin", parked, negotiationTip)
	if err != nil {
		return err
	}
	for i, b := range plan {
		if b.parkedOn == "" {
			continue
		}
		if heads[b.parkedOn] == "" {
			plan[i].parkedOn, plan[i].parkedLease = "", ""
			continue
		}
		plan[i].parkedLease = heads[b.parkedOn]
	}
	return nil
}

// gtAnnounceUnchanged names the branches a submit left alone because their pull
// requests already carry what it would have pushed.
func gtAnnounceUnchanged(errW io.Writer, prefix string, unchanged []string) error {
	if len(unchanged) == 0 {
		return nil
	}
	if _, err := fmt.Fprintf(errW, "%s: not resubmitting %s, unchanged since its last submit: %s\n", prefix, gtBranchCount(len(unchanged)), strings.Join(unchanged, ", ")); err != nil {
		return fmt.Errorf("%s: name the unchanged branches: %w", prefix, err)
	}
	return nil
}

// gtTrunkRef resolves the remote-tracking trunk a submit anchors on, fetching
// that one ref first: against a local trunk left behind, a branch whose commits
// are already upstream reads as a stack member, and graphite refuses the empty
// pull request that follows. The fetch moves no local branch and no working
// copy — gt still owns restacking — and is shared with every worktree of the
// clone fetching the same trunk at once.
func gtTrunkRef(ctx context.Context, dir render.Dir, prefix, trunk string) (vcs.Trunk, error) {
	remote, err := vcs.GitRemoteFor(ctx, dir, "HEAD")
	if err != nil {
		return vcs.Trunk{}, fmt.Errorf("%s: %w", prefix, err)
	}
	ref := "refs/remotes/" + remote + "/" + trunk
	_, code, stderr, err := render.RunCLIExitCode(ctx, dir, "git", []string{"show-ref", "--verify", "--quiet", ref})
	if err != nil {
		return vcs.Trunk{}, fmt.Errorf("%s: git show-ref %s: %w", prefix, ref, err)
	}
	if code != 0 && (code != 1 || stderr != "") {
		return vcs.Trunk{}, fmt.Errorf("%s: git show-ref %s: exit %d: %s", prefix, ref, code, stderr)
	}
	args := []string{"--no-tags", "--no-write-fetch-head"}
	if code == 0 {
		args = append(args, "--negotiation-tip="+ref)
	}
	if _, err := sharedFetch(ctx, dir, prefix, remote, trunk, 0, func() error {
		return gitFetch(ctx, dir, append(args, remote, trunk)...)
	}); err != nil {
		return vcs.Trunk{}, fmt.Errorf("%s: git fetch %s %s: %w", prefix, remote, trunk, err)
	}
	return gtTrunkRefAt(ctx, dir, prefix, remote, trunk)
}

const gitFetchAttempts = 6

func gitFetch(ctx context.Context, dir render.Dir, args ...string) error {
	packs, captureErr := vcs.CapturePackIndexes(ctx, dir)
	if captureErr != nil {
		slog.DebugContext(ctx, "capture fetch pack indexes", "error", captureErr)
	}
	delay := 100 * time.Millisecond
	for attempt := 1; ; attempt++ {
		_, err := runRemoteGit(ctx, dir, append([]string{"fetch"}, args...))
		if err == nil {
			if captureErr == nil {
				if err := packs.Publish(ctx, dir); err != nil {
					slog.DebugContext(ctx, "publish fetch pack index", "error", err)
				}
			}
			return nil
		}
		if attempt == gitFetchAttempts || !strings.Contains(err.Error(), "cannot lock ref") && !strings.Contains(err.Error(), "shallow.lock") {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(delay):
		}
		delay *= 2
	}
}

var (
	remoteRetryWaits       = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}
	transientRemotePattern = regexp.MustCompile(`HTTP (5\d\d|429)|returned error: (5\d\d|429)|early EOF|the remote end hung up unexpectedly|(?i:connection reset)|unexpected disconnect while reading sideband packet|(Operation|Connection) timed out|i/o timeout|TLS handshake timeout|overloaded`)
	transientRemoteVeto    = regexp.MustCompile(`\[(remote )?rejected\]|(HTTP|returned error:) 4([01]\d|2[0-8]|[3-9]\d)`)
)

func transientRemote(failure string) bool {
	return transientRemotePattern.MatchString(failure) && !transientRemoteVeto.MatchString(failure)
}

func retryTransient(ctx context.Context, run func() error) (int, error) {
	for tries := 1; ; tries++ {
		err := run()
		if err == nil || tries > len(remoteRetryWaits) || !transientRemote(err.Error()) {
			return tries, err
		}
		select {
		case <-ctx.Done():
			return tries, errors.Join(err, ctx.Err())
		case <-time.After(remoteRetryWaits[tries-1]):
		}
	}
}

func runRemoteGit(ctx context.Context, dir render.Dir, argv []string) (string, error) {
	var out string
	tries, err := retryTransient(ctx, func() error {
		var err error
		out, err = render.RunCLI(ctx, dir, "git", argv)
		return err
	})
	if err != nil && tries > 1 {
		return "", fmt.Errorf("%w (after %d tries)", err, tries)
	}
	return out, err
}

// gtTrunkFetch is one gtTrunkRef in flight, so the round trip runs under the
// staging and the commit rather than after them: it reads nothing they produce,
// and past the preflight only a move onto --parent, which joins it first, reads
// the ref it moves before the submit does.
type gtTrunkFetch struct {
	done   chan struct{}
	cancel context.CancelFunc
	tr     vcs.Trunk
	err    error
}

// gtStartTrunkFetch takes the trunk the preflight resolved, which no commit renames.
func gtStartTrunkFetch(ctx context.Context, dir render.Dir, prefix, trunk string) *gtTrunkFetch {
	ctx, cancel := context.WithCancel(ctx)
	f := &gtTrunkFetch{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(f.done)
		f.tr, f.err = gtTrunkRef(ctx, dir, prefix, trunk)
	}()
	return f
}

func (f *gtTrunkFetch) join() (vcs.Trunk, error) {
	<-f.done
	return f.tr, f.err
}

// stop is join for a run that ended before the submit, waiting so no fetch
// outlives the command.
func (f *gtTrunkFetch) stop() {
	f.cancel()
	<-f.done
}

// gtTrunkRefOffline reads the remote-tracking trunk without fetching, for the
// checks that run on every ship rather than only on a submit. Containment only
// grows, so a ref left behind still answers "already in trunk" correctly where a
// fetch would only widen the answer.
func gtTrunkRefOffline(ctx context.Context, dir render.Dir, prefix, trunk string) (vcs.Trunk, error) {
	remote, err := vcs.GitRemoteFor(ctx, dir, "HEAD")
	if err != nil {
		return vcs.Trunk{}, fmt.Errorf("%s: %w", prefix, err)
	}
	return gtTrunkRefAt(ctx, dir, prefix, remote, trunk)
}

func gtTrunkRefAt(ctx context.Context, dir render.Dir, prefix, remote, trunk string) (vcs.Trunk, error) {
	tr, err := vcs.TrunkFromName(ctx, dir, remote, trunk)
	if err != nil {
		return vcs.Trunk{}, fmt.Errorf("%s: %w", prefix, err)
	}
	return tr, nil
}

// gtTrunkHead resolves the commit the remote trunk stands at — the base sha a
// submit sends for a branch stacked on trunk, in place of the local trunk's own.
func gtTrunkHead(ctx context.Context, dir render.Dir, prefix string, tr vcs.Trunk) (string, error) {
	out, err := render.RunCLI(ctx, dir, "git", []string{"rev-parse", "--verify", string(tr.Ref())})
	if err != nil {
		return "", fmt.Errorf("%s: git rev-parse %s: %w", prefix, tr.Ref(), err)
	}
	return strings.TrimSpace(out), nil
}

// gtDropContained splits branches into the ones a submit has work for and the
// ones the remote trunk already holds, which have nothing to push and no pull
// request to open. Both halves keep the bottom-up order.
func gtDropContained(ctx context.Context, dir render.Dir, prefix string, tr vcs.Trunk, state gtState, branches []string) (submit, contained []string, err error) {
	for _, name := range branches {
		in, err := gitIsAncestor(ctx, dir, prefix, state[name].Head, state[tr.Name()].Head)
		if err != nil {
			return nil, nil, err
		}
		if in {
			contained = append(contained, name)
			continue
		}
		submit = append(submit, name)
	}
	return submit, contained, nil
}

// gtDropHeld splits off the downstack branches gt is holding, which a submit
// leaves where they are and never pushes. The branch being submitted is kept
// whatever its state.
func gtDropHeld(state gtState, branches []string) (submit, held []string) {
	for i, name := range branches {
		if state[name].State != "" && i < len(branches)-1 {
			held = append(held, name)
			continue
		}
		submit = append(submit, name)
	}
	return submit, held
}

// gtSyncSchema is the on-disk format version of the cached repo-sync verdict; a
// mismatch reads as a miss.
const gtSyncSchema = 1

// gtSyncTTL bounds how long a cached sync verdict is served.
const gtSyncTTL = 24 * time.Hour

// gtSyncRecord is one repo's cached SYNCED verdict, a sibling of its GitHub
// metadata record. Only that verdict is stored: every other one aborts the
// submit, so no run is left to serve a cached refusal to.
type gtSyncRecord struct {
	Schema    int       `json:"schema"`
	FetchedAt time.Time `json:"fetched_at"`
}

// gtRepoSynced asks Graphite whether it mirrors owner/name, serving a cached
// verdict when one is on disk so a synced repository pays for the round trip at
// most once a day.
func gtRepoSynced(ctx context.Context, client *gtapi.Client, root, owner, name string) (gtapi.RepoSync, error) {
	path, err := gtSyncCachePath(ctx, root)
	if err != nil {
		return gtapi.RepoSync{}, err
	}
	if readGTSyncRecord(path) {
		return gtapi.RepoSync{Status: gtapi.RepoSynced}, nil
	}

	var synced gtapi.RepoSync
	err = cache.WithLock(ctx, filepath.Dir(path), "gtsync", func() error {
		// Re-read under the lock: a concurrent submit on the same repo has likely
		// already paid for the answer this one was about to ask for.
		if readGTSyncRecord(path) {
			synced = gtapi.RepoSync{Status: gtapi.RepoSynced}
			return nil
		}
		got, err := client.IsRepoSynced(ctx, owner, name)
		if err != nil {
			return err
		}
		synced = got
		if got.Status != gtapi.RepoSynced {
			return nil
		}
		data, err := json.Marshal(gtSyncRecord{Schema: gtSyncSchema, FetchedAt: time.Now()})
		if err != nil {
			return fmt.Errorf("marshal graphite sync verdict for %q: %w", root, err)
		}
		return cache.Store(path, data, 0o600)
	})
	if err != nil {
		return gtapi.RepoSync{}, err
	}
	return synced, nil
}

// gtSyncCachePath resolves the cached sync verdict for the repository root
// belongs to, a sibling of its GitHub metadata record and its gt-reachability
// verdict. The key is the repository, so its linked worktrees share one answer.
func gtSyncCachePath(ctx context.Context, root string) (string, error) {
	repoPath, err := vcs.RepoCachePath(ctx, root)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(repoPath), "gtsync.json"), nil
}

func readGTSyncRecord(path string) bool {
	data, err := os.ReadFile(path) //nolint:gosec // path is rooted at the cache dir and keyed by sha256 hex
	if err != nil {
		return false
	}
	var rec gtSyncRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.Schema != gtSyncSchema {
		return false
	}
	return time.Since(rec.FetchedAt) < gtSyncTTL
}

// gtRepoOwnerName resolves the GitHub repository the API submit names, from
// the lane's cached record when the gate already read it.
func gtRepoOwnerName(ctx context.Context, l lane, prefix string) (string, string, error) {
	repo := l.repo
	if repo == nil {
		looked, err := vcs.LookupRepo(ctx, l.dir(), false)
		if err != nil {
			return "", "", fmt.Errorf("%s: a graphite submit needs GitHub metadata: %w", prefix, err)
		}
		repo = &looked
	}
	owner, name, ok := strings.Cut(repo.NameWithOwner, "/")
	if !ok {
		return "", "", fmt.Errorf("%s: malformed repository name %q", prefix, repo.NameWithOwner)
	}
	return owner, name, nil
}

// gtSubmitPlan resolves each branch of the submit from gt's own state: its
// head, its open PR, and the lease of its last submitted version. A branch with
// no PR gets the title and body a create requires. One stacked on a branch gt
// holds stays on it; one stacked on neither that nor another branch of this
// submit is anchored on the remote trunk, not on gt's local sha.
func gtSubmitPlan(ctx context.Context, dir render.Dir, prefix string, state gtState, tr vcs.Trunk, branches, held []string, open map[string]int, last map[string]gtmeta.Version) ([]gtSubmitBranch, error) {
	trunkHead := state[tr.Name()].Head
	stacked := make(map[string]bool, len(branches))
	for _, name := range branches {
		stacked[name] = true
	}
	plan := make([]gtSubmitBranch, 0, len(branches))
	for _, name := range branches {
		s := state[name]
		b := gtSubmitBranch{
			name:    name,
			head:    s.Head,
			base:    s.Parents[0].Ref,
			baseSha: s.Parents[0].SHA,
			pr:      open[name],
			lease:   last[name].HeadSha,
		}
		switch {
		case stacked[b.base]:
		case slices.Contains(held, b.base) || state[b.base].State != "":
			b.baseSha = state[b.base].Head
		default:
			b.base, b.baseSha = tr.Name(), trunkHead
		}
		if b.pr == 0 {
			title, body, err := gtCreateMeta(ctx, dir, prefix, b.name, b.head, b.baseSha, b.base)
			if err != nil {
				return nil, err
			}
			b.title, b.body = title, body
		}
		plan = append(plan, b)
	}
	return plan, nil
}

// gtCreateMeta derives a created PR's title and body from the branch's first
// commit above rev — a deliberate divergence from gt submit --no-edit, which
// creates PRs with empty bodies. Refusals name base, never rev. The
// Claude-Session-Id trailer is dropped from the body, the same line the
// non-graphite lane keeps out of descriptions by never passing --fill.
func gtCreateMeta(ctx context.Context, dir render.Dir, prefix, branch, head, rev, base string) (string, string, error) {
	out, err := render.RunCLI(ctx, dir, "git", []string{"log", "--reverse", "--format=%s%x00%b%x00", rev + ".." + head})
	if err != nil {
		return "", "", fmt.Errorf("%s: git log %s..%s: %w", prefix, rev, head, err)
	}
	fields := strings.Split(out, "\x00")
	if len(fields) < 3 {
		return "", "", fmt.Errorf("%s: %s holds no commit of its own above %s, and GitHub opens no pull request without one — commit to %s first", prefix, branch, base, branch)
	}
	title := strings.TrimPrefix(fields[0], "\n")
	if title == "" {
		return "", "", fmt.Errorf("%s: the first commit on %s above %s has an empty subject, and graphite needs a title to create a pull request — give that commit a subject line", prefix, branch, base)
	}
	return title, gtStripSessionTrailer(fields[1]), nil
}

func gtStripSessionTrailer(body string) string {
	lines := strings.Split(body, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(line, "Claude-Session-Id: ") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// gtPushArgv is the one atomic multi-ref push gt submit makes for a whole
// stack: every branch's lease, then every branch's refspec. The hook decision
// rides along: without --no-verify a repository's pre-push hook runs the suite
// the commit was told to skip.
func gtPushArgv(s gtSubmit, plan []gtSubmitBranch) []string {
	argv := pushArgv("origin")
	for _, b := range plan {
		lease := "--force-with-lease"
		if b.lease != "" || b.leaseSet {
			lease += "=refs/heads/" + b.name + ":" + b.lease
		}
		argv = append(argv, lease)
		if b.parkedOn != "" {
			argv = append(argv, "--force-with-lease=refs/heads/"+b.parkedOn+":"+b.parkedLease)
		}
	}
	argv = append(argv, "--progress")
	for _, b := range plan {
		argv = append(argv, b.head+":refs/heads/"+b.name)
		if b.parkedOn != "" {
			argv = append(argv, b.baseSha+":refs/heads/"+b.parkedOn)
		}
	}
	if s.noVerify {
		argv = append(argv, "--no-verify")
	}
	return append(argv, "--atomic")
}

// gtPushStack force-pushes the whole stack under each branch's last submitted
// lease, so a remote someone else advanced is refused rather than overwritten
// and no ref moves unless all of them do. A lease is behind the remote when this
// repository pushed the branch outside a submit, which records no lease; the
// push is retried once on the remote's head where this repository vouches for
// it, and refused for any branch whose remote moved by other hands.
func gtPushStack(ctx context.Context, dir render.Dir, s gtSubmit, plan []gtSubmitBranch) error {
	if err := thinRefuseAdoptedPush(ctx, dir, s.prefix, slices.Collect(maps.Keys(gtPushedHeads(plan)))); err != nil {
		return err
	}
	err := gtRunPush(ctx, dir, s, plan)
	if err == nil {
		return gitRecordPush(ctx, dir, "origin", gtPushedHeads(plan))
	}
	if !gitPushStaleLease(err) {
		return gtPushFailure(s, plan, err)
	}
	var moved []string
	for _, name := range gtStaleRefs(err) {
		i := slices.IndexFunc(plan, func(b gtSubmitBranch) bool { return b.name == name })
		if i < 0 {
			continue
		}
		if plan[i].leaseSet {
			moved = append(moved, name)
			continue
		}
		remote, held, err := gtHeldRemote(ctx, dir, s.prefix, plan[i])
		if err != nil {
			return err
		}
		if !held {
			moved = append(moved, name)
			continue
		}
		plan[i].lease, plan[i].leaseSet = remote, true
	}
	if len(moved) == 0 {
		if err := gtLeaseParked(ctx, dir, plan, s.trunkHead); err != nil {
			return err
		}
		err = gtRunPush(ctx, dir, s, plan)
		if err == nil {
			return gitRecordPush(ctx, dir, "origin", gtPushedHeads(plan))
		}
		if !gitPushStaleLease(err) {
			return gtPushFailure(s, plan, err)
		}
		moved = gtStaleRefs(err)
	}
	problem := "remote " + strings.Join(moved, ", ") + " changed since last submit, by a push this repository did not make — fetch it and fold in what it added, then submit again"
	return &gtAdvice{advice: gtStuck(s.prefix, problem, s.suffix), cause: err}
}

func gtRunPush(ctx context.Context, dir render.Dir, s gtSubmit, plan []gtSubmitBranch) error {
	argv := gtPushArgv(s, plan)
	_, err := runRemoteGit(ctx, dir, argv)
	if err != nil && gitPushRemoteFailed(err) {
		_, err = runRemoteGit(ctx, dir, argv)
	}
	return err
}

// gtRecordPushedPublication writes the publication receipt of each branch a
// push without a replay run published: its pushed head on the parent head it
// was submitted onto, which stack new --published-parent reads.
func gtRecordPushedPublication(ctx context.Context, dir render.Dir, plan []gtSubmitBranch) error {
	var tx strings.Builder
	tx.WriteString("start\n")
	for _, b := range plan {
		prior, err := stackReadPublication(ctx, dir, b.name)
		if err != nil {
			return err
		}
		expected := ""
		if prior != nil {
			expected = prior.OID
		}
		receipt := stackPublication{Branch: b.name, Source: b.head, SourceBase: b.baseSha, Head: b.head, Base: b.baseSha, Parent: b.base}
		if err := stackReceiptTx(ctx, dir, &tx, receipt, expected); err != nil {
			return err
		}
	}
	tx.WriteString("commit\n")
	if _, err := render.RunCLIStdin(ctx, dir, "git", []string{"update-ref", "--stdin"}, []byte(tx.String())); err != nil {
		return fmt.Errorf("stack publication: record pushed receipts: %w", err)
	}
	return nil
}

func gtPushedHeads(plan []gtSubmitBranch) map[string]string {
	pushed := make(map[string]string, len(plan))
	for _, b := range plan {
		pushed[b.name] = b.head
		if b.parkedOn != "" {
			pushed[b.parkedOn] = b.baseSha
		}
	}
	return pushed
}

func gtPushFailure(s gtSubmit, plan []gtSubmitBranch, err error) error {
	if err == nil {
		return nil
	}
	problem := "the atomic push of " + strings.Join(gtPlanNames(plan), ", ") + " moved nothing: " + gitPushVerdict(err)
	return &gtAdvice{advice: gtStuck(s.prefix, problem, s.suffix), cause: err}
}

var gtStaleRefPattern = regexp.MustCompile(`-> (\S+) \(stale info\)`)

func gtStaleRefs(err error) []string {
	matches := gtStaleRefPattern.FindAllStringSubmatch(err.Error(), -1)
	refs := make([]string, 0, len(matches))
	for _, m := range matches {
		refs = append(refs, m[1])
	}
	return refs
}

func gtHeldRemote(ctx context.Context, dir render.Dir, prefix string, b gtSubmitBranch) (string, bool, error) {
	pushed, err := gtPushedHere(ctx, dir, prefix, b.name)
	if err != nil {
		return "", false, err
	}
	heads, err := stackRemoteHeads(ctx, dir, prefix, "origin", []string{b.name}, b.head)
	if err != nil {
		return "", false, err
	}
	remote := heads[b.name]
	if remote == "" || remote == pushed {
		return remote, remote != "", nil
	}
	ancestor, err := gitIsAncestor(ctx, dir, prefix, remote, b.head)
	if err != nil || ancestor {
		return remote, ancestor, err
	}
	held, err := gitReflogHolds(ctx, dir, prefix, "refs/heads/"+b.name, remote)
	return remote, held, err
}

// gtPushedHere is the head this repository last pushed branch to, read off the
// remote-tracking ref's reflog, or empty when a fetch moved that ref last — a
// fetch can carry in a push from anywhere.
func gtPushedHere(ctx context.Context, dir render.Dir, prefix, branch string) (string, error) {
	ref := "refs/remotes/origin/" + branch
	exists, err := gitRefExists(ctx, dir, prefix, ref)
	if err != nil || !exists {
		return "", err
	}
	out, err := render.RunCLI(ctx, dir, "git", []string{"reflog", "show", "-n", "1", "--format=%H %gs", ref, "--"})
	if err != nil {
		return "", fmt.Errorf("%s: git reflog %s: %w", prefix, ref, err)
	}
	sha, subject, _ := strings.Cut(strings.TrimSpace(out), " ")
	if subject != "update by push" {
		return "", nil
	}
	return sha, nil
}

func gtPlanNames(plan []gtSubmitBranch) []string {
	names := make([]string, 0, len(plan))
	for _, b := range plan {
		names = append(names, b.name)
	}
	return names
}

// gtSubmitPRs renders the plan into the submit call's branches. An update
// omits title and body deliberately: they are optional there so a re-submit
// need not restate them, and sending them would overwrite a description a
// human edited. Its draft is update's answer for the branch, and an omitted
// one leaves a held draft one.
func gtSubmitPRs(plan []gtSubmitBranch, create *bool, update func(branch string) *bool) []gtapi.SubmitPR {
	prs := make([]gtapi.SubmitPR, 0, len(plan))
	for _, b := range plan {
		pr := gtapi.SubmitPR{
			Head:    b.name,
			HeadSha: b.head,
			Base:    b.base,
			BaseSha: b.baseSha,
		}
		if b.pr != 0 {
			pr.Action, pr.PRNumber, pr.Draft = gtapi.SubmitUpdate, b.pr, update(b.name)
		} else {
			pr.Action, pr.Title, pr.Body, pr.Draft = gtapi.SubmitCreate, b.title, b.body, create
		}
		prs = append(prs, pr)
	}
	return prs
}

// gtSubmitFailure maps a failed API submit to a recovery step, keeping the
// typed failure reachable as the advice's cause. A per-branch refusal names
// both the branches that landed and the ones that did not, so a partial submit
// is reported exactly.
func gtSubmitFailure(err error, s gtSubmit) error {
	if s.native {
		if errors.Is(err, gtapi.ErrUnauthorized) || errors.Is(err, gtapi.ErrNoToken) {
			return &gtAdvice{advice: gtStuck(s.prefix, "GitHub authentication required — run gh auth login", s.suffix), cause: err}
		}
		var partial *gtapi.SubmitError
		if errors.As(err, &partial) {
			return &gtAdvice{advice: gtStuck(s.prefix, gtSubmitSplit(partial, true), s.suffix), cause: err}
		}
		return fmt.Errorf("%s: native GitHub stack submission: %w", s.prefix, err)
	}
	var submitErr *gtapi.SubmitError
	switch {
	case errors.Is(err, gtapi.ErrUnauthorized) || errors.Is(err, gtapi.ErrNoToken):
		return &gtAdvice{advice: gtStuck(s.prefix, "graphite auth required — run gt auth", s.suffix), cause: err}
	case errors.As(err, &submitErr):
		return &gtAdvice{advice: gtStuck(s.prefix, gtSubmitSplit(submitErr, false), s.suffix), cause: err}
	default:
		return fmt.Errorf("%s: %w", s.prefix, err)
	}
}

// gtSubmitPartial folds the pull requests earlier entries opened into the
// failure that stopped the submit loop, so one refusal reports both sides the
// way the batched call's own *gtapi.SubmitError did. An auth failure keeps its
// identity, since it routes to the gt auth advice rather than to a per-branch
// report.
func gtSubmitPartial(err error, head string, landed []gtapi.SubmittedPR) error {
	var submitErr *gtapi.SubmitError
	switch {
	case errors.Is(err, gtapi.ErrUnauthorized) || errors.Is(err, gtapi.ErrNoToken):
		return err
	case errors.As(err, &submitErr):
		return &gtapi.SubmitError{Cause: submitErr.Cause, Submitted: append(landed, submitErr.Submitted...), Failed: submitErr.Failed}
	default:
		return &gtapi.SubmitError{Submitted: landed, Failed: []gtapi.BranchSubmitError{{Head: head, Message: err.Error()}}}
	}
}

func gtSubmitSplitFailed(e *gtapi.SubmitError) string {
	failed := make([]string, 0, len(e.Failed))
	for _, f := range e.Failed {
		failed = append(failed, f.Head+" ("+f.Message+")")
	}
	return strings.Join(failed, ", ")
}

func gtSubmitSplit(e *gtapi.SubmitError, native bool) string {
	failure := "graphite refused "
	if native {
		failure = "native stack submission failed for "
	}
	problem := failure + gtSubmitSplitFailed(e) + "; every branch is already pushed"
	if len(e.Submitted) == 0 {
		return problem
	}
	landed := make([]string, 0, len(e.Submitted))
	for _, s := range e.Submitted {
		landed = append(landed, fmt.Sprintf("%s → PR #%d", s.Head, s.PRNumber))
	}
	if native {
		return problem + "; published " + strings.Join(landed, ", ")
	}
	return problem + "; landed " + strings.Join(landed, ", ")
}

// gtStackNames orders a downstack trunk-first, the direction a stack reads in.
func gtStackNames(chain []string) []string {
	names := make([]string, len(chain))
	for i, b := range chain {
		names[len(chain)-1-i] = b
	}
	return names
}

// gtAnnounceStack names the branches a submit is about to force-push, which for
// a stack deeper than one branch is more than the one being shipped. Branches
// arrive bottom-up, the direction a stack reads in.
func gtAnnounceStack(errW io.Writer, prefix string, branches []string) error {
	if len(branches) < 2 {
		return nil
	}
	if _, err := fmt.Fprintf(errW, "%s: submitting %d branches: %s\n", prefix, len(branches), strings.Join(branches, ", ")); err != nil {
		return fmt.Errorf("%s: name the stack: %w", prefix, err)
	}
	return nil
}

// gtAnnounceContained names the branches a submit dropped because the remote
// trunk already holds them; dropping them silently would read as a submit that
// carried the whole stack.
func gtAnnounceContained(errW io.Writer, prefix string, tr vcs.Trunk, contained []string) error {
	if len(contained) == 0 {
		return nil
	}
	noun := "branches"
	if len(contained) == 1 {
		noun = "branch"
	}
	line := fmt.Sprintf("%s: skipping %d %s already in %s/%s: %s\n", prefix, len(contained), noun, tr.Remote(), tr.Name(), strings.Join(contained, ", "))
	if _, err := fmt.Fprint(errW, line); err != nil {
		return fmt.Errorf("%s: name the skipped branches: %w", prefix, err)
	}
	return nil
}

func gtPRSegment(branch string, chain []string, meta map[string]prMeta, entries map[string]stackEntry) (submitted string, bodyless []string, stack []stackEntry) {
	stackSeg := gtStackSegment(chain)
	submitted = "submitted " + branch + stackSeg
	stack = gtSubmitDownstack(chain, entries)
	for _, entry := range stack {
		if entry.PR == 0 {
			continue
		}
		if entry.Branch == branch {
			submitted = fmt.Sprintf("submitted %s → PR #%d %s%s", branch, entry.PR, entry.URL, stackSeg)
		}
		if !entry.HasBody && !meta[entry.Branch].writesBody() {
			bodyless = append(bodyless, fmt.Sprintf("bodyless PR #%d %s", entry.PR, entry.Branch))
		}
	}
	return submitted, bodyless, stack
}

func gtStackSegment(chain []string) string {
	if len(chain) < 2 {
		return ""
	}
	return fmt.Sprintf(" (stack of %d: %s)", len(chain), strings.Join(gtStackNames(chain), ", "))
}

// gtSubmitDownstack lays the submitted stack's pull requests out trunk-first
// from what Graphite answered — the open pull requests it knew of and the ones
// the submit opened — so reporting a submit spends no GitHub API call. A branch
// with neither has no pull request.
func gtSubmitDownstack(chain []string, entries map[string]stackEntry) []stackEntry {
	stack := make([]stackEntry, 0, len(chain))
	for _, branch := range gtStackNames(chain) {
		entry, ok := entries[branch]
		if !ok {
			entry = stackEntry{Branch: branch}
		}
		stack = append(stack, entry)
	}
	return stack
}
