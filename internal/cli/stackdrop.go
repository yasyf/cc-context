package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-context/internal/gtmeta"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
)

const dropPrefix = "stack drop"

type dropPR struct {
	Number      int
	URL         string
	State       string
	BaseRefName string
}

func dropPRFrom(p ghPull) dropPR {
	return dropPR{Number: p.Number, URL: p.HTMLURL, State: p.graphQLState(), BaseRefName: p.Base.Ref}
}

type dropOpts struct {
	repair bool
	dryRun bool
}

func newStackDropCmd() *cobra.Command {
	var o dropOpts
	cmd := &cobra.Command{
		Use:   "drop [branch]",
		Short: "Take a branch out of the middle of the stack without closing the pull request above it",
		Long: `Take a branch out of the middle of the stack without closing the pull request above it.

GitHub closes every pull request whose base branch is deleted, and nothing
warns: gt delete restacks the children locally and reports success, and the git
push --delete that follows is what closes them. The local stack looks perfect
either way, which is why the obvious three steps in the obvious order lose a
pull request every time.

So the order is fixed here and it is the only order: every open pull request
GitHub bases on this branch moves off it first, gt's children onto this
branch's parent and any other onto the parent gt records for its head, or this
branch's parent when gt tracks none; that move is read back before
anything is deleted, and only then does the branch go — gt's rows and the local
ref, the children replayed onto the parent, and the remote ref last. Each child
is read back a second time afterwards, and a child that came back closed or
still pointing at the deleted ref fails the call rather than earning a footnote.

The branch's own pull request is left alone: whether the work is abandoned is a
judgement about the work, not about the stack. GitHub closes it anyway when its
head ref goes, and the report names the state it came back in rather than
claiming one.

The children are restacked but not pushed, so their pull requests keep showing
the dropped commits until ccx vcs stack submit puts the new heads up. A branch
above the dropped one that another working copy has checked out is replayed
too, and that copy follows it; one with uncommitted work refuses the drop
before anything changes.

--repair is the way back from a stack this already happened to. GitHub refuses
both obvious remedies, each in the other's name: a closed pull request's base
cannot be changed, and a reopen needs a base that exists. The way through is to
push the deleted ref back — it only has to exist while GitHub validates the
reopen — reopen, move the base, and delete the ref again; the second delete
closes nothing, because no pull request points at it any more. It takes no
branch: it finds every pull request in this stack whose base ref is gone.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStackDrop(cmd, args, o)
		},
	}
	cmd.Flags().BoolVar(&o.repair, "repair", false, "reopen and retarget every pull request in this stack whose base ref is gone, instead of dropping a branch")
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "print what would be done and change nothing")
	return cmd
}

func runStackDrop(cmd *cobra.Command, args []string, o dropOpts) error {
	ctx := cmd.Context()
	switch {
	case o.repair && len(args) > 0:
		return fmt.Errorf("%s: --repair takes no branch — it finds every pull request in this stack whose base ref is gone", dropPrefix)
	case !o.repair && len(args) == 0:
		return fmt.Errorf("%s: name the branch to drop", dropPrefix)
	}
	l, err := resolveWriteLane(ctx, dropPrefix, workingDir(ctx), false)
	if err != nil {
		return err
	}
	ctx = withStackProvider(ctx, l.native)
	cmd.SetContext(ctx)
	if !l.gt {
		return fmt.Errorf("%s: this repository is not on the graphite lane, and a stack is Graphite's — delete the branch with git branch -d", dropPrefix)
	}
	if o.repair {
		return runStackRepair(cmd, l, o.dryRun)
	}
	return runStackDropBranch(cmd, l, args[0], o.dryRun)
}

type dropMove struct {
	pr   dropPR
	onto string
}

type dropPlan struct {
	branch   string
	parent   string
	nwo      string
	remote   string
	onRemote bool
	children []string
	chain    []string
	moves    map[string]dropMove
	own      dropPR
	stacks   []dropNativeStack
}

// dropNativeStack is a native GitHub stack holding a pull request the drop
// retargets or closes, with its open members bottom to top. GitHub refuses to
// change the base of a stack member, and its stacks API removes no single
// member, so the drop unstacks the whole stack before it retargets and links
// the members that stay open into a new one afterwards.
type dropNativeStack struct {
	number int
	prs    []int
}

func (s dropNativeStack) relinked(own int) []int {
	return slices.DeleteFunc(slices.Clone(s.prs), func(n int) bool { return n == own })
}

func (p dropPlan) heads() []string {
	return slices.Sorted(maps.Keys(p.moves))
}

func (p dropPlan) orphans() []string {
	var orphans []string
	for _, child := range p.children {
		if _, ok := p.moves[child]; !ok {
			orphans = append(orphans, child)
		}
	}
	return orphans
}

func runStackDropBranch(cmd *cobra.Command, l lane, branch string, dryRun bool) error {
	ctx := cmd.Context()
	if err := stackRequireGit(ctx, l.dir(), dropPrefix); err != nil {
		return err
	}
	commonDir, err := gtCommonDir(ctx, l.dir(), dropPrefix)
	if err != nil {
		return err
	}
	state, err := gtStateAt(ctx, commonDir, dropPrefix)
	if err != nil {
		return err
	}
	plan, err := dropPlanFor(ctx, l, state, branch)
	if err != nil {
		return err
	}
	if dryRun {
		cmd.Println(dropReport(plan, gtRestackResult{}, dropPR{}, true))
		return nil
	}
	if err := dropUnstack(ctx, plan.nwo, plan.stacks); err != nil {
		return err
	}
	if err := dropRetargetChildren(ctx, plan); err != nil {
		return err
	}
	// A retarget that did not take is recoverable here and a closed pull
	// request one step later.
	if err := dropVerifyChildren(ctx, plan, "before the delete"); err != nil {
		return err
	}
	if err := dropRelink(ctx, plan); err != nil {
		return err
	}
	result, err := dropLocal(ctx, l, commonDir, plan)
	if err != nil {
		return err
	}
	if err := dropRemoteDelete(ctx, l, plan); err != nil {
		return err
	}
	if err := dropVerifyChildren(ctx, plan, "after the delete"); err != nil {
		return err
	}
	own, err := dropOwnPR(ctx, plan)
	if err != nil {
		return err
	}
	cmd.Println(dropReport(plan, result, own, false))
	return nil
}

func dropPlanFor(ctx context.Context, l lane, state gtState, branch string) (dropPlan, error) {
	trunk, err := gtTrunkBranch(dropPrefix, state)
	if err != nil {
		return dropPlan{}, err
	}
	if branch == trunk {
		return dropPlan{}, fmt.Errorf("%s: %s is trunk, and a stack cannot be dropped out from under itself", dropPrefix, branch)
	}
	s, tracked := state[branch]
	if !tracked || len(s.Parents) == 0 {
		return dropPlan{}, fmt.Errorf("%s: %w — there is no stack position to drop it from; delete it with git branch -d", dropPrefix, &errGTUntracked{Branch: branch})
	}
	plan := dropPlan{branch: branch, parent: s.Parents[0].Ref}
	holders, err := vcs.BranchHolders(ctx, l.checkout)
	if err != nil {
		return dropPlan{}, fmt.Errorf("%s: %w", dropPrefix, err)
	}
	if holder := holders[branch]; holder != "" {
		return dropPlan{}, fmt.Errorf("%s: %s is checked out in %s, and git deletes no branch a working copy holds — switch that one to %s first, or take the lane down with ccx vcs worktree rm",
			dropPrefix, branch, holder, plan.parent)
	}
	if plan.chain, err = gtUpstack(dropPrefix, state, branch); err != nil {
		return dropPlan{}, err
	}
	replayed, err := dropReplaySet(ctx, l.dir(), state, branch, plan.chain)
	if err != nil {
		return dropPlan{}, err
	}
	for _, name := range replayed {
		holder := holders[name]
		if holder == "" {
			continue
		}
		dirty, err := gitUncommitted(ctx, holder)
		if err != nil {
			return dropPlan{}, fmt.Errorf("%s: %w", dropPrefix, err)
		}
		if dirty {
			return dropPlan{}, fmt.Errorf("%s: %s is checked out in %s with uncommitted work, and the drop replays it; nothing was changed — commit or move that work, then re-run", dropPrefix, name, holder)
		}
	}
	plan.children = dropChildren(state, branch)

	repo, err := vcs.LookupRepo(ctx, l.dir(), false)
	if err != nil {
		return dropPlan{}, fmt.Errorf("%s: retargeting a pull request needs GitHub metadata: %w", dropPrefix, err)
	}
	plan.nwo = repo.NameWithOwner
	plan.moves = make(map[string]dropMove, len(plan.children))
	for _, child := range plan.children {
		pr, found, err := dropPRForBranch(ctx, plan.nwo, child, "open")
		if err != nil {
			return dropPlan{}, err
		}
		if found {
			plan.moves[child] = dropMove{pr: pr, onto: plan.parent}
		}
	}
	based, err := dropPRsOnBase(ctx, plan.nwo, branch)
	if err != nil {
		return dropPlan{}, err
	}
	for head, pr := range based {
		if _, known := plan.moves[head]; !known {
			plan.moves[head] = dropMove{pr: pr, onto: dropOnto(state, head, branch, plan.parent)}
		}
	}
	if plan.own, _, err = dropPRForBranch(ctx, plan.nwo, branch, "open"); err != nil {
		return dropPlan{}, err
	}
	if plan.remote, err = vcs.GitRemoteFor(ctx, l.dir(), branch); err != nil {
		return dropPlan{}, fmt.Errorf("%s: %w", dropPrefix, err)
	}
	heads, err := dropRemoteHeads(ctx, l.dir(), plan.remote)
	if err != nil {
		return dropPlan{}, err
	}
	_, plan.onRemote = heads[branch]
	if l.native {
		if plan.stacks, err = dropPlanStacks(ctx, plan); err != nil {
			return dropPlan{}, err
		}
	}
	return plan, nil
}

func dropPlanStacks(ctx context.Context, plan dropPlan) ([]dropNativeStack, error) {
	var numbers []int
	if plan.own.Number != 0 {
		numbers = append(numbers, plan.own.Number)
	}
	for _, head := range plan.heads() {
		numbers = append(numbers, plan.moves[head].pr.Number)
	}
	return dropNativeStacks(ctx, plan.nwo, numbers, nil)
}

func dropNativeStacks(ctx context.Context, nwo string, numbers, reopening []int) ([]dropNativeStack, error) {
	var stacks []dropNativeStack
	for _, n := range numbers {
		if slices.ContainsFunc(stacks, func(s dropNativeStack) bool { return slices.Contains(s.prs, n) }) {
			continue
		}
		out, err := render.RunCLI(ctx, render.Ambient, "gh", []string{"api", "-X", "GET", "repos/" + nwo + "/stacks", "-f", "pull_request=" + strconv.Itoa(n)})
		if err != nil {
			return nil, fmt.Errorf("%s: read the native stack of PR #%d: %w", dropPrefix, n, err)
		}
		var found []struct {
			Number       int `json:"number"`
			PullRequests []struct {
				Number int    `json:"number"`
				State  string `json:"state"`
			} `json:"pull_requests"`
		}
		if err := json.Unmarshal([]byte(out), &found); err != nil {
			return nil, fmt.Errorf("%s: parse the native stack of PR #%d: %w", dropPrefix, n, err)
		}
		for _, f := range found {
			stack := dropNativeStack{number: f.Number}
			for _, pr := range f.PullRequests {
				if pr.State == "open" || slices.Contains(reopening, pr.Number) {
					stack.prs = append(stack.prs, pr.Number)
				}
			}
			stacks = append(stacks, stack)
		}
	}
	return stacks, nil
}

func dropUnstack(ctx context.Context, nwo string, stacks []dropNativeStack) error {
	for _, s := range stacks {
		if _, err := render.RunCLI(ctx, render.Ambient, "gh", []string{"api", "-X", "POST", fmt.Sprintf("repos/%s/stacks/%d/unstack", nwo, s.number), "--silent"}); err != nil {
			return fmt.Errorf("%s: unstack native stack #%d before retargeting its pull requests: %w", dropPrefix, s.number, err)
		}
	}
	return nil
}

func dropRelinkArgv(nwo string, prs []int) []string {
	argv := make([]string, 0, 5+2*len(prs))
	argv = append(argv, "api", "-X", "POST", "repos/"+nwo+"/stacks", "--silent")
	for _, n := range prs {
		argv = append(argv, "-F", "pull_requests[]="+strconv.Itoa(n))
	}
	return argv
}

func dropRelink(ctx context.Context, plan dropPlan) error {
	for _, s := range plan.stacks {
		prs := s.relinked(plan.own.Number)
		if len(prs) < 2 {
			continue
		}
		argv := dropRelinkArgv(plan.nwo, prs)
		if _, err := render.RunCLI(ctx, render.Ambient, "gh", argv); err != nil {
			return fmt.Errorf("%s: relink native stack #%d as %s: %w — nothing was deleted; link it with %s, then re-run", dropPrefix, s.number, dropPRChain(prs), err, ghCommand(argv))
		}
	}
	return nil
}

func dropPRChain(prs []int) string {
	names := make([]string, len(prs))
	for i, n := range prs {
		names[i] = "#" + strconv.Itoa(n)
	}
	return strings.Join(names, " > ")
}

// dropChildren names the branches gt records as sitting directly on branch —
// the pull requests a delete would close, and the only ones a retarget has to
// reach: everything above them keeps the parent it already has.
func dropChildren(state gtState, branch string) []string {
	var children []string
	for name, s := range state {
		if len(s.Parents) > 0 && s.Parents[0].Ref == branch {
			children = append(children, name)
		}
	}
	slices.Sort(children)
	return children
}

func dropOnto(state gtState, head, branch, parent string) string {
	if s, ok := state[head]; ok && len(s.Parents) > 0 && s.Parents[0].Ref != branch {
		return s.Parents[0].Ref
	}
	return parent
}

func dropRetargetChildren(ctx context.Context, plan dropPlan) error {
	for _, head := range plan.heads() {
		m := plan.moves[head]
		if m.pr.BaseRefName == m.onto {
			continue
		}
		if err := dropRetarget(ctx, plan.nwo, m.pr.Number, m.onto); err != nil {
			return err
		}
	}
	return nil
}

// dropVerifyChildren reads every child's pull request back and fails on either
// state this verb exists to prevent: no longer open, or still pointing at the
// branch being deleted. A silent success here is the failure being fixed.
func dropVerifyChildren(ctx context.Context, plan dropPlan, when string) error {
	var failures []error
	for _, head := range plan.heads() {
		m := plan.moves[head]
		got, err := dropPRAt(ctx, plan.nwo, m.pr.Number)
		if err != nil {
			return err
		}
		switch {
		case got.State != "OPEN":
			failures = append(failures, fmt.Errorf("%s's PR #%d reads %s %s — reopen and retarget it with ccx vcs stack drop --repair", head, got.Number, strings.ToLower(got.State), when))
		case got.BaseRefName != m.onto:
			failures = append(failures, fmt.Errorf("%s's PR #%d still targets %s rather than %s %s", head, got.Number, got.BaseRefName, m.onto, when))
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("%s: %w", dropPrefix, errors.Join(failures...))
}

// dropLocal takes the branch out of the local stack. The state the replay reads
// is the one Reparent just wrote: it leaves each moved row's parent revision
// where it was, so the range replayed is the child's own commits and nothing of
// the branch being dropped. The branch's row and ref go last, once nothing
// records it as a parent.
func dropLocal(ctx context.Context, l lane, commonDir string, plan dropPlan) (gtRestackResult, error) {
	moves := make(map[string]string, len(plan.children))
	for _, child := range plan.children {
		moves[child] = plan.parent
	}
	if err := gtmeta.Reparent(ctx, commonDir, moves); err != nil {
		return gtRestackResult{}, fmt.Errorf("%s: %w", dropPrefix, err)
	}
	state, err := gtStateAt(ctx, commonDir, dropPrefix)
	if err != nil {
		return gtRestackResult{}, err
	}
	carriers, err := dropCarriers(ctx, l.dir(), state, plan.branch)
	if err != nil {
		return gtRestackResult{}, err
	}
	chain := plan.chain
	if len(carriers) > 0 {
		if err := gtmeta.RecordRestacked(ctx, commonDir, carriers); err != nil {
			return gtRestackResult{}, fmt.Errorf("%s: %w", dropPrefix, err)
		}
		if state, err = gtStateAt(ctx, commonDir, dropPrefix); err != nil {
			return gtRestackResult{}, err
		}
		if chain, err = dropChainWith(state, plan.chain, carriers); err != nil {
			return gtRestackResult{}, err
		}
	}
	result, err := gtRestackChain(ctx, dropPrefix, l.checkout, l.dir(), commonDir, state, chain, true)
	if err != nil {
		return result, fmt.Errorf("%s: %w", dropPrefix, err)
	}
	if state, err = gtStateAt(ctx, commonDir, dropPrefix); err != nil {
		return result, err
	}
	if err := dropStrandCheck(ctx, l.dir(), state, plan.branch, plan.parent); err != nil {
		return result, err
	}
	if err := gtmeta.Forget(ctx, commonDir, []string{plan.branch}); err != nil {
		return result, fmt.Errorf("%s: %w", dropPrefix, err)
	}
	if _, err := render.RunCLI(ctx, l.dir(), "git", []string{"branch", "-D", plan.branch}); err != nil {
		return result, fmt.Errorf("%s: git branch -D %s: %w", dropPrefix, plan.branch, err)
	}
	return result, nil
}

func dropCarriers(ctx context.Context, dir render.Dir, state gtState, branch string) (map[string]string, error) {
	head, err := gtRestackHead(ctx, dropPrefix, dir, branch)
	if err != nil {
		return nil, err
	}
	empty, err := gitIsAncestor(ctx, dir, dropPrefix, head, gtRestackRef(state[branch].Parents[0].Ref))
	if err != nil || empty {
		return nil, err
	}
	carried, err := dropContaining(ctx, dir, state, branch, head)
	if err != nil {
		return nil, err
	}
	carriers := map[string]string{}
	for _, name := range carried {
		recorded, err := gitIsAncestor(ctx, dir, dropPrefix, head, state[name].Parents[0].SHA)
		if err != nil {
			return nil, err
		}
		if !recorded {
			carriers[name] = head
		}
	}
	return carriers, nil
}

// dropStrandCheck refuses to delete a branch whose commits are still in the
// stack. It is the local half of the read-back: a replay that conflicted
// partway leaves the rows moved and the refs not, and the retry then finds no
// children under the branch at all and would delete it over work that never
// moved.
//
// A branch level with its parent carries nothing, so nothing can strand, and
// trunk holding the commits strands none of them.
func dropStrandCheck(ctx context.Context, dir render.Dir, state gtState, branch, parent string) error {
	head := gtRestackRef(branch)
	own, err := gitIsAncestor(ctx, dir, dropPrefix, head, gtRestackRef(parent))
	if err != nil || own {
		return err
	}
	carried, err := dropContaining(ctx, dir, state, branch, head)
	if err != nil || len(carried) == 0 {
		return err
	}
	return fmt.Errorf("%s: %s's commits are still on %s after the replay, so deleting it would strand them; nothing was deleted",
		dropPrefix, branch, strings.Join(carried, ", "))
}

// dropReplaySet names every branch the replay can move: the branches above
// the dropped one, and each branch carrying its commits under a parent that
// does not, with the branches above that.
func dropReplaySet(ctx context.Context, dir render.Dir, state gtState, branch string, chain []string) ([]string, error) {
	carriers, err := dropCarriers(ctx, dir, state, branch)
	if err != nil {
		return nil, err
	}
	return dropChainWith(state, chain, carriers)
}

func dropChainWith(state gtState, chain []string, carriers map[string]string) ([]string, error) {
	replayed := slices.Clone(chain)
	for _, carrier := range slices.Sorted(maps.Keys(carriers)) {
		up, err := gtUpstack(dropPrefix, state, carrier)
		if err != nil {
			return nil, err
		}
		for _, name := range append([]string{carrier}, up...) {
			if !slices.Contains(replayed, name) {
				replayed = append(replayed, name)
			}
		}
	}
	return replayed, nil
}

// dropContaining names the tracked branches other than branch whose heads
// carry commit, in one walk: an ancestry check per tracked branch costs a
// process each, about twenty minutes across a large repository's 2,700 rows.
func dropContaining(ctx context.Context, dir render.Dir, state gtState, branch, commit string) ([]string, error) {
	var candidates []string
	for _, name := range slices.Sorted(maps.Keys(state)) {
		if name != branch && len(state[name].Parents) > 0 {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	var refs strings.Builder
	for _, name := range candidates {
		refs.WriteString("refs/heads/" + name + "\n")
	}
	out, err := render.RunCLIStdin(ctx, dir, "git", []string{"for-each-ref", "--contains", commit, "--format=%(refname:strip=2)", "--stdin"}, []byte(refs.String()))
	if err != nil {
		return nil, fmt.Errorf("%s: git for-each-ref --contains %s: %w", dropPrefix, commit, err)
	}
	return slices.DeleteFunc(strings.Fields(out), func(name string) bool { return !slices.Contains(candidates, name) }), nil
}

func dropRemoteDelete(ctx context.Context, l lane, plan dropPlan) error {
	if !plan.onRemote {
		return nil
	}
	return dropDeleteRef(ctx, l, plan.remote, plan.branch, "")
}

// dropOwnPR reads the dropped branch's own pull request back: deleting a head
// ref closes the pull request on it, and the drop makes no call of its own
// there, so the report names what GitHub came back with.
func dropOwnPR(ctx context.Context, plan dropPlan) (dropPR, error) {
	if plan.own.Number == 0 {
		return dropPR{}, nil
	}
	return dropPRAt(ctx, plan.nwo, plan.own.Number)
}

func dropReport(plan dropPlan, result gtRestackResult, own dropPR, dryRun bool) string {
	dropped, retargeted := "dropped", "retargeted"
	if dryRun {
		dropped, retargeted = "would drop", "would retarget"
	}
	segs := []string{dropped + " " + plan.branch}
	if len(plan.moves) > 0 {
		segs = append(segs, fmt.Sprintf("%s %d onto %s: %s", retargeted, len(plan.moves), plan.parent, strings.Join(dropPRNames(plan), ", ")))
	}
	if orphans := plan.orphans(); len(orphans) > 0 {
		segs = append(segs, "no open PR: "+strings.Join(orphans, ", "))
	}
	unstacked, relinked := "unstacked", "relinked"
	if dryRun {
		unstacked, relinked = "would unstack", "relink"
	}
	for _, st := range plan.stacks {
		seg := fmt.Sprintf("%s native stack #%d", unstacked, st.number)
		if prs := st.relinked(plan.own.Number); len(prs) > 1 {
			seg += " and " + relinked + " " + dropPRChain(prs)
		}
		segs = append(segs, seg)
	}
	if !dryRun {
		segs = append(segs, gtRestackSegment(result))
	}
	if !plan.onRemote {
		segs = append(segs, "not on "+plan.remote)
	}
	if own.Number != 0 {
		segs = append(segs, fmt.Sprintf("its own PR #%d reads %s", own.Number, strings.ToLower(own.State)))
	}
	if len(result.held) > 0 {
		segs = append(segs, fmt.Sprintf("%d branches gt is holding, left where they are", len(result.held)))
	}
	if len(plan.moves) > 0 {
		segs = append(segs, "push the restacked branches with ccx vcs stack submit")
	}
	return strings.Join(segs, shipSep)
}

func dropPRNames(plan dropPlan) []string {
	names := make([]string, 0, len(plan.moves))
	for _, head := range plan.heads() {
		m := plan.moves[head]
		name := fmt.Sprintf("%s → #%d", head, m.pr.Number)
		if m.onto != plan.parent {
			name += " onto " + m.onto
		}
		names = append(names, name)
	}
	return names
}

type repairJob struct {
	branch string
	pr     dropPR
	base   string
}

// runStackRepair recovers a stack a drop already went wrong on. It takes no
// branch because the branch is gone: what is left on disk is a pull request
// whose baseRefName names no ref the remote carries, and that is what this
// walks the stack for.
func runStackRepair(cmd *cobra.Command, l lane, dryRun bool) error {
	ctx := cmd.Context()
	stack, state, err := gtStackAll(ctx, l.dir(), dropPrefix)
	if err != nil {
		return err
	}
	repo, err := vcs.LookupRepo(ctx, l.dir(), false)
	if err != nil {
		return fmt.Errorf("%s: repairing a pull request needs GitHub metadata: %w", dropPrefix, err)
	}
	nwo := repo.NameWithOwner
	here, err := gitCurrentBranch(ctx, l.dir(), dropPrefix)
	if err != nil {
		return err
	}
	remote, err := vcs.GitRemoteFor(ctx, l.dir(), here)
	if err != nil {
		return fmt.Errorf("%s: %w", dropPrefix, err)
	}
	heads, err := dropRemoteHeads(ctx, l.dir(), remote)
	if err != nil {
		return err
	}
	jobs, err := dropRepairJobs(ctx, nwo, state, heads, stack)
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		return fmt.Errorf("%s: every pull request in this stack points at a ref the remote carries — nothing to repair", dropPrefix)
	}
	if dryRun {
		cmd.Println(dropRepairReport(jobs, true))
		return nil
	}
	reopening := make([]int, len(jobs))
	for i, job := range jobs {
		reopening[i] = job.pr.Number
	}
	stacks := &dropRepairStacks{native: l.native, nwo: nwo, reopening: reopening}
	if err := dropRepairApply(ctx, l, nwo, remote, jobs, stacks); err != nil {
		return err
	}
	if err := stacks.relink(ctx); err != nil {
		return err
	}
	cmd.Println(dropRepairReport(jobs, false))
	return nil
}

// dropRepairJobs names every pull request in the stack pointing at a base ref
// the remote no longer carries, and the branch gt records as its parent, which
// is where the deletion should have pointed it. A merged pull request is never
// touched.
func dropRepairJobs(ctx context.Context, nwo string, state gtState, heads map[string]string, stack []string) ([]repairJob, error) {
	var jobs []repairJob
	for _, branch := range stack {
		pr, found, err := dropPRForBranch(ctx, nwo, branch, "all")
		if err != nil {
			return nil, err
		}
		if !found || pr.State == "MERGED" {
			continue
		}
		if _, live := heads[pr.BaseRefName]; live {
			continue
		}
		s, tracked := state[branch]
		if !tracked || len(s.Parents) == 0 {
			return nil, fmt.Errorf("%s: %s's PR #%d targets %s, which the remote does not carry, and gt records no parent to point it at instead — run gt track --parent <branch> %s",
				dropPrefix, branch, pr.Number, pr.BaseRefName, branch)
		}
		parent := s.Parents[0].Ref
		if _, live := heads[parent]; !live {
			return nil, fmt.Errorf("%s: %s's PR #%d must move onto %s, which the remote does not carry either — submit that branch first with ccx vcs stack submit",
				dropPrefix, branch, pr.Number, parent)
		}
		jobs = append(jobs, repairJob{branch: branch, pr: pr, base: parent})
	}
	return jobs, nil
}

// stackReopenBaseGone reopens every pull request of run GitHub closed when its
// base was deleted, onto the branch's new parent, before the push: GitHub
// refuses to reopen one whose head was force-pushed after it closed. It
// returns the reopened pull requests by branch.
func stackReopenBaseGone(ctx context.Context, l lane, nwo, remote string, run *stackRebaseRun) (map[string]dropPR, error) {
	reopened := map[string]dropPR{}
	var jobs []repairJob
	var numbers []int
	for _, b := range run.Branches {
		if b.reopens() {
			numbers = append(numbers, b.PR.Number)
		}
	}
	stacks := &dropRepairStacks{native: l.native, nwo: nwo, reopening: numbers}
	for _, b := range run.Branches {
		if !b.reopens() {
			continue
		}
		got, err := dropPRAt(ctx, nwo, b.PR.Number)
		if err != nil {
			return nil, err
		}
		switch got.BaseRefName {
		case b.Parent:
			if got.State != "OPEN" {
				if err := dropReopen(ctx, nwo, got.Number); err != nil {
					return nil, err
				}
			}
		case b.PR.Base:
			if !b.PR.BaseBack {
				jobs = append(jobs, repairJob{branch: b.Name, pr: got, base: b.Parent})
				break
			}
			if err := dropReopen(ctx, nwo, got.Number); err != nil {
				return nil, err
			}
			job := []repairJob{{branch: b.Name, pr: got, base: b.Parent}}
			if err := dropRepairRetarget(ctx, nwo, job, stacks); err != nil {
				return nil, errors.Join(err, stacks.stranded())
			}
			if err := dropVerifyRepair(ctx, nwo, job); err != nil {
				return nil, errors.Join(err, stacks.stranded())
			}
		default:
			return nil, fmt.Errorf("stack rebase: %s's PR #%d now targets %s, neither the deleted %s nor %s — retarget it by hand, then re-run", b.Name, got.Number, got.BaseRefName, b.PR.Base, b.Parent)
		}
		reopened[b.Name] = got
	}
	if len(jobs) > 0 {
		if err := dropRepairApply(ctx, l, nwo, remote, jobs, stacks); err != nil {
			return nil, err
		}
	}
	if err := stacks.relink(ctx); err != nil {
		return nil, err
	}
	return reopened, nil
}

// dropRepairApply walks the one order GitHub allows: the dead ref goes back
// first, because that is all a reopen is validated against; the reopen next,
// because a closed pull request's base cannot be changed; the base moves while
// the pull request is open; and the ref goes again last, closing nothing,
// because by then no pull request points at it.
func dropRepairApply(ctx context.Context, l lane, nwo, remote string, jobs []repairJob, stacks *dropRepairStacks) error {
	for _, dead := range dropDeadRefs(jobs) {
		group := dropGroup(jobs, dead.ref)
		sha, err := dropPushRef(ctx, l, remote, dead.ref, dead.base)
		if err != nil {
			return errors.Join(err, stacks.stranded())
		}
		if err := dropRepairGroup(ctx, l, nwo, remote, dead, sha, group, stacks); err != nil {
			return errors.Join(err, dropRepairStranded(nwo, remote, dead, group), stacks.stranded())
		}
	}
	return dropVerifyRepair(ctx, nwo, jobs)
}

// dropRepairGroup moves every pull request sharing one resurrected ref, so one
// resurrection serves them all, and reads them back before deleting it again:
// a retarget that did not take turns that delete into a second close.
func dropRepairGroup(ctx context.Context, l lane, nwo, remote string, dead deadRef, sha string, group []repairJob, stacks *dropRepairStacks) error {
	for _, job := range group {
		if job.pr.State != "OPEN" {
			if err := dropReopen(ctx, nwo, job.pr.Number); err != nil {
				return err
			}
		}
	}
	if err := dropRepairRetarget(ctx, nwo, group, stacks); err != nil {
		return err
	}
	if err := dropVerifyRepair(ctx, nwo, group); err != nil {
		return err
	}
	return dropDeleteRef(ctx, l, remote, dead.ref, sha)
}

func dropRepairRetarget(ctx context.Context, nwo string, jobs []repairJob, stacks *dropRepairStacks) error {
	if err := stacks.unstack(ctx, jobs); err != nil {
		return err
	}
	for _, job := range jobs {
		if err := dropRetarget(ctx, nwo, job.pr.Number, job.base); err != nil {
			return err
		}
	}
	return nil
}

// dropRepairStacks carries the native stacks a repair takes apart across its
// deleted refs. GitHub refuses a base change on a stack member, and a stack
// outlives the merge of its lower pull requests, so a stack comes apart before
// its first member moves. It counts the members a later ref has yet to reopen,
// and is linked again only once every member has moved.
type dropRepairStacks struct {
	native    bool
	nwo       string
	reopening []int
	apart     []dropNativeStack
}

func (s *dropRepairStacks) unstack(ctx context.Context, jobs []repairJob) error {
	if !s.native {
		return nil
	}
	var numbers []int
	for _, job := range jobs {
		if !slices.ContainsFunc(s.apart, func(st dropNativeStack) bool { return slices.Contains(st.prs, job.pr.Number) }) {
			numbers = append(numbers, job.pr.Number)
		}
	}
	found, err := dropNativeStacks(ctx, s.nwo, numbers, s.reopening)
	if err != nil {
		return err
	}
	if err := dropUnstack(ctx, s.nwo, found); err != nil {
		return err
	}
	s.apart = append(s.apart, found...)
	return nil
}

func (s *dropRepairStacks) relink(ctx context.Context) error {
	for _, st := range s.apart {
		if len(st.prs) < 2 {
			continue
		}
		argv := dropRelinkArgv(s.nwo, st.prs)
		if _, err := render.RunCLI(ctx, render.Ambient, "gh", argv); err != nil {
			return fmt.Errorf("%s: relink native stack #%d as %s: %w — every pull request is on its new base; link them with %s", dropPrefix, st.number, dropPRChain(st.prs), err, ghCommand(argv))
		}
	}
	return nil
}

// stranded names the links a failed repair still owes: nothing rediscovers a
// stack it took apart, so a rerun cannot put it back.
func (s *dropRepairStacks) stranded() error {
	var steps []string
	for _, st := range s.apart {
		if len(st.prs) >= 2 {
			steps = append(steps, ghCommand(dropRelinkArgv(s.nwo, st.prs)))
		}
	}
	if len(steps) == 0 {
		return nil
	}
	return fmt.Errorf("%s: the repair took native stacks apart; once every pull request has moved, link them again with: %s", dropPrefix, strings.Join(steps, " && "))
}

// dropRepairStranded names the state a failed repair leaves and the commands
// that finish it: the resurrected ref is still on the remote, and deleting it
// before every pull request has moved off it closes them again.
func dropRepairStranded(nwo, remote string, dead deadRef, group []repairJob) error {
	steps := make([]string, 0, len(group)+1)
	for _, job := range group {
		steps = append(steps, ghCommand(dropRetargetArgv(nwo, job.pr.Number, job.base)))
	}
	steps = append(steps, "git push "+remote+" --delete "+dead.ref)
	return fmt.Errorf("%s: %s is back on %s and every pull request above must move off it before it goes again — finish with: %s",
		dropPrefix, dead.ref, remote, strings.Join(steps, " && "))
}

// deadRef is one base ref to put back, and the branch whose local head it goes
// back at. Any resolvable commit would do, and a local one always resolves: the
// sha the remote reports for a branch need not be an object this checkout has.
type deadRef struct {
	ref  string
	base string
}

func dropDeadRefs(jobs []repairJob) []deadRef {
	var refs []deadRef
	for _, job := range jobs {
		if !slices.ContainsFunc(refs, func(r deadRef) bool { return r.ref == job.pr.BaseRefName }) {
			refs = append(refs, deadRef{ref: job.pr.BaseRefName, base: job.base})
		}
	}
	return refs
}

func dropGroup(jobs []repairJob, ref string) []repairJob {
	var group []repairJob
	for _, job := range jobs {
		if job.pr.BaseRefName == ref {
			group = append(group, job)
		}
	}
	return group
}

func dropVerifyRepair(ctx context.Context, nwo string, jobs []repairJob) error {
	var failures []error
	for _, job := range jobs {
		got, err := dropPRAt(ctx, nwo, job.pr.Number)
		if err != nil {
			return err
		}
		switch {
		case got.State != "OPEN":
			failures = append(failures, fmt.Errorf("%s's PR #%d is still %s", job.branch, got.Number, strings.ToLower(got.State)))
		case got.BaseRefName != job.base:
			failures = append(failures, fmt.Errorf("%s's PR #%d targets %s rather than %s", job.branch, got.Number, got.BaseRefName, job.base))
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("%s: %w", dropPrefix, errors.Join(failures...))
}

func dropRepairReport(jobs []repairJob, dryRun bool) string {
	verb := "repaired"
	if dryRun {
		verb = "would repair"
	}
	names := make([]string, 0, len(jobs))
	for _, job := range jobs {
		names = append(names, fmt.Sprintf("#%d %s → %s", job.pr.Number, job.pr.BaseRefName, job.base))
	}
	return strings.Join([]string{fmt.Sprintf("%s %d pull requests", verb, len(jobs)), strings.Join(names, ", ")}, shipSep)
}

// dropPushRef puts a deleted branch back at base's local head and returns the
// commit it landed on, which is the lease the delete that follows is held
// under.
func dropPushRef(ctx context.Context, l lane, remote, ref, base string) (string, error) {
	argv := pushArgv(remote, "--force-with-lease="+gtRestackRef(ref)+":", gtRestackRef(base)+":"+gtRestackRef(ref))
	if _, err := runRemoteGit(ctx, l.dir(), argv); err != nil {
		return "", fmt.Errorf("%s: git push %s %s:%s: %w", dropPrefix, remote, gtRestackRef(base), gtRestackRef(ref), err)
	}
	return gtRestackHead(ctx, dropPrefix, l.dir(), base)
}

// dropDeleteRef deletes ref on the remote. A lease is passed when the ref is
// one this run resurrected, so a branch somebody else recreated in the window
// refuses instead of being deleted out from under them.
func dropDeleteRef(ctx context.Context, l lane, remote, ref, lease string) error {
	argv := pushArgv(remote)
	if lease != "" {
		argv = append(argv, "--force-with-lease="+gtRestackRef(ref)+":"+lease)
	}
	argv = append(argv, "--delete", ref)
	if _, err := render.RunCLI(ctx, l.dir(), "git", argv); err != nil {
		return fmt.Errorf("%s: git push %s --delete %s: %w", dropPrefix, remote, ref, err)
	}
	return nil
}

// dropRemoteHeads reads every branch the remote carries in one call: which refs
// exist there decides both whether a delete has anything to do and which pull
// requests a repair reaches, and asking per ref costs a round trip each.
func dropRemoteHeads(ctx context.Context, dir render.Dir, remote string) (map[string]string, error) {
	out, err := runRemoteGit(ctx, dir, []string{"ls-remote", "--heads", remote})
	if err != nil {
		return nil, fmt.Errorf("%s: git ls-remote --heads %s: %w", dropPrefix, remote, err)
	}
	heads := make(map[string]string)
	if strings.TrimSpace(out) == "" {
		return heads, nil
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		name, headed := strings.CutPrefix(ref, "refs/heads/")
		if !ok || !headed {
			return nil, fmt.Errorf("%s: git ls-remote --heads %s printed %q, which is no branch record", dropPrefix, remote, line)
		}
		heads[name] = sha
	}
	return heads, nil
}

// dropPRForBranch resolves branch's newest pull request, and finds none in an
// empty list. state scopes it: a drop retargets the open ones, a repair has to
// see the closed one a deletion left.
func dropPRForBranch(ctx context.Context, nwo, branch, state string) (dropPR, bool, error) {
	out, err := render.RunCLI(ctx, render.Ambient, "gh", ghPullsByHeadArgv(nwo, branch, state))
	if err != nil {
		return dropPR{}, false, fmt.Errorf("%s: list pull requests of %s: %w", dropPrefix, branch, err)
	}
	var prs []ghPull
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return dropPR{}, false, fmt.Errorf("%s: parse pull requests of %s: %w", dropPrefix, branch, err)
	}
	if len(prs) == 0 {
		return dropPR{}, false, nil
	}
	return dropPRFrom(prs[0]), true, nil
}

func dropPRsOnBase(ctx context.Context, nwo, branch string) (map[string]dropPR, error) {
	out, err := render.RunCLI(ctx, render.Ambient, "gh", ghPullsByBaseArgv(nwo, branch))
	if err != nil {
		return nil, fmt.Errorf("%s: list pull requests based on %s: %w", dropPrefix, branch, err)
	}
	var prs []ghPull
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return nil, fmt.Errorf("%s: parse pull requests based on %s: %w", dropPrefix, branch, err)
	}
	based := make(map[string]dropPR, len(prs))
	for _, p := range prs {
		based[p.Head.Ref] = dropPRFrom(p)
	}
	return based, nil
}

// dropPRAt reads one pull request by number, the address every verification
// uses: a branch-keyed lookup cannot answer for a pull request whose head
// branch was just deleted, and that is the read that has to work.
func dropPRAt(ctx context.Context, nwo string, number int) (dropPR, error) {
	out, err := render.RunCLI(ctx, render.Ambient, "gh", []string{"api", ghPullPath(nwo, number)})
	if err != nil {
		return dropPR{}, fmt.Errorf("%s: read PR #%d: %w", dropPrefix, number, err)
	}
	var pr ghPull
	if err := json.Unmarshal([]byte(out), &pr); err != nil {
		return dropPR{}, fmt.Errorf("%s: parse PR #%d: %w", dropPrefix, number, err)
	}
	return dropPRFrom(pr), nil
}

func dropRetargetArgv(nwo string, number int, base string) []string {
	return ghPatchPullArgv(nwo, number, "-f", "base="+base)
}

func dropRetarget(ctx context.Context, nwo string, number int, base string) error {
	if _, err := render.RunCLI(ctx, render.Ambient, "gh", dropRetargetArgv(nwo, number, base)); err != nil {
		return fmt.Errorf("%s: retarget PR #%d onto %s: %w", dropPrefix, number, base, err)
	}
	return nil
}

func dropReopen(ctx context.Context, nwo string, number int) error {
	if _, err := render.RunCLI(ctx, render.Ambient, "gh", ghPatchPullArgv(nwo, number, "-f", "state=open")); err != nil {
		return fmt.Errorf("%s: reopen PR #%d: %w", dropPrefix, number, err)
	}
	return nil
}
