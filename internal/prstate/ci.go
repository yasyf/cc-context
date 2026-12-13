package prstate

import (
	"encoding/json"
	"fmt"
	"strings"
)

// GraphiteMergeabilityCheck is the check Graphite holds in progress while a
// pull request waits on its stack.
const GraphiteMergeabilityCheck = "Graphite / mergeability_check"

const namedFailures = 3

// CheckClass is what one check state does to a merge.
type CheckClass int

// CheckPassed and the other CheckClass values classify one check state.
const (
	CheckPassed CheckClass = iota
	CheckFailed
	CheckNeutral
	CheckSkipped
	CheckRunning
)

// Check is one CheckRun or StatusContext on a pull request's head commit.
type Check struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Required bool   `json:"required,omitempty"`
	External bool   `json:"external,omitempty"`
	ID       int64  `json:"-"`
}

// FailedCheck is one failing check on a head commit, marshaling to JSON as its
// name so pr status --json keeps its string-array shape.
type FailedCheck struct {
	Name string
	ID   int64
}

// MarshalJSON encodes c as its check name.
func (c FailedCheck) MarshalJSON() ([]byte, error) {
	return json.Marshal(c.Name)
}

// UnmarshalJSON decodes a check name into c.
func (c *FailedCheck) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &c.Name)
}

// CIState is the rolled-up check verdict for one head commit.
type CIState string

// CIGreen and the other CIState values name a head commit's check verdict.
const (
	CIGreen    CIState = "green"
	CIRed      CIState = "red"
	CIPending  CIState = "pending"
	CINone     CIState = "none"
	CIUnproven CIState = "unproven"
)

// CIReport summarizes one head commit's checks.
type CIReport struct {
	State    CIState       `json:"state"`
	Failing  []FailedCheck `json:"failing,omitempty"`
	Running  int           `json:"running,omitempty"`
	Rollup   string        `json:"rollup,omitempty"`
	Deferred int           `json:"deferred_to,omitempty"`
}

// ClassifyCheck reads one GitHub check conclusion or status into its CheckClass.
func ClassifyCheck(state string) CheckClass {
	switch state {
	case "SUCCESS":
		return CheckPassed
	case "SKIPPED":
		return CheckSkipped
	case "NEUTRAL":
		return CheckNeutral
	case "QUEUED", "IN_PROGRESS", "PENDING", "WAITING", "REQUESTED", "EXPECTED":
		return CheckRunning
	default:
		return CheckFailed
	}
}

// Checks flattens a rollup into its individual checks, omitting Graphite's
// mergeability check.
func Checks(rollup *Rollup) []Check {
	if rollup == nil || len(rollup.Contexts.Nodes) == 0 {
		return nil
	}
	checks := make([]Check, 0, len(rollup.Contexts.Nodes))
	for _, c := range rollup.Contexts.Nodes {
		check := Check{Name: c.Context, State: c.State, External: true}
		if c.Typename == "CheckRun" {
			check = Check{Name: c.Name, State: c.Conclusion, ID: c.DatabaseID}
			if c.Conclusion == "" {
				check.State = c.Status
			}
		}
		if check.Name == GraphiteMergeabilityCheck {
			continue
		}
		checks = append(checks, check)
	}
	return checks
}

// GradedChecks counts the checks that reached a pass or fail verdict.
func GradedChecks(checks []Check) int {
	n := 0
	for _, c := range checks {
		switch ClassifyCheck(c.State) {
		case CheckPassed, CheckFailed:
			n++
		}
	}
	return n
}

// CIOf classifies a head commit's rollup into a CIReport.
func CIOf(rollup *Rollup) CIReport {
	checks := Checks(rollup)
	r := CIReport{State: CINone}
	for _, c := range checks {
		switch ClassifyCheck(c.State) {
		case CheckFailed:
			r.Failing = append(r.Failing, FailedCheck{Name: c.Name, ID: c.ID})
		case CheckRunning:
			r.Running++
		}
	}
	switch {
	case len(r.Failing) > 0:
		r.State = CIRed
	case r.Running > 0:
		r.State = CIPending
	case rollup != nil && ClassifyCheck(rollup.State) == CheckFailed:
		r.State, r.Rollup = CIRed, rollup.State
	case rollup != nil && rollup.UnfinishedActions > 0:
		r.State, r.Running = CIPending, rollup.UnfinishedActions
	case GradedChecks(checks) > 0:
		r.State = CIGreen
	}
	return r
}

// Format renders the CI report, appending job ids after failing check runs when
// withJobs is true, and reports whether any job id was written.
func (ci CIReport) Format(withJobs bool) (string, bool) {
	switch {
	case len(ci.Failing) > 0:
		n := min(len(ci.Failing), namedFailures)
		parts := make([]string, n)
		hasJob := false
		for i := range n {
			c := ci.Failing[i]
			if withJobs && c.ID != 0 {
				parts[i] = fmt.Sprintf("%s job %d", c.Name, c.ID)
				hasJob = true
			} else {
				parts[i] = c.Name
			}
		}
		rest := ""
		if len(ci.Failing) > namedFailures {
			rest = fmt.Sprintf(" +%d more", len(ci.Failing)-namedFailures)
		}
		return "ci red: " + strings.Join(parts, ", ") + rest, hasJob
	case ci.Rollup != "":
		return "ci red: rollup " + strings.ToLower(ci.Rollup), false
	case ci.State == CIUnproven:
		return "ci unproven: redundant skip, no full run", false
	case ci.State == CIPending && ci.Deferred != 0:
		return fmt.Sprintf("ci pending: %d running, full run on #%d", ci.Running, ci.Deferred), false
	case ci.State == CIPending:
		return fmt.Sprintf("ci pending: %d running", ci.Running), false
	case ci.Deferred != 0:
		return fmt.Sprintf("ci green: full run on #%d", ci.Deferred), false
	}
	return "ci " + string(ci.State), false
}
