package releasecontract

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestPostreleaseWorkflows(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test source")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "..", ".."))
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	ci := read("ci.yml")
	guides := read("guides.yml")
	release := read("release.yml")
	for name, workflow := range map[string]string{"CI": ci, "Guides": guides} {
		for _, required := range []string{
			"commit:",
			"required: true",
			"${{ inputs.commit || github.sha }}",
		} {
			if !strings.Contains(workflow, required) {
				t.Errorf("%s workflow missing %q", name, required)
			}
		}
	}
	if err := checkCISourceCheckouts(ci); err != nil {
		t.Error(err)
	}
	for _, required := range []string{
		`echo "sha=$(git rev-parse HEAD)" >> "$GITHUB_OUTPUT"`,
		"commit: ${{ steps.commit.outputs.sha }}",
		"post-release-guides:",
		"parallel_commits: true",
	} {
		if !strings.Contains(release, required) {
			t.Errorf("Release workflow missing %q", required)
		}
	}
	if got := strings.Count(release, "needs: descriptor"); got != 2 {
		t.Errorf("native descriptor dependencies = %d, want 2", got)
	}
	if got := strings.Count(release, "commit: ${{ needs.descriptor.outputs.commit }}"); got != 1 {
		t.Errorf("native exact-commit inputs = %d, want 1", got)
	}
	for _, forbidden := range []string{"actions: write", "gh run watch", "/dispatches"} {
		if strings.Contains(release, forbidden) {
			t.Errorf("Release workflow retains %q", forbidden)
		}
	}
}

const candidateRef = "ref: ${{ inputs.commit || github.sha }}"

var pinnedRef = regexp.MustCompile(`(?m)^\s*ref: [0-9a-f]{40}\s*$`)

// checkCISourceCheckouts holds every CI checkout to the exact commit under
// test. A checkout of any other commit is how a pinned baseline would creep
// back in, so a ref pinned to a sha fails as loudly as a mutable one.
func checkCISourceCheckouts(ci string) error {
	if pinnedRef.MatchString(ci) {
		return errors.New("CI checks out a pinned commit; every checkout validates the commit under test")
	}
	checkouts := strings.Count(ci, "uses: actions/checkout@v7")
	refs := strings.Count(ci, candidateRef)
	if checkouts == 0 || checkouts != refs {
		return fmt.Errorf("CI candidate exact checkout refs = %d, want %d nonzero checkouts", refs, checkouts)
	}
	return nil
}

func TestCISourceCheckoutContract(t *testing.T) {
	candidate := "      - uses: actions/checkout@v7\n        with:\n          " + candidateRef + "\n"
	pinned := "      - uses: actions/checkout@v7\n        with:\n          ref: 59bbfcbd3cf30240f41f4b360638b13a92ef8810\n          path: .ci-baseline\n"
	workflow := "jobs:\n  build:\n" + candidate + "  release:\n" + candidate
	for _, tc := range []struct {
		name string
		ci   string
		want string
	}{
		{"exact candidates", workflow, ""},
		{"pinned baseline", workflow + "  baseline:\n" + pinned, "pinned commit"},
		{"mutable candidate", strings.Replace(workflow, candidateRef, "ref: main", 1), "candidate exact checkout"},
		{"missing ref", strings.Replace(workflow, "        with:\n          "+candidateRef+"\n", "", 1), "candidate exact checkout"},
		{"no checkouts", "jobs:\n  build:\n", "candidate exact checkout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCISourceCheckouts(tc.ci)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("checkout contract error = %v, want %q", err, tc.want)
			}
		})
	}
}
