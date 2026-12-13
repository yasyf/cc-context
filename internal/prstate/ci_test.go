package prstate

import (
	"reflect"
	"slices"
	"testing"
)

func TestClassifyCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		state string
		want  CheckClass
	}{
		{"SUCCESS", CheckPassed},
		{"SKIPPED", CheckSkipped},
		{"NEUTRAL", CheckNeutral},
		{"FAILURE", CheckFailed},
		{"CANCELLED", CheckFailed},
		{"TIMED_OUT", CheckFailed},
		{"ACTION_REQUIRED", CheckFailed},
		{"IN_PROGRESS", CheckRunning},
		{"EXPECTED", CheckRunning},
		{"A_STATE_ADDED_LATER", CheckFailed},
		{"", CheckFailed},
	}
	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			t.Parallel()
			if got := ClassifyCheck(tt.state); got != tt.want {
				t.Errorf("ClassifyCheck(%q) = %v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

func TestChecksReadsEachVerdictAndSkipsGraphite(t *testing.T) {
	t.Parallel()
	rollup := &Rollup{State: "PENDING"}
	rollup.Contexts.Nodes = []Context{
		{Typename: "CheckRun", Name: "label", Conclusion: "SUCCESS", Status: "COMPLETED", DatabaseID: 101},
		{Typename: "CheckRun", Name: "build", Status: "IN_PROGRESS", DatabaseID: 102},
		{Typename: "StatusContext", Context: "buildkite/tests", State: "PENDING"},
		{Typename: "CheckRun", Name: GraphiteMergeabilityCheck, Status: "IN_PROGRESS"},
	}
	want := []Check{
		{Name: "label", State: "SUCCESS", ID: 101},
		{Name: "build", State: "IN_PROGRESS", ID: 102},
		{Name: "buildkite/tests", State: "PENDING", External: true},
	}
	if got := Checks(rollup); !slices.Equal(got, want) {
		t.Errorf("Checks() = %+v, want %+v", got, want)
	}
	if got := Checks(nil); got != nil {
		t.Errorf("Checks(nil) = %+v, want nil", got)
	}
}

func TestCIOf(t *testing.T) {
	t.Parallel()
	rollupOf := func(state string, nodes ...Context) *Rollup {
		r := &Rollup{State: state}
		r.Contexts.TotalCount = len(nodes)
		r.Contexts.Nodes = nodes
		return r
	}
	checkRun := func(name, conclusion, status string, id int64) Context {
		return Context{Typename: "CheckRun", Name: name, Conclusion: conclusion, Status: status, DatabaseID: id}
	}

	tests := []struct {
		name    string
		rollup  *Rollup
		want    CIReport
		line    string
		jobLine string
		hasJob  bool
	}{
		{"nothing reported", nil, CIReport{State: CINone}, "ci none", "ci none", false},
		{"only skipped", rollupOf("SUCCESS", checkRun("request", "SKIPPED", "COMPLETED", 1)), CIReport{State: CINone}, "ci none", "ci none", false},
		{
			"running with nothing failed",
			rollupOf("PENDING", checkRun("lint", "SUCCESS", "COMPLETED", 1), checkRun("test", "", "IN_PROGRESS", 2)),
			CIReport{State: CIPending, Running: 1},
			"ci pending: 1 running",
			"ci pending: 1 running",
			false,
		},
		{
			"only Graphite's mergeability check held open",
			rollupOf("PENDING", checkRun("lint", "SUCCESS", "COMPLETED", 1), checkRun(GraphiteMergeabilityCheck, "", "IN_PROGRESS", 2)),
			CIReport{State: CIGreen},
			"ci green",
			"ci green",
			false,
		},
		{
			"every context green with a workflow still to report",
			func() *Rollup {
				rollup := rollupOf("SUCCESS", checkRun("Socket Security", "SUCCESS", "COMPLETED", 1))
				rollup.UnfinishedActions = 2
				return rollup
			}(),
			CIReport{State: CIPending, Running: 2},
			"ci pending: 2 running",
			"ci pending: 2 running",
			false,
		},
		{
			"a failed rollup with nothing failing under it",
			rollupOf("ERROR", checkRun("lint", "SUCCESS", "COMPLETED", 1)),
			CIReport{State: CIRed, Rollup: "ERROR"},
			"ci red: rollup error",
			"ci red: rollup error",
			false,
		},
		{
			"failures named with job ids and capped",
			rollupOf("FAILURE",
				checkRun("a", "FAILURE", "COMPLETED", 11),
				checkRun("b", "CANCELLED", "COMPLETED", 22),
				Context{Typename: "StatusContext", Context: "buildkite/test", State: "ERROR"},
				checkRun("d", "TIMED_OUT", "COMPLETED", 44),
				checkRun("e", "", "IN_PROGRESS", 55),
			),
			CIReport{
				State:   CIRed,
				Failing: []string{"a", "b", "buildkite/test", "d"},
				FailedChecks: []Check{
					{Name: "a", State: "FAILURE", ID: 11},
					{Name: "b", State: "CANCELLED", ID: 22},
					{Name: "buildkite/test", State: "ERROR", External: true},
					{Name: "d", State: "TIMED_OUT", ID: 44},
				},
				Running: 1,
			},
			"ci red: a, b, buildkite/test +1 more",
			"ci red: a job 11, b job 22, buildkite/test +1 more",
			true,
		},
		{
			"external failure only carries no job id",
			rollupOf("FAILURE", Context{Typename: "StatusContext", Context: "buildkite/test", State: "FAILURE"}),
			CIReport{
				State:        CIRed,
				Failing:      []string{"buildkite/test"},
				FailedChecks: []Check{{Name: "buildkite/test", State: "FAILURE", External: true}},
			},
			"ci red: buildkite/test",
			"ci red: buildkite/test",
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := CIOf(tt.rollup)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CIOf = %+v, want %+v", got, tt.want)
			}
			if line := got.String(); line != tt.line {
				t.Errorf("String() = %q, want %q", line, tt.line)
			}
			if line, hasJob := got.Format(true); line != tt.jobLine || hasJob != tt.hasJob {
				t.Errorf("Format(true) = (%q, %v), want (%q, %v)", line, hasJob, tt.jobLine, tt.hasJob)
			}
		})
	}
}
