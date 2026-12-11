//go:build linux

package securityreview

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flatrun/agent/pkg/models"
	"github.com/flatrun/agent/pkg/securityprofile"
)

func TestManifestFailureRemovesCollectorInputs(t *testing.T) {
	store := testStore(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx\n"), 0600); err != nil {
		t.Fatal(err)
	}
	deployment := &models.Deployment{Name: "shop", Path: root, Services: []models.Service{{Name: "web", Mounts: []models.ServiceMount{{Type: "bind", Source: root, Target: "/srv"}}}}}
	discovery, err := Discover(deployment)
	if err != nil {
		t.Fatal(err)
	}
	profile := securityprofile.Draft("php")
	profile.Targets["web"] = securityprofile.Target{Service: "web", Roots: []string{"/srv"}, MetadataSources: []string{"inventory"}}
	profile.Reviews["source"] = securityprofile.Review{Concern: "integrity", Target: "web", Runs: []string{"full"}, Collect: []securityprofile.Collector{{ID: "files", Image: "registry/collector@sha256:" + strings.Repeat("a", 64), Command: []string{"python3", "/collectors/inventory.py"}, SnapshotPaths: []string{"."}, MetadataSources: []string{"inventory"}}}}
	proposal, err := store.Propose("shop", "", discovery.Revision, "operator", profile)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Approve("shop", proposal.ID, "", discovery.Revision, proposal.ProfileRevision, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec("ALTER TABLE manifests RENAME COLUMN files TO invalid"); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	engine := NewEngine(store, Runner{ScratchRoot: scratch}, nil, func(string) (*models.Deployment, error) { return deployment, nil })
	report, err := engine.Queue("shop", "full", state.Revision, discovery.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if err = engine.Process(context.Background(), report); err == nil {
		t.Fatal("expected manifest failure")
	}
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("collector inputs left behind: %v %v", entries, err)
	}
}
