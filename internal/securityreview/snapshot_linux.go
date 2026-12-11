package securityreview

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/flatrun/agent/pkg/securityprofile"
	"golang.org/x/sys/unix"
)

type Snapshot struct {
	Path       string
	Omissions  []Omission
	Boundaries []Omission
	Files      int
	Bytes      int64
}

func SnapshotFiles(ctx context.Context, scratch, root string, paths []string, budget securityprofile.Budget) (snapshot Snapshot, err error) {
	snapshot = Snapshot{Omissions: []Omission{}, Boundaries: []Omission{}}
	if budget.MaxFiles < 1 || budget.MaxSnapshotBytes < 1 {
		return snapshot, fmt.Errorf("snapshot budget required")
	}
	fd, err := openDirectory(root)
	if err != nil {
		return snapshot, fmt.Errorf("snapshot root unavailable or crosses symbolic link")
	}
	defer syscall.Close(fd)
	dir, err := os.MkdirTemp(scratch, "snapshot-")
	if err != nil {
		return snapshot, err
	}
	snapshot.Path = dir
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
			snapshot.Path = ""
		}
	}()
	if err = os.Chmod(dir, 0755); err != nil {
		return snapshot, err
	}
	if sensitiveSnapshotPath(root) {
		snapshot.Omissions = append(snapshot.Omissions, Omission{".", "credential or session root excluded"})
		return snapshot, nil
	}
	visited := map[string]bool{}
	nodes := 0
	var walk func(int, string, string) error
	walk = func(parent int, name, relative string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		nodes++
		if nodes > budget.MaxFiles {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "entry budget reached"})
			return nil
		}
		if len(relative) > 2048 || strings.Count(relative, string(filepath.Separator)) > 64 {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "path depth or length limit"})
			return nil
		}
		if visited[relative] {
			return nil
		}
		visited[relative] = true
		if sensitiveSnapshotPath(relative) {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "credential or session path excluded"})
			return nil
		}
		handle, e := unix.Openat(parent, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if e != nil {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "unreadable path"})
			return nil
		}
		var metadata unix.Stat_t
		if e = unix.Fstat(handle, &metadata); e != nil {
			unix.Close(handle)
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "unreadable metadata"})
			return nil
		}
		if metadata.Mode&unix.S_IFMT != unix.S_IFREG && metadata.Mode&unix.S_IFMT != unix.S_IFDIR {
			unix.Close(handle)
			snapshot.Boundaries = append(snapshot.Boundaries, Omission{relative, "symbolic link or unsupported file type"})
			return nil
		}
		child, e := syscall.Open(fmt.Sprintf("/proc/self/fd/%d", handle), syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		unix.Close(handle)
		if e != nil {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "unreadable or symbolic link boundary"})
			return nil
		}
		file := os.NewFile(uintptr(child), name)
		defer file.Close()
		info, e := file.Stat()
		if e != nil {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "unreadable metadata"})
			return nil
		}
		if info.IsDir() {
			if e = os.MkdirAll(filepath.Join(dir, relative), 0755); e != nil {
				snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "snapshot directory unavailable"})
				return nil
			}
			for {
				entries, readErr := file.ReadDir(128)
				for _, entry := range entries {
					if e = walk(child, entry.Name(), filepath.Join(relative, entry.Name())); e != nil {
						return e
					}
					if nodes >= budget.MaxFiles {
						snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "entry budget reached"})
						return nil
					}
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "directory unreadable"})
					break
				}
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			snapshot.Boundaries = append(snapshot.Boundaries, Omission{relative, "unsupported file type"})
			return nil
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
			snapshot.Boundaries = append(snapshot.Boundaries, Omission{relative, "hardlink or unknown link count"})
			return nil
		}
		if snapshot.Files >= budget.MaxFiles || info.Size() > budget.MaxFileBytes || snapshot.Bytes+info.Size() > budget.MaxSnapshotBytes {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "file or byte budget reached"})
			return nil
		}
		if e = os.MkdirAll(filepath.Dir(filepath.Join(dir, relative)), 0755); e != nil {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "snapshot directory unavailable"})
			return nil
		}
		out, e := os.OpenFile(filepath.Join(dir, relative), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0444)
		if e != nil {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "snapshot file unavailable"})
			return nil
		}
		n, copyErr := io.Copy(out, io.LimitReader(file, info.Size()+1))
		closeErr := out.Close()
		after, statErr := file.Stat()
		if copyErr != nil || closeErr != nil || statErr != nil || n != info.Size() || after.Size() != info.Size() || after.ModTime() != info.ModTime() {
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "file changed or read incomplete"})
		}
		snapshot.Files++
		snapshot.Bytes += n
		captured, scanErr := os.Open(filepath.Join(dir, relative))
		sensitive := false
		if scanErr == nil {
			sensitive, scanErr = snapshotContainsCredentials(ctx, captured, n)
			_ = captured.Close()
		}
		if scanErr != nil || sensitive {
			_ = os.Remove(filepath.Join(dir, relative))
			snapshot.Omissions = append(snapshot.Omissions, Omission{relative, "credential content or incomplete privacy scan"})
		}
		return nil
	}
	for _, p := range paths {
		if ctx.Err() != nil {
			return snapshot, ctx.Err()
		}
		if nodes >= budget.MaxFiles {
			snapshot.Omissions = append(snapshot.Omissions, Omission{".", "entry budget reached"})
			break
		}
		if p == "" || filepath.IsAbs(p) || filepath.Clean(p) != p || p == ".." || startsParent(p) {
			return snapshot, fmt.Errorf("invalid snapshot path")
		}
		parts := strings.Split(p, string(filepath.Separator))
		if len(p) > 2048 || len(parts) > 65 {
			snapshot.Omissions = append(snapshot.Omissions, Omission{p, "path depth or length limit"})
			continue
		}
		parent := fd
		var opened []int
		for _, part := range parts[:len(parts)-1] {
			next, e := syscall.Openat(parent, part, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
			if e != nil {
				snapshot.Omissions = append(snapshot.Omissions, Omission{p, "parent directory unavailable or symbolic link"})
				parent = -1
				break
			}
			opened = append(opened, next)
			parent = next
		}
		if parent >= 0 {
			err = walk(parent, parts[len(parts)-1], p)
		}
		for _, handle := range opened {
			syscall.Close(handle)
		}
		if err != nil {
			return snapshot, err
		}
	}
	return snapshot, ctx.Err()
}

var snapshotCredentialAssignment = regexp.MustCompile(`(?i)["']?[a-z0-9_]*(?:password|passwd|secret|token|api_?key|session|cookie|credential|authorization|private[-_]?key)[a-z0-9_]*["']?\s*(?:=>|[:=])\s*\S`)
var snapshotPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)

func sensitiveSnapshotPath(path string) bool {
	for _, raw := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if secretsPattern.MatchString(raw) {
			return true
		}
		part := strings.ToLower(raw)
		if part == ".ssh" || part == ".aws" || part == ".kube" || part == ".docker" || part == ".git" || part == ".flatrun" || part == "sessions" || part == ".sessions" || part == "credentials" || part == "credentials.json" || part == "secrets" || part == "secrets.json" || part == "passwords" || part == "kubeconfig" || part == "auth.json" || part == ".npmrc" || part == ".pypirc" || part == ".netrc" || part == ".git-credentials" || part == "id_rsa" || part == "id_ed25519" || strings.HasPrefix(part, ".env") || strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") {
			return true
		}
	}
	return false
}

func snapshotContainsCredentials(ctx context.Context, file *os.File, size int64) (bool, error) {
	reader := io.LimitReader(file, size+1)
	chunk := make([]byte, 32768)
	var tail []byte
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := reader.Read(chunk)
		data := append(tail, chunk[:n]...)
		if secretsPattern.Match(data) || snapshotCredentialAssignment.Match(data) || snapshotPrivateKey.Match(data) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		start := max(0, len(data)-512)
		tail = append([]byte(nil), data[start:]...)
	}
}
func openDirectory(root string) (int, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return -1, fmt.Errorf("absolute clean root required")
	}
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(root, "/"), "/") {
		if part == "" {
			continue
		}
		next, e := syscall.Openat(fd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		syscall.Close(fd)
		if e != nil {
			return -1, e
		}
		fd = next
	}
	return fd, nil
}
