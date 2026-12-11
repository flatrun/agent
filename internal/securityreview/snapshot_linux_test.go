package securityreview

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flatrun/agent/pkg/securityprofile"
)

func TestSnapshotBoundsLinksAndRetainsValidFiles(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "valid.php"), []byte("<?php echo 1;"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "oversized"), make([]byte, (1<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "valid.php"), filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "independent.php"), []byte("<?php echo 2;"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := SnapshotFiles(context.Background(), t.TempDir(), root, []string{"."}, securityprofile.Draft("php").Budget)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.ReadFile(filepath.Join(snapshot.Path, "independent.php")); err != nil {
		t.Fatal("valid observation lost", err)
	}
	if len(snapshot.Omissions) == 0 || len(snapshot.Boundaries) < 2 {
		t.Fatalf("missing incomplete coverage: %+v", snapshot)
	}
	for _, path := range []string{"../outside", "/etc/passwd"} {
		if _, err = SnapshotFiles(context.Background(), t.TempDir(), root, []string{path}, securityprofile.Draft("php").Budget); err == nil {
			t.Fatal("escape accepted")
		}
	}
	if _, err = SnapshotFiles(context.Background(), t.TempDir(), filepath.Join(root, "escape"), []string{"."}, securityprofile.Draft("php").Budget); err == nil {
		t.Fatal("symlink root accepted")
	}
}

func TestDeepSnapshotPathsPreserveOtherFiles(t *testing.T) {
	root := t.TempDir()
	path := root
	for i := 0; i < 20; i++ {
		path = filepath.Join(path, strings.Repeat("d", 150))
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "valid.php"), []byte("<?php echo 1;"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := SnapshotFiles(context.Background(), t.TempDir(), root, []string{"."}, securityprofile.Draft("php").Budget)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.ReadFile(filepath.Join(snapshot.Path, "valid.php")); err != nil || len(snapshot.Omissions) == 0 {
		t.Fatalf("deep path discarded valid evidence or omission: %v %+v", err, snapshot.Omissions)
	}
	scratch := t.TempDir()
	if _, err = SnapshotFiles(context.Background(), scratch, root, []string{"../escape"}, securityprofile.Draft("php").Budget); err == nil {
		t.Fatal("invalid path accepted")
	}
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed snapshot left scratch files: %v %v", entries, err)
	}
}

func TestSnapshotExcludesCredentialAndSessionInputs(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{".env": "APP_NAME=demo", "config.php": "<?php $password = 'your-api-key-here';", "request.txt": "Authorization: Basic example-only", "camel.json": `{"privateKey": "example-only"}`, "hyphen.yml": "private-key: example-only", "valid.php": "<?php echo 1;"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sessions", "opaque-id"), []byte("private session material"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := SnapshotFiles(context.Background(), t.TempDir(), root, []string{"."}, securityprofile.Draft("php").Budget)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", "config.php", "sessions", "request.txt", "camel.json", "hyphen.yml"} {
		if _, err := os.Stat(filepath.Join(snapshot.Path, name)); !os.IsNotExist(err) {
			t.Fatalf("credential or session input retained: %s %v", name, err)
		}
	}
	if _, err := os.ReadFile(filepath.Join(snapshot.Path, "valid.php")); err != nil || len(snapshot.Omissions) < 3 {
		t.Fatalf("valid finding or privacy gaps lost: %v %+v", err, snapshot.Omissions)
	}
}

func TestCancelledSnapshotRemovesScratch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	scratch := t.TempDir()
	_, err := SnapshotFiles(ctx, scratch, t.TempDir(), []string{"."}, securityprofile.Draft("go").Budget)
	if err != context.Canceled {
		t.Fatalf("cancelled snapshot returned %v", err)
	}
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("scratch after cancellation: %v, %v", entries, err)
	}
}

func BenchmarkSnapshotManySmallFiles(b *testing.B) {
	root, scratch := b.TempDir(), b.TempDir()
	data := []byte(strings.Repeat("contents ", 512))
	const count = 512
	for i := 0; i < count; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%d", i)), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	budget := securityprofile.Draft("go").Budget
	b.SetBytes(int64(len(data) * count))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snapshot, err := SnapshotFiles(context.Background(), scratch, root, []string{"."}, budget)
		if err != nil || snapshot.Files != count {
			b.Fatalf("captured %d files: %v", snapshot.Files, err)
		}
		if err = os.RemoveAll(snapshot.Path); err != nil {
			b.Fatal(err)
		}
	}
}
