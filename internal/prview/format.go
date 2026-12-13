package prview

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yasyf/cc-context/internal/prstate"
	"github.com/yasyf/cc-context/internal/render"
)

const sep = " · "

type commentItem struct {
	at      time.Time
	id      int64
	author  string
	kind    string
	idLabel string
	body    string
}

type prSection struct {
	text    string
	summary string
}

func formatPRs(repo string, prs []prNode, totalOpen int, openList, wantBody, wantComments bool, budgetTokens int, now time.Time) string {
	headers := make([]string, len(prs))
	sections := make([][]prSection, len(prs))
	wants := make([]int, len(prs))
	anyJobID := false
	fixedBytes := 0

	for i, pr := range prs {
		var hasJob bool
		headers[i], hasJob = renderHeader(repo, pr, now)
		anyJobID = anyJobID || hasJob
		fixedBytes += len(headers[i])
		if i > 0 {
			fixedBytes++
		}
		secs := buildSections(pr, wantBody, wantComments, now)
		sections[i] = secs
		for _, sec := range secs {
			wants[i] += len(sec.text)
		}
	}

	var footers strings.Builder
	if anyJobID {
		_, _ = fmt.Fprintf(&footers, "read a failing job's log with: ccx vcs job-log <job-id> -R %s\n", repo)
	}
	if openList && totalOpen > len(prs) {
		_, _ = fmt.Fprintf(&footers, "… +%d more open %s not shown — read any by number with: ccx vcs pr view %s#<number>\n",
			totalOpen-len(prs), render.Plural(totalOpen-len(prs), "pull request", "pull requests"), repo)
	}
	if footers.Len() > 0 {
		fixedBytes += 1 + footers.Len()
	}

	prAllocs := allocateFair(wants, max(render.BudgetBytes(budgetTokens)-fixedBytes, 0))
	anyCut := false

	var out strings.Builder
	for i := range prs {
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(headers[i])
		secs := sections[i]
		if len(secs) == 0 {
			continue
		}
		secWants := make([]int, len(secs))
		for j, sec := range secs {
			secWants[j] = len(sec.text)
		}
		secAllocs := allocateFair(secWants, prAllocs[i])
		for j, sec := range secs {
			if sec.summary == "" || secAllocs[j] >= len(sec.text) {
				out.WriteString(sec.text)
				continue
			}
			anyCut = true
			out.WriteString(trimSection(sec, secAllocs[j]))
		}
	}
	if anyCut {
		ref := repo + "#<number>"
		if len(prs) == 1 {
			ref = fmt.Sprintf("%s#%d", repo, prs[0].Number)
		}
		_, _ = fmt.Fprintf(&footers, "narrow the read with: ccx vcs pr view %s [--body] [--comments] --budget <N>\n", ref)
	}
	if footers.Len() > 0 {
		out.WriteByte('\n')
		out.WriteString(footers.String())
	}
	return out.String()
}

func renderHeader(repo string, pr prNode, now time.Time) (string, bool) {
	var rollup *prstate.Rollup
	if len(pr.Commits.Nodes) > 0 {
		rollup = pr.Commits.Nodes[0].Commit.StatusCheckRollup.Latest()
	}
	ciText, hasJob := prstate.CIOf(rollup).Format(true)

	segs := make([]string, 0, 8)
	segs = append(segs, stateWord(pr))
	if pr.State == "OPEN" {
		segs = append(segs, mergeabilityWord(pr.Mergeable, pr.MergeStateStatus))
	}
	segs = append(segs,
		ciText,
		reviewDecisionWord(pr.ReviewDecision),
		fmt.Sprintf("+%d -%d in %d %s", pr.Additions, pr.Deletions, pr.ChangedFiles, render.Plural(pr.ChangedFiles, "file", "files")),
		fmt.Sprintf("head %s on %s → %s", pr.HeadRefOid[:min(len(pr.HeadRefOid), 9)], sanitizeInline(pr.HeadRefName), sanitizeInline(pr.BaseRefName)),
		fmt.Sprintf("opened %s ago", formatAge(now.Sub(pr.CreatedAt))),
		fmt.Sprintf("updated %s ago", formatAge(now.Sub(pr.UpdatedAt))),
	)
	return fmt.Sprintf("%s#%d  %s\n  %s\n", repo, pr.Number, sanitizeInline(pr.Title), strings.Join(segs, sep)), hasJob
}

func buildSections(pr prNode, wantBody, wantComments bool, now time.Time) []prSection {
	secs := make([]prSection, 0, 3)
	if len(pr.Files.Nodes) > 0 {
		total := max(pr.Files.TotalCount, pr.ChangedFiles, len(pr.Files.Nodes))
		var b strings.Builder
		_, _ = fmt.Fprintf(&b, "  files (%d):\n", total)
		for _, f := range pr.Files.Nodes {
			_, _ = fmt.Fprintf(&b, "    %s +%d -%d\n", sanitizeInline(f.Path), f.Additions, f.Deletions)
		}
		if extra := total - len(pr.Files.Nodes); extra > 0 {
			_, _ = fmt.Fprintf(&b, "    … +%d more (GitHub returns at most %d files)\n", extra, len(pr.Files.Nodes))
		}
		secs = append(secs, prSection{
			text:    b.String(),
			summary: fmt.Sprintf("%d %s", total, render.Plural(total, "file", "files")),
		})
	}
	if wantBody {
		if clean := strings.TrimSpace(render.SanitizeBody(pr.Body)); clean == "" {
			secs = append(secs, prSection{text: "  body: (empty)\n"})
		} else {
			lines := strings.Count(clean, "\n") + 1
			secs = append(secs, prSection{
				text:    "  body:\n    " + strings.ReplaceAll(clean, "\n", "\n    ") + "\n",
				summary: fmt.Sprintf("body (%d %s)", lines, render.Plural(lines, "line", "lines")),
			})
		}
	}
	if wantComments {
		items, serverOmitted := collectComments(pr)
		if len(items) == 0 && serverOmitted == 0 {
			secs = append(secs, prSection{text: "  comments: none\n"})
		} else {
			var b strings.Builder
			_, _ = fmt.Fprintf(&b, "  comments (%d):\n", len(items))
			for _, item := range items {
				when := "pending"
				if !item.at.IsZero() {
					when = formatAge(now.Sub(item.at)) + " ago"
				}
				_, _ = fmt.Fprintf(&b, "    %s%s%s%s%s%s%s\n", when, sep, item.author, sep, item.kind, sep, item.idLabel)
				if item.body != "" {
					b.WriteString("      " + strings.ReplaceAll(item.body, "\n", "\n      ") + "\n")
				}
			}
			if serverOmitted > 0 {
				_, _ = fmt.Fprintf(&b, "    … +%d older %s not fetched\n", serverOmitted, render.Plural(serverOmitted, "item", "items"))
			}
			count := len(items) + serverOmitted
			secs = append(secs, prSection{
				text:    b.String(),
				summary: fmt.Sprintf("%d %s", count, render.Plural(count, "comment", "comments")),
			})
		}
	}
	return secs
}

func trimSection(sec prSection, share int) string {
	tokens := share / render.BudgetBytes(1)
	if tokens > 0 && render.BudgetBytes(tokens) >= minSectionBytes(sec.text) {
		return render.Cap(sec.text, tokens)
	}
	return fmt.Sprintf("  … %s omitted\n", sec.summary)
}

func minSectionBytes(s string) int {
	if nl1 := strings.IndexByte(s, '\n'); nl1 >= 0 {
		if nl2 := strings.IndexByte(s[nl1+1:], '\n'); nl2 >= 0 {
			return nl1 + nl2 + 2
		}
	}
	return len(s)
}

func collectComments(pr prNode) ([]commentItem, int) {
	items := make([]commentItem, 0, len(pr.Comments.Nodes)+len(pr.Reviews.Nodes)+len(pr.ReviewThreads.Nodes))
	addComment := func(kind string, c prComment) {
		items = append(items, commentItem{
			at:      c.CreatedAt,
			id:      c.DatabaseID,
			author:  authorLogin(c.Author),
			kind:    kind,
			idLabel: fmt.Sprintf("id %d", c.DatabaseID),
			body:    strings.TrimSpace(render.SanitizeBody(c.Body)),
		})
	}
	for _, c := range pr.Comments.Nodes {
		addComment("comment", c)
	}
	for _, r := range pr.Reviews.Nodes {
		body := strings.TrimSpace(render.SanitizeBody(r.Body))
		if r.State == "COMMENTED" && body == "" {
			continue
		}
		items = append(items, commentItem{
			at:      r.SubmittedAt,
			id:      r.DatabaseID,
			author:  authorLogin(r.Author),
			kind:    fmt.Sprintf("review (%s)", strings.ReplaceAll(strings.ToLower(r.State), "_", " ")),
			idLabel: fmt.Sprintf("review %d", r.DatabaseID),
			body:    body,
		})
	}
	serverOmitted := max(pr.Comments.TotalCount-len(pr.Comments.Nodes), 0) +
		max(pr.Reviews.TotalCount-len(pr.Reviews.Nodes), 0) +
		max(pr.ReviewThreads.TotalCount-len(pr.ReviewThreads.Nodes), 0)
	for _, thread := range pr.ReviewThreads.Nodes {
		serverOmitted += max(thread.Comments.TotalCount-len(thread.Comments.Nodes), 0)
		locus := sanitizeInline(thread.Path)
		if thread.Line != nil && *thread.Line > 0 {
			locus = fmt.Sprintf("%s:%d", locus, *thread.Line)
		}
		kind := "thread " + locus
		if thread.IsResolved {
			kind += sep + "resolved"
		}
		if thread.IsOutdated {
			kind += sep + "outdated"
		}
		for _, c := range thread.Comments.Nodes {
			addComment(kind, c)
		}
	}
	slices.SortStableFunc(items, func(a, b commentItem) int {
		if c := b.at.Compare(a.at); c != 0 {
			return c
		}
		return cmp.Compare(b.id, a.id)
	})
	return items, serverOmitted
}

func allocateFair(wants []int, avail int) []int {
	alloc := make([]int, len(wants))
	rem := avail
	for rem > 0 {
		unsat := 0
		for i, w := range wants {
			if alloc[i] < w {
				unsat++
			}
		}
		if unsat == 0 || rem < unsat {
			break
		}
		share, extra, capped := rem/unsat, rem%unsat, false
		for i, w := range wants {
			if need := w - alloc[i]; need > 0 && need <= share {
				alloc[i], rem, capped = w, rem-need, true
			}
		}
		if !capped {
			for i, w := range wants {
				if alloc[i] < w {
					alloc[i] += share
					if extra > 0 {
						alloc[i]++
						extra--
					}
				}
			}
			break
		}
	}
	return alloc
}

func stateWord(pr prNode) string {
	if pr.State == "OPEN" {
		if pr.IsDraft {
			return "draft"
		}
		return "ready"
	}
	return strings.ToLower(pr.State)
}

func mergeabilityWord(mergeable, status string) string {
	if mergeable == "" || mergeable == unknownMergeability {
		return "mergeable unknown"
	}
	word := strings.ToLower(mergeable)
	if status == "" || status == unknownMergeability {
		return word
	}
	return fmt.Sprintf("%s (%s)", word, strings.ToLower(status))
}

func reviewDecisionWord(decision string) string {
	if decision == "" {
		return "no review"
	}
	return strings.ReplaceAll(strings.ToLower(decision), "_", " ")
}

func authorLogin(a *prAuthor) string {
	if a == nil || a.Login == "" {
		return "ghost"
	}
	return sanitizeInline(a.Login)
}

func formatAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "moments"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func sanitizeInline(s string) string {
	s = render.ANSIRE.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
}
