package agent

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPodUIDFromPath(t *testing.T) {
	cases := map[string]string{
		"/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1b2c3d4e_5f60_7182_93a4_b5c6d7e8f901.slice/cri-containerd-abc.scope": "1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901",
		"/sys/fs/cgroup/kubepods/besteffort/pod1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901/0123abcd":                                                              "1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901",
		"/sys/fs/cgroup/system.slice/containerd.service":                                                                                                   "",
	}
	for path, want := range cases {
		if got := podUIDFromPath(path); got != want {
			t.Errorf("podUIDFromPath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestScanPodCgroups(t *testing.T) {
	root := t.TempDir()
	pod := filepath.Join(root, "kubepods.slice", "kubepods-pod1b2c3d4e_5f60_7182_93a4_b5c6d7e8f901.slice")
	ctr := filepath.Join(pod, "cri-containerd-abc.scope")
	sys := filepath.Join(root, "system.slice", "kubepods-podffffffff_ffff_ffff_ffff_ffffffffffff.slice")
	for _, d := range []string{ctr, sys} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ScanPodCgroups(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d cgroups, want 2 (pod + container; system.slice skipped): %v", len(got), got)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(ctr, &st); err != nil {
		t.Fatal(err)
	}
	if got[uint64(st.Ino)] != "1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901" {
		t.Fatalf("container cgroup not mapped to pod UID: %v", got)
	}
}

func TestDiff(t *testing.T) {
	prev := snapshot{TxBytes: 100, RxBytes: 50, Connects: 2, Retrans: 7, DataSegsOut: 100}
	cur := snapshot{TxBytes: 150, RxBytes: 50, Connects: 3, Retrans: 9, DataSegsOut: 180}
	d := diff(cur, prev, true)
	if d.TxBytes != 50 || d.RxBytes != 0 || d.Connects != 1 || d.Retrans != 2 || d.DataSegsOut != 80 {
		t.Fatalf("diff = %+v", d)
	}

	// Map entry recreated: entry counters restart, socket counters keep going.
	recreated := snapshot{TxBytes: 10, Connects: 0, Retrans: 9, DataSegsOut: 200}
	d = diff(recreated, prev, true)
	if d.TxBytes != 10 || d.Retrans != 2 || d.DataSegsOut != 100 {
		t.Fatalf("diff after recreate = %+v", d)
	}

	// Socket counters going backwards (CPU race) count as no change.
	if d := diff(snapshot{Retrans: 5}, snapshot{Retrans: 7}, true); d.Retrans != 0 {
		t.Fatalf("backwards socket counter = %d, want 0", d.Retrans)
	}

	// First sighting of a long-lived connection: lifetime retransmits are a
	// baseline, not a burst.
	if d := diff(snapshot{TxBytes: 40, Retrans: 500, DataSegsOut: 9000}, snapshot{}, false); d.Retrans != 0 || d.DataSegsOut != 0 || d.TxBytes != 40 {
		t.Fatalf("first sighting = %+v", d)
	}
}

func TestToFlow(t *testing.T) {
	var k flowKey
	copy(k.LocalAddr[10:], []byte{0xff, 0xff, 10, 0, 0, 5})
	copy(k.RemoteAddr[10:], []byte{0xff, 0xff, 10, 96, 0, 10})
	k.LocalPort, k.RemotePort, k.Proto = 40000, 443, 6
	f := toFlow(k, delta{TxBytes: 1, TxPackets: 1, SegsOut: 4, Retrans: 1, Timeouts: 2}, 350, "uid-1")
	if f.Local.Ip != "10.0.0.5" || f.Remote.Ip != "10.96.0.10" || f.Remote.Port != 443 || f.Local.PodUid != "uid-1" {
		t.Fatalf("unexpected endpoints %+v", f)
	}
	// TCP uses the socket's segment count, not skb count (TSO/GRO).
	if f.TxPackets != 4 || f.Retransmits != 1 || f.ConnectTimeouts != 2 || f.SrttUs != 350 {
		t.Fatalf("unexpected counters %+v", f)
	}
}
