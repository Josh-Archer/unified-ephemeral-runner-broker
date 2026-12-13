package imagecontracts

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The automatic release is itself a workflow_dispatch. Checking only the
// trigger type would still let it attempt writes to downstream repositories.
func TestReleaseLeavesPinsToConsumers(t *testing.T) {
	for _, name := range []string{"release.yml", "auto-release.yml"} {
		content := readFile(t, ".github/workflows/"+name)
		for _, forbidden := range []string{"create_pin_pr", "consumer_repos", "GITOPS_PAT", "create-gitops-pin-pr.sh", "promote-consumers"} {
			if strings.Contains(content, forbidden) {
				t.Errorf("%s still references downstream pinning via %q", name, forbidden)
			}
		}
	}
}

func TestReleaseWaitsForArtifactChecks(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct {
			Needs yaml.Node
		}
	}
	if err := yaml.Unmarshal([]byte(readFile(t, ".github/workflows/release.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	var needs []string
	job := workflow.Jobs["github-release"]
	if err := job.Needs.Decode(&needs); err != nil {
		t.Fatal(err)
	}
	for _, check := range []string{"verify-images", "verify-drift"} {
		if !slices.Contains(needs, check) {
			t.Errorf("GitHub release must wait for %s", check)
		}
	}
}

func TestManualPinRequiresExplicitConsumerToken(t *testing.T) {
	cmd := exec.Command("bash", filepath.Join(repoRoot(t), "scripts/create-gitops-pin-pr.sh"))
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"VERSION=v1.2.3", "SOURCE_REF=v1.2.3", "SOURCE_SHA=abcdef0", "GITHUB_TOKEN=repository-only"}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "GH_TOKEN is required") {
		t.Fatalf("expected missing consumer token error, got %v: %s", err, out)
	}
}
