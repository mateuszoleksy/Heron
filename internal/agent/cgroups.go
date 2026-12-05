package agent

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// Matches the pod UID in both cgroup drivers:
//
//	systemd:  kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1b2c..._..._.slice
//	cgroupfs: kubepods/burstable/pod1b2c...-...-...
var podUIDRe = regexp.MustCompile(`pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})`)

// Top-level cgroups that never contain pods; skipping them keeps the walk cheap.
var skipTopLevel = map[string]bool{"system.slice": true, "user.slice": true, "init.scope": true}

// podUIDFromPath returns the pod UID encoded in a cgroup path, or "".
func podUIDFromPath(path string) string {
	m := podUIDRe.FindAllStringSubmatch(path, -1)
	if len(m) == 0 {
		return ""
	}
	return strings.ReplaceAll(m[len(m)-1][1], "_", "-")
}

// ScanPodCgroups walks a cgroup v2 hierarchy and returns cgroup id -> pod UID
// for the pod cgroup and every container cgroup beneath it. On cgroup v2 the
// cgroup id the kernel reports to BPF is the inode number of the directory.
func ScanPodCgroups(root string) (map[uint64]string, error) {
	out := make(map[uint64]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil // cgroups come and go while we walk
		}
		if !d.IsDir() {
			return nil
		}
		if filepath.Dir(path) == filepath.Clean(root) && skipTopLevel[d.Name()] {
			return fs.SkipDir
		}
		uid := podUIDFromPath(path)
		if uid == "" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			out[uint64(st.Ino)] = uid
		}
		return nil
	})
	return out, err
}
