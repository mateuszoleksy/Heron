//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"golang.org/x/sys/unix"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const (
	cgroupSyncInterval = 3 * time.Second
	flowIdleTimeout    = 60 * time.Second
	connectTimeout     = 10 * time.Second // SYN without SYN-ACK or RST
)

// Collector owns the loaded BPF objects and turns map contents into FlowBatches.
type Collector struct {
	cgroupRoot string
	objs       heronObjects
	links      []link.Link

	podCgroups map[uint64]string         // cgroup id -> pod UID
	prev       map[heronFlowKey]snapshot // last cumulative values seen
}

func NewCollector(cgroupRoot string) (*Collector, error) {
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("remove memlock: %w", err)
	}
	c := &Collector{
		cgroupRoot: cgroupRoot,
		podCgroups: map[uint64]string{},
		prev:       map[heronFlowKey]snapshot{},
	}
	if err := loadHeronObjects(&c.objs, nil); err != nil {
		var verr *ebpf.VerifierError
		if errors.As(err, &verr) {
			return nil, fmt.Errorf("load bpf objects: %+v", verr)
		}
		return nil, fmt.Errorf("load bpf objects: %w", err)
	}
	for _, a := range []struct {
		prog   *ebpf.Program
		attach ebpf.AttachType
	}{
		{c.objs.HeronEgress, ebpf.AttachCGroupInetEgress},
		{c.objs.HeronIngress, ebpf.AttachCGroupInetIngress},
	} {
		l, err := link.AttachCgroup(link.CgroupOptions{Path: cgroupRoot, Attach: a.attach, Program: a.prog})
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("attach to cgroup %s: %w", cgroupRoot, err)
		}
		c.links = append(c.links, l)
	}
	return c, nil
}

func (c *Collector) Close() error {
	for _, l := range c.links {
		l.Close()
	}
	return c.objs.Close()
}

// Run polls the flow map every interval and hands a batch to publish.
func (c *Collector) Run(ctx context.Context, node string, interval time.Duration, publish func(*heronv1.FlowBatch)) error {
	if err := c.syncCgroups(); err != nil {
		slog.Warn("initial cgroup scan failed", "err", err)
	}
	syncT := time.NewTicker(cgroupSyncInterval)
	pollT := time.NewTicker(interval)
	defer syncT.Stop()
	defer pollT.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-syncT.C:
			if err := c.syncCgroups(); err != nil {
				slog.Warn("cgroup scan failed", "err", err)
			}
		case now := <-pollT.C:
			flows := c.poll()
			publish(&heronv1.FlowBatch{
				Node:              node,
				TimestampUnixNano: now.UnixNano(),
				IntervalNano:      int64(interval),
				Flows:             flows,
			})
		}
	}
}

// syncCgroups makes the pod_cgroups map match the pods currently on the node.
func (c *Collector) syncCgroups() error {
	found, err := ScanPodCgroups(c.cgroupRoot)
	if err != nil {
		return err
	}
	for id := range found {
		if _, ok := c.podCgroups[id]; !ok {
			if err := c.objs.PodCgroups.Put(id, uint8(1)); err != nil {
				slog.Warn("pod_cgroups put", "cgroup", id, "err", err)
			}
		}
	}
	for id := range c.podCgroups {
		if _, ok := found[id]; !ok {
			_ = c.objs.PodCgroups.Delete(id)
		}
	}
	c.podCgroups = found
	return nil
}

func monotonicNow() uint64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint64(ts.Nano())
}

func toKey(k heronFlowKey) flowKey {
	return flowKey{
		CgroupID:   k.CgroupId,
		LocalAddr:  k.LocalAddr,
		RemoteAddr: k.RemoteAddr,
		LocalPort:  k.LocalPort,
		RemotePort: k.RemotePort,
		Proto:      k.Proto,
	}
}

func toSnapshot(v heronFlowStats) snapshot {
	return snapshot{
		TxBytes: v.TxBytes, RxBytes: v.RxBytes, TxPackets: v.TxPackets, RxPackets: v.RxPackets,
		ConnectNs: v.ConnectNsSum, Connects: v.Connects, Refused: v.ConnectRefused,
		RstSent: v.ResetsSent, RstRecv: v.ResetsReceived,
		Retrans: v.TotalRetrans, SegsOut: v.SegsOut, SegsIn: v.SegsIn, DataSegsOut: v.DataSegsOut,
		SrttUs: v.SrttUs,
	}
}

// sweepConnects removes SYNs that never got an answer and returns them as
// timeouts per flow.
func (c *Collector) sweepConnects(now uint64) map[heronFlowKey]uint32 {
	var (
		key     heronFlowKey
		started uint64
		expired []heronFlowKey
	)
	it := c.objs.SynStart.Iterate()
	for it.Next(&key, &started) {
		if now > started && now-started > uint64(connectTimeout) {
			expired = append(expired, key)
		}
	}
	if err := it.Err(); err != nil {
		slog.Warn("iterate syn_start", "err", err)
	}
	out := make(map[heronFlowKey]uint32, len(expired))
	for _, k := range expired {
		// Only count it if we deleted it; the BPF side may have just resolved it.
		if err := c.objs.SynStart.Delete(k); err == nil {
			out[k]++
		}
	}
	return out
}

func (c *Collector) poll() []*heronv1.Flow {
	now := monotonicNow()
	timeouts := c.sweepConnects(now)
	var (
		key   heronFlowKey
		val   heronFlowStats
		flows []*heronv1.Flow
		stale []heronFlowKey
		seen  = make(map[heronFlowKey]struct{}, len(c.prev))
	)
	it := c.objs.Flows.Iterate()
	for it.Next(&key, &val) {
		cur := toSnapshot(val)
		prev, seenBefore := c.prev[key]
		d := diff(cur, prev, seenBefore)
		d.Timeouts = timeouts[key]
		delete(timeouts, key)
		c.prev[key] = cur
		seen[key] = struct{}{}

		if now > val.LastSeenNs && now-val.LastSeenNs > uint64(flowIdleTimeout) {
			stale = append(stale, key)
		}
		if d.zero() {
			continue
		}
		flows = append(flows, toFlow(toKey(key), d, cur.SrttUs, c.podCgroups[key.CgroupId]))
	}
	if err := it.Err(); err != nil {
		slog.Warn("iterate flows", "err", err)
	}
	// Timeouts for connects whose flow entry is already gone.
	for k, n := range timeouts {
		flows = append(flows, toFlow(toKey(k), delta{Timeouts: n}, 0, c.podCgroups[k.CgroupId]))
	}
	for _, k := range stale {
		_ = c.objs.Flows.Delete(k)
		delete(c.prev, k)
	}
	for k := range c.prev {
		if _, ok := seen[k]; !ok { // evicted by LRU
			delete(c.prev, k)
		}
	}
	return flows
}
