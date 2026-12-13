package prview

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yasyf/cc-context/internal/prstate"
	"github.com/yasyf/cc-context/internal/render"
)

const (
	sep           = " · "
	charsPerToken = 4
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[ -/]*[0-~]`)

type commentItem struct {
	at      time.Time
	id      int64
	author  string
	kind    string
	idLabel string
	body    string
}

type prSection struct {
	full   string
	render func(budgetBytes int) string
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

		secs := buildSections(repo, pr, wantBody, wantComments, budgetTokens, now)
		sections[i] = secs
		for _, sec := range secs {
			wants[i] += len(sec.full)
		}
	}

	var footers strings.Builder
	if anyJobID {
		_, _ = fmt.Fprintf(&footers, "read a failing job's log with: ccx vcs job-log <job-id> -R %s\n", repo)
	}
	if openList && totalOpen > len(prs) {
		_, _ = fmt.Fprintf(&footers, "… +%d more open %s not shown — read any by number with: ccx vcs pr view %s#<number>\n",
			totalOpen-len(prs), plural(totalOpen-len(prs), "pull request", "pull requests"), repo)
	}
	footerText := footers.String()
	if footerText != "" {
		fixedBytes += 1 + len(footerText)
	}

	availBytes := max(render.BudgetBytes(budgetTokens)-fixedBytes, 0)
	prAllocs := allocateFair(wants, availBytes)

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
			secWants[j] = len(sec.full)
		}
		secAllocs := allocateFair(secWants, prAllocs[i])
		for j, sec := range secs {
			if secAllocs[j] >= len(sec.full) {
				out.WriteString(sec.full)
			} else {
				out.WriteString(sec.render(secAllocs[j]))
			}
		}
	}
	if footerText != "" {
		out.WriteByte('\n')
		out.WriteString(footerText)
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
		fmt.Sprintf("+%d -%d in %d %s", pr.Additions, pr.Deletions, pr.ChangedFiles, plural(pr.ChangedFiles, "file", "files")),
		fmt.Sprintf("head %s on %s → %s", shortSHA9(pr.HeadRefOid), sanitizeInline(pr.HeadRefName), sanitizeInline(pr.BaseRefName)),
		fmt.Sprintf("opened %s ago", formatAge(now.Sub(pr.CreatedAt))),
		fmt.Sprintf("updated %s ago", formatAge(now.Sub(pr.UpdatedAt))),
	)
	return fmt.Sprintf("%s#%d  %s\n  %s\n", repo, pr.Number, sanitizeInline(pr.Title), strings.Join(segs, sep)), hasJob
}

func buildSections(repo string, pr prNode, wantBody, wantComments bool, budgetTokens int, now time.Time) []prSection {
	secs := make([]prSection, 0, 3)
	if len(pr.Files.Nodes) > 0 {
		total := max(pr.Files.TotalCount, pr.ChangedFiles, len(pr.Files.Nodes))
		entries := make([]string, len(pr.Files.Nodes))
		for i, f := range pr.Files.Nodes {
			entries[i] = fmt.Sprintf("%s +%d -%d", sanitizeInline(f.Path), f.Additions, f.Deletions)
		}
		full := renderFullFiles(entries, total)
		prNum := pr.Number
		secs = append(secs, prSection{
			full: full,
			render: func(limit int) string {
				return renderTrimmedFiles(repo, prNum, entries, total, len(full), limit, budgetTokens)
			},
		})
	}
	if wantBody {
		clean := strings.TrimSpace(sanitizeBody(pr.Body))
		full := renderFullBody(clean)
		prNum := pr.Number
		secs = append(secs, prSection{
			full: full,
			render: func(limit int) string {
				return renderTrimmedBody(repo, prNum, clean, len(full), limit, budgetTokens)
			},
		})
	}
	if wantComments {
		items, serverOmitted := collectComments(pr)
		full, itemTexts := renderFullComments(items, serverOmitted, now)
		prNum := pr.Number
		secs = append(secs, prSection{
			full: full,
			render: func(limit int) string {
				return renderTrimmedComments(repo, prNum, items, itemTexts, serverOmitted, len(full), limit, budgetTokens, now)
			},
		})
	}
	return secs
}

func renderFullFiles(entries []string, total int) string {
	serverOmitted := total - len(entries)
	if serverOmitted > 0 {
		return fmt.Sprintf("  files: %s, +%d more (GitHub returns at most %d files)\n", strings.Join(entries, ", "), serverOmitted, len(entries))
	}
	return "  files: " + strings.Join(entries, ", ") + "\n"
}

func renderTrimmedFiles(repo string, number int, entries []string, total, fullLen, limit, currentBudget int) string {
	call := narrowCall(repo, number, "", currentBudget, fullLen)
	sampleFooter := fmt.Sprintf("  … +%d files omitted — %s\n", total, call)
	lineLimit := limit - len(sampleFooter)

	const prefix = "  files: "
	var b strings.Builder
	shown := 0
	for i, entry := range entries {
		omittedAfter := total - (i + 1)
		suffix := "\n"
		if omittedAfter > 0 {
			suffix = fmt.Sprintf(", +%d more\n", omittedAfter)
		}
		sepLen := 0
		if i > 0 {
			sepLen = 2
		}
		nextLen := len(prefix) + b.Len() + sepLen + len(entry) + len(suffix)
		if nextLen > lineLimit {
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(entry)
		shown++
	}
	if shown == 0 {
		return fmt.Sprintf("  … %d %s omitted — %s\n", total, plural(total, "file", "files"), call)
	}
	omitted := total - shown
	return fmt.Sprintf("%s%s, +%d more\n  … +%d %s omitted — %s\n",
		prefix, b.String(), omitted, omitted, plural(omitted, "file", "files"), call)
}

func renderFullBody(clean string) string {
	if clean == "" {
		return "  body: (empty)\n"
	}
	return "  body:\n    " + strings.ReplaceAll(clean, "\n", "\n    ") + "\n"
}

func renderTrimmedBody(repo string, number int, clean string, fullLen, limit, currentBudget int) string {
	if clean == "" {
		return "  body: (empty)\n"
	}
	call := narrowCall(repo, number, "--body", currentBudget, fullLen)
	const header = "  body:\n"
	footerReserve := len(call) + 52
	kept, omittedLines, omittedTokens, trimmed := trimIndented(clean, "    ", limit-len(header)-footerReserve)
	if !trimmed {
		return header + kept
	}
	if kept == "" {
		return fmt.Sprintf("  … body (%d %s, ~%d tokens) omitted — %s\n",
			omittedLines, plural(omittedLines, "line", "lines"), omittedTokens, call)
	}
	return fmt.Sprintf("%s%s  … +%d %s, ~%d tokens of body omitted — %s\n",
		header, kept, omittedLines, plural(omittedLines, "line", "lines"), omittedTokens, call)
}

func collectComments(pr prNode) ([]commentItem, int) {
	items := make([]commentItem, 0, len(pr.Comments.Nodes)+len(pr.Reviews.Nodes)+len(pr.ReviewThreads.Nodes))
	for _, c := range pr.Comments.Nodes {
		items = append(items, commentItem{
			at:      c.CreatedAt,
			id:      c.DatabaseID,
			author:  authorLogin(c.Author),
			kind:    "comment",
			idLabel: fmt.Sprintf("id %d", c.DatabaseID),
			body:    strings.TrimSpace(sanitizeBody(c.Body)),
		})
	}
	for _, r := range pr.Reviews.Nodes {
		body := strings.TrimSpace(sanitizeBody(r.Body))
		if r.State == "COMMENTED" && body == "" {
			continue
		}
		items = append(items, commentItem{
			at:      r.SubmittedAt,
			id:      r.DatabaseID,
			author:  authorLogin(r.Author),
			kind:    fmt.Sprintf("review (%s)", reviewStateWord(r.State)),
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
			items = append(items, commentItem{
				at:      c.CreatedAt,
				id:      c.DatabaseID,
				author:  authorLogin(c.Author),
				kind:    kind,
				idLabel: fmt.Sprintf("id %d", c.DatabaseID),
				body:    strings.TrimSpace(sanitizeBody(c.Body)),
			})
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

func formatCommentHeader(item commentItem, now time.Time) string {
	when := "pending"
	if !item.at.IsZero() {
		when = formatAge(now.Sub(item.at)) + " ago"
	}
	return fmt.Sprintf("    %s%s%s%s%s%s%s\n", when, sep, item.author, sep, item.kind, sep, item.idLabel)
}

func renderFullComments(items []commentItem, serverOmitted int, now time.Time) (string, []string) {
	if len(items) == 0 && serverOmitted == 0 {
		return "  comments: none\n", nil
	}
	itemTexts := make([]string, len(items))
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "  comments (%d):\n", len(items))
	for i, item := range items {
		head := formatCommentHeader(item, now)
		text := head
		if item.body != "" {
			text += "      " + strings.ReplaceAll(item.body, "\n", "\n      ") + "\n"
		}
		itemTexts[i] = text
		b.WriteString(text)
	}
	if serverOmitted > 0 {
		_, _ = fmt.Fprintf(&b, "  … +%d older %s not fetched\n", serverOmitted, plural(serverOmitted, "item", "items"))
	}
	return b.String(), itemTexts
}

func renderTrimmedComments(
	repo string,
	number int,
	items []commentItem,
	itemTexts []string,
	serverOmitted, fullLen, limit, currentBudget int,
	now time.Time,
) string {
	if len(items) == 0 && serverOmitted == 0 {
		return "  comments: none\n"
	}
	call := narrowCall(repo, number, "--comments", currentBudget, fullLen)
	hdr := fmt.Sprintf("  comments (%d):\n", len(items))
	footerReserve := len(call) + 64
	avail := limit - footerReserve
	if avail <= len(hdr) {
		return fmt.Sprintf("  … %d %s (~%d tokens) omitted — %s\n",
			len(items)+serverOmitted, plural(len(items)+serverOmitted, "comment", "comments"), estTokens(fullLen), call)
	}

	var b strings.Builder
	b.WriteString(hdr)
	shown := 0
	for _, text := range itemTexts {
		if b.Len()+len(text) > avail {
			break
		}
		b.WriteString(text)
		shown++
	}
	if shown == 0 {
		if len(items) > 0 {
			head := formatCommentHeader(items[0], now)
			if items[0].body != "" && len(hdr)+len(head) < avail {
				kept, omLines, omTokens, trimmed := trimIndented(items[0].body, "      ", avail-len(hdr)-len(head))
				if kept != "" && trimmed {
					b.WriteString(head)
					b.WriteString(kept)
					older := len(items) - 1 + serverOmitted
					if older > 0 {
						restBytes := omTokens * charsPerToken
						for _, t := range itemTexts[1:] {
							restBytes += len(t)
						}
						_, _ = fmt.Fprintf(&b, "  … +%d %s of this comment and %d older %s (~%d tokens) omitted — %s\n",
							omLines, plural(omLines, "line", "lines"), older, plural(older, "comment", "comments"), estTokens(restBytes), call)
						return b.String()
					}
					_, _ = fmt.Fprintf(&b, "  … +%d %s, ~%d tokens of comment omitted — %s\n",
						omLines, plural(omLines, "line", "lines"), omTokens, call)
					return b.String()
				}
			}
		}
		return fmt.Sprintf("  … %d %s (~%d tokens) omitted — %s\n",
			len(items)+serverOmitted, plural(len(items)+serverOmitted, "comment", "comments"), estTokens(fullLen), call)
	}
	older := len(items) - shown + serverOmitted
	omittedBytes := 0
	for _, t := range itemTexts[shown:] {
		omittedBytes += len(t)
	}
	if omittedBytes == 0 && serverOmitted > 0 {
		_, _ = fmt.Fprintf(&b, "  … +%d older %s not fetched\n", serverOmitted, plural(serverOmitted, "item", "items"))
		return b.String()
	}
	_, _ = fmt.Fprintf(&b, "  … +%d older %s (~%d tokens) omitted — %s\n",
		older, plural(older, "comment", "comments"), estTokens(omittedBytes), call)
	return b.String()
}

func allocateFair(wants []int, avail int) []int {
	n := len(wants)
	alloc := make([]int, n)
	if n == 0 || avail <= 0 {
		return alloc
	}
	rem := avail
	active := make([]int, n)
	for i := range n {
		active[i] = i
	}
	for len(active) > 0 && rem > 0 {
		share := rem / len(active)
		if share == 0 {
			break
		}
		next := make([]int, 0, len(active))
		progressed := false
		for _, idx := range active {
			need := wants[idx] - alloc[idx]
			if need <= share {
				alloc[idx] += need
				rem -= need
				progressed = true
			} else {
				next = append(next, idx)
			}
		}
		if !progressed {
			per := rem / len(active)
			extra := rem % len(active)
			for i, idx := range active {
				alloc[idx] += per
				if i < extra {
					alloc[idx]++
				}
			}
			break
		}
		active = next
	}
	return alloc
}

func trimIndented(text, indent string, budgetBytes int) (kept string, omittedLines, omittedTokens int, trimmed bool) {
	lines := strings.Split(text, "\n")
	if budgetBytes <= 0 {
		return "", len(lines), estTokens(len(text)), true
	}
	var b strings.Builder
	for i, line := range lines {
		need := len(indent) + len(line) + 1
		if b.Len()+need <= budgetBytes {
			b.WriteString(indent)
			b.WriteString(line)
			b.WriteByte('\n')
			continue
		}
		if i == 0 {
			room := budgetBytes - len(indent) - 1
			if room > 0 {
				if cut := snapRuneStart(line, room); cut > 0 {
					b.WriteString(indent)
					b.WriteString(line[:cut])
					b.WriteByte('\n')
					omittedBytes := len(line[cut:])
					for _, rest := range lines[1:] {
						omittedBytes += 1 + len(rest)
					}
					return b.String(), len(lines), estTokens(omittedBytes), true
				}
			}
			return "", len(lines), estTokens(len(text)), true
		}
		omittedBytes := 0
		for j, rest := range lines[i:] {
			if j > 0 {
				omittedBytes++
			}
			omittedBytes += len(rest)
		}
		return b.String(), len(lines) - i, estTokens(omittedBytes), true
	}
	return b.String(), 0, 0, false
}

func narrowCall(repo string, number int, flag string, currentBudget, neededBytes int) string {
	target := suggestedBudget(currentBudget, neededBytes)
	if flag != "" {
		return fmt.Sprintf("ccx vcs pr view %s#%d %s --budget %d", repo, number, flag, target)
	}
	return fmt.Sprintf("ccx vcs pr view %s#%d --budget %d", repo, number, target)
}

func suggestedBudget(currentTokens, neededBytes int) int {
	neededTokens := (neededBytes+charsPerToken-1)/charsPerToken + 500
	target := max(DefaultBudget, neededTokens)
	if currentTokens >= DefaultBudget {
		target = max(target, currentTokens*2)
	}
	return ((target + 999) / 1000) * 1000
}

func stateWord(pr prNode) string {
	switch pr.State {
	case "MERGED":
		return "merged"
	case "CLOSED":
		return "closed"
	case "OPEN":
		if pr.IsDraft {
			return "draft"
		}
		return "ready"
	default:
		return strings.ToLower(pr.State)
	}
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
	switch decision {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes requested"
	case "REVIEW_REQUIRED":
		return "review required"
	default:
		return "no review"
	}
}

func reviewStateWord(state string) string {
	return strings.ReplaceAll(strings.ToLower(state), "_", " ")
}

func authorLogin(a *prAuthor) string {
	if a == nil || a.Login == "" {
		return "ghost"
	}
	return sanitizeInline(a.Login)
}

func shortSHA9(oid string) string {
	if len(oid) > 9 {
		return oid[:9]
	}
	return oid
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

func sanitizeBody(body string) string {
	body = ansiRE.ReplaceAllString(body, "")
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, body)
}

func sanitizeInline(s string) string {
	s = ansiRE.ReplaceAllString(s, "")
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

func snapRuneStart(s string, i int) int {
	for j := i; j >= 0 && i-j < utf8.UTFMax; j-- {
		if utf8.RuneStart(s[j]) {
			return j
		}
	}
	return i
}

func estTokens(bytes int) int {
	return max(bytes/charsPerToken, 1)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
