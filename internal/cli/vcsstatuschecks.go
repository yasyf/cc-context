package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/yasyf/cc-context/internal/prstate"
	"github.com/yasyf/cc-context/internal/render"
)

const statusNamedChecks = 8

const statusRuleRequiredChecks = "REQUIRED_STATUS_CHECKS"

func statusCheckBlockers(pr *statusPR) []string {
	var out []string
	reported := make(map[string]bool, len(pr.Checks))
	for _, c := range pr.Checks {
		reported[c.Name] = true
		switch prstate.ClassifyCheck(c.State) {
		case prstate.CheckFailed:
			if c.Required {
				out = append(out, "required check "+c.Name+" is "+strings.ToLower(c.State))
			}
		case prstate.CheckNeutral:
			if c.Required {
				out = append(out, "check "+c.Name+" is neutral — a neutral run holds the merge, it does not clear it")
			}
		case prstate.CheckSkipped:
			if c.Required {
				out = append(out, "required check "+c.Name+" was skipped — it reported without running")
			}
		}
	}
	for _, name := range pr.Required {
		if !reported[name] {
			out = append(out, "required check "+name+" has not reported on "+shortSHA(pr.Head))
		}
	}
	if len(pr.Checks) > 0 && prstate.GradedChecks(pr.Checks) == 0 {
		out = append(out, "nothing on this head reached a verdict — every check here skipped, held, or is still running")
	}
	return append(out, statusRollupBlocker(pr)...)
}

func statusRollupBlocker(pr *statusPR) []string {
	switch pr.ChecksState {
	case "", "SUCCESS", "PENDING", "EXPECTED":
		return nil
	}
	for _, c := range pr.Checks {
		switch prstate.ClassifyCheck(c.State) {
		case prstate.CheckFailed, prstate.CheckNeutral, prstate.CheckRunning:
			return nil
		}
	}
	return []string{"the check rollup on the head is " + strings.ToLower(pr.ChecksState) +
		" with nothing under it failing — a cancelled build owns the commit status that way"}
}

func statusChecksValue(pr statusPR) string {
	counts := map[prstate.CheckClass]int{}
	for _, c := range pr.Checks {
		counts[prstate.ClassifyCheck(c.State)]++
	}
	segs := []string{
		fmt.Sprintf("%d passed", counts[prstate.CheckPassed]),
		fmt.Sprintf("%d failed", counts[prstate.CheckFailed]),
		fmt.Sprintf("%d neutral", counts[prstate.CheckNeutral]),
		fmt.Sprintf("%d skipped", counts[prstate.CheckSkipped]),
		fmt.Sprintf("%d running", counts[prstate.CheckRunning]),
	}
	if pr.ChecksState != "" {
		segs = append(segs, "rollup "+strings.ToLower(pr.ChecksState))
	}
	return strings.Join(segs, shipSep)
}

func statusNotableValue(checks []prstate.Check) string {
	var segs []string
	for _, class := range []prstate.CheckClass{prstate.CheckFailed, prstate.CheckNeutral, prstate.CheckRunning, prstate.CheckSkipped} {
		for _, c := range checks {
			if prstate.ClassifyCheck(c.State) != class || (class == prstate.CheckSkipped && !c.Required) {
				continue
			}
			seg := c.Name + " " + strings.ToLower(c.State)
			if c.Required {
				seg += " (required)"
			}
			segs = append(segs, seg)
		}
	}
	if len(segs) == 0 {
		return ""
	}
	rest := ""
	if len(segs) > statusNamedChecks {
		rest = fmt.Sprintf("%s+%d more", shipSep, len(segs)-statusNamedChecks)
		segs = segs[:statusNamedChecks]
	}
	return strings.Join(segs, shipSep) + rest
}

func statusUnverifiedValue(checks []prstate.Check) string {
	var names []string
	for _, c := range checks {
		if c.External && prstate.ClassifyCheck(c.State) == prstate.CheckPassed {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, ", ") + shipSep +
		"a build system rollup — a shard that soft-failed inside " + render.Plural(len(names), "it", "one") +
		" still reports success here; open it to read the shards"
}

// statusRulesetChecks reads the status checks the ruleset covering the base
// branch makes required. A repository ruleset is where that requirement lives
// now, and branchProtectionRules answers with an empty required list for a base
// a ruleset governs — which reads exactly like a base requiring nothing.
func statusRulesetChecks(ref *statusBaseRef) []string {
	if ref == nil {
		return nil
	}
	var out []string
	for _, rule := range ref.Rules.Nodes {
		if rule.Type != statusRuleRequiredChecks || rule.Parameters == nil {
			continue
		}
		for _, check := range rule.Parameters.RequiredStatusChecks {
			out = append(out, check.Context)
		}
	}
	return out
}

// statusPeerSamples is how many recently merged pull requests to the same base
// are read to learn what a head there normally receives.
const statusPeerSamples = 5

// statusExpectedChecks names the checks a base branch normally grades a pull
// request with: the ones a majority of its recently merged pull requests
// carried. A check some pull requests legitimately skip is not expected of all
// of them, and the majority is what separates the two.
func statusExpectedChecks(peers [][]string) []string {
	if len(peers) == 0 {
		return nil
	}
	count := map[string]int{}
	var order []string
	for _, peer := range peers {
		seen := map[string]bool{}
		for _, name := range peer {
			if seen[name] {
				continue
			}
			seen[name] = true
			if count[name] == 0 {
				order = append(order, name)
			}
			count[name]++
		}
	}
	var out []string
	for _, name := range order {
		if count[name]*2 > len(peers) {
			out = append(out, name)
		}
	}
	return out
}

func statusAbsentChecks(expected []string, checks []prstate.Check) []string {
	present := make(map[string]bool, len(checks))
	for _, c := range checks {
		present[c.Name] = true
	}
	var out []string
	for _, name := range expected {
		if !present[name] {
			out = append(out, name)
		}
	}
	return out
}

func statusAbsentValue(absent []string, base string) string {
	if len(absent) == 0 {
		return ""
	}
	named, rest := absent, ""
	if len(named) > statusNamedChecks {
		named, rest = named[:statusNamedChecks], fmt.Sprintf(", +%d more", len(absent)-statusNamedChecks)
	}
	return strings.Join(named, ", ") + rest + shipSep + "normally graded on " + base + ", absent here"
}

// statusBases lists the distinct base branches the open pull requests sit on,
// so one query learns what each of them normally grades. Only the open ones:
// what a closed pull request never received is history, and asking costs a
// round trip on every report of a landed stack.
func statusBases(nodes []*statusPRNode) []string {
	var bases []string
	for _, node := range nodes {
		if node == nil || node.State != "OPEN" || node.BaseRefName == "" || slices.Contains(bases, node.BaseRefName) {
			continue
		}
		bases = append(bases, node.BaseRefName)
	}
	return bases
}

// statusHeadAlias names one branch head commit field in the batched query.
func statusHeadAlias(i int) string { return fmt.Sprintf("h%d", i) }

// statusHeads resolves each branch to the commit it points at, so a branch no
// pull request names by head ref can still be looked up by what it carries. A
// branch the VCS cannot resolve answers with the empty oid, which the query
// then asks nothing about.
func statusHeads(ctx context.Context, l lane, branches []string) []string {
	heads := make([]string, len(branches))
	for i, branch := range branches {
		out, err := render.RunCLI(ctx, l.dir(), "git", []string{"rev-parse", "--verify", "--quiet", branch + "^{commit}"})
		if err != nil {
			continue
		}
		heads[i] = strings.TrimSpace(out)
	}
	return heads
}
