package cli

import "testing"

// TestStackSubmitAdoptsTheLanesOwnRawPushes covers a lane raw-rebasing its
// published branch onto trunk and pushing it, then restacking it again locally,
// where each run used to refuse the remote as someone else's push.
func TestStackSubmitAdoptsTheLanesOwnRawPushes(t *testing.T) {
	f := stackRebaseRepo(t, "feature")
	stackAdvanceTrunk(t, f, "upstream.txt", "upstream\n")
	if _, _, err := runStackCmd(t, f, "submit"); err != nil {
		t.Fatalf("stack submit: %v", err)
	}
	stackAdvanceTrunk(t, f, "later.txt", "later\n")
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "origin/main")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-qf", "origin", "feature")
	if _, _, err := runStackCmd(t, f, "rebase", "--dry-run"); err != nil {
		t.Fatalf("stack rebase --dry-run after the lane's own raw push: %v", err)
	}
	stackAdvanceTrunk(t, f, "latest.txt", "latest\n")
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "origin/main")

	if _, _, err := runStackCmd(t, f, "submit"); err != nil {
		t.Fatalf("stack submit over the lane's own earlier raw push: %v", err)
	}
	if n := gitAt(t, f.Env(), f.RemoteDir, "rev-list", "--count", "main..feature"); n != "1" {
		t.Errorf("origin feature holds %s commits over main, want its own 1", n)
	}
}
