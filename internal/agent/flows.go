package agent

import (
	"net/netip"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

// snapshot is the userspace copy of one flow_stats map entry.
type snapshot struct {
	// Counters owned by the map entry: they restart from zero if the entry is
	// evicted and recreated.
	TxBytes, RxBytes, TxPackets, RxPackets uint64
	ConnectNs                              uint64
	Connects, Refused, RstSent, RstRecv    uint32

	// Per-socket cumulative values copied from bpf_tcp_sock(): they cover the
	// socket's whole life, including time before Heron saw it.
	Retrans, SegsOut, SegsIn, DataSegsOut uint32

	SrttUs uint32 // gauge
}

// delta is what happened during one interval.
type delta struct {
	TxBytes, RxBytes, TxPackets, RxPackets uint64
	ConnectNs                              uint64
	Connects, Refused, RstSent, RstRecv    uint32
	Retrans, SegsOut, SegsIn, DataSegsOut  uint32
	Timeouts                               uint32
}

func (d delta) zero() bool { return d == delta{} }

// entryDelta: a counter that went backwards means the map entry was recreated,
// so everything it holds is new.
func entryDelta[T uint32 | uint64](cur, prev T) T {
	if cur < prev {
		return cur
	}
	return cur - prev
}

// socketDelta: socket counters never reset, so going backwards is a race
// between CPUs and counts as no change.
func socketDelta(cur, prev uint32) uint32 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

// diff computes the interval delta. On the first observation of a flow the
// per-socket counters only establish a baseline, otherwise a long-lived
// connection would report its lifetime retransmits as a sudden burst.
func diff(cur, prev snapshot, seenBefore bool) delta {
	d := delta{
		TxBytes:   entryDelta(cur.TxBytes, prev.TxBytes),
		RxBytes:   entryDelta(cur.RxBytes, prev.RxBytes),
		TxPackets: entryDelta(cur.TxPackets, prev.TxPackets),
		RxPackets: entryDelta(cur.RxPackets, prev.RxPackets),
		ConnectNs: entryDelta(cur.ConnectNs, prev.ConnectNs),
		Connects:  entryDelta(cur.Connects, prev.Connects),
		Refused:   entryDelta(cur.Refused, prev.Refused),
		RstSent:   entryDelta(cur.RstSent, prev.RstSent),
		RstRecv:   entryDelta(cur.RstRecv, prev.RstRecv),
	}
	if seenBefore {
		d.Retrans = socketDelta(cur.Retrans, prev.Retrans)
		d.SegsOut = socketDelta(cur.SegsOut, prev.SegsOut)
		d.SegsIn = socketDelta(cur.SegsIn, prev.SegsIn)
		d.DataSegsOut = socketDelta(cur.DataSegsOut, prev.DataSegsOut)
	}
	return d
}

func addrString(b [16]byte) string {
	return netip.AddrFrom16(b).Unmap().String()
}

// flowKey mirrors the BPF flow_key without the generated layout marker, so the
// conversion logic is testable on any OS.
type flowKey struct {
	CgroupID   uint64
	LocalAddr  [16]byte
	RemoteAddr [16]byte
	LocalPort  uint16
	RemotePort uint16
	Proto      uint8
}

const protoTCP = 6

func toFlow(k flowKey, d delta, srttUs uint32, podUID string) *heronv1.Flow {
	txPkts, rxPkts := d.TxPackets, d.RxPackets
	// TSO/GRO make one skb carry many segments; the socket's segment counters
	// are the real wire packet counts for TCP.
	if k.Proto == protoTCP && (d.SegsOut > 0 || d.SegsIn > 0) {
		txPkts, rxPkts = uint64(d.SegsOut), uint64(d.SegsIn)
	}
	return &heronv1.Flow{
		Local: &heronv1.Endpoint{
			Ip:     addrString(k.LocalAddr),
			Port:   uint32(k.LocalPort),
			PodUid: podUID,
		},
		Remote: &heronv1.Endpoint{
			Ip:   addrString(k.RemoteAddr),
			Port: uint32(k.RemotePort),
		},
		Protocol:            uint32(k.Proto),
		TxBytes:             d.TxBytes,
		RxBytes:             d.RxBytes,
		TxPackets:           txPkts,
		RxPackets:           rxPkts,
		Retransmits:         d.Retrans,
		DataSegsOut:         d.DataSegsOut,
		ResetsSent:          d.RstSent,
		ResetsReceived:      d.RstRecv,
		Connects:            d.Connects,
		ConnectLatencyNsSum: d.ConnectNs,
		ConnectRefused:      d.Refused,
		ConnectTimeouts:     d.Timeouts,
		SrttUs:              srttUs,
	}
}
