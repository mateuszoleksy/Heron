package tui

import (
	"fmt"
	"time"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const (
	DirOut  = "→" // local pod initiated (talks to remote:port)
	DirIn   = "←" // remote talks to local pod's port
	histLen = 60  // ticks of history kept per row
)

// RowKey collapses ephemeral client ports so one logical conversation is one row.
type RowKey struct {
	Namespace string
	Pod       string
	Dir       string
	PeerKind  heronv1.EndpointKind
	PeerNs    string
	Peer      string
	Port      uint32
	Proto     uint32
}

func (k RowKey) String() string {
	return fmt.Sprintf("%s/%s%s%d:%s/%s:%d/%d", k.Namespace, k.Pod, k.Dir, k.PeerKind, k.PeerNs, k.Peer, k.Port, k.Proto)
}

// sample is what one row did during one tick.
type sample struct {
	tx, rx                      uint64
	retrans, segs               uint32
	rstSent, rstRecv            uint32
	connects, refused, timeouts uint32
	connNs                      uint64

	// DNS lookups made over this conversation.
	dnsQueries, dnsFail, dnsTimeouts uint32
	dnsNX                            uint32 // excluding expected search-path misses
}

func (s *sample) addFlow(f *heronv1.Flow) {
	s.tx += f.TxBytes
	s.rx += f.RxBytes
	s.retrans += f.Retransmits
	s.segs += f.DataSegsOut
	s.rstSent += f.ResetsSent
	s.rstRecv += f.ResetsReceived
	s.connects += f.Connects
	s.refused += f.ConnectRefused
	s.timeouts += f.ConnectTimeouts
	s.connNs += f.ConnectLatencyNsSum
	for _, d := range f.Dns {
		s.dnsQueries += d.Queries
		s.dnsFail += d.Servfail + d.OtherErrors
		s.dnsTimeouts += d.Timeouts
		if !d.SearchMiss {
			s.dnsNX += d.Nxdomain
		}
	}
}

func (s *sample) add(o sample) {
	s.tx += o.tx
	s.rx += o.rx
	s.retrans += o.retrans
	s.segs += o.segs
	s.rstSent += o.rstSent
	s.rstRecv += o.rstRecv
	s.connects += o.connects
	s.refused += o.refused
	s.timeouts += o.timeouts
	s.connNs += o.connNs
	s.dnsQueries += o.dnsQueries
	s.dnsFail += o.dnsFail
	s.dnsTimeouts += o.dnsTimeouts
	s.dnsNX += o.dnsNX
}

type Row struct {
	RowKey
	TxRate, RxRate   float64 // bytes/s over the last tick
	TxTotal, RxTotal uint64
	SrttUs           uint32 // latest known smoothed RTT
	FirstSeen        time.Time
	LastSeen         time.Time
	Hist             []sample // one per tick, oldest first
	Health           Health

	cur     sample
	srttCur uint32
}

// window sums the last n ticks.
func (r *Row) window(n int) sample {
	var w sample
	for i := max(0, len(r.Hist)-n); i < len(r.Hist); i++ {
		w.add(r.Hist[i])
	}
	return w
}

func (r *Row) series(f func(sample) uint64) []float64 {
	out := make([]float64, len(r.Hist))
	for i, s := range r.Hist {
		out[i] = float64(f(s))
	}
	return out
}

func sampleTotal(s sample) uint64 { return s.tx + s.rx }
func sampleTx(s sample) uint64    { return s.tx }
func sampleRx(s sample) uint64    { return s.rx }

// Aggregator turns per-node flow deltas into per-conversation rows with
// rates, short history and health.
type Aggregator struct {
	rows     map[RowKey]*Row
	dns      map[DNSKey]*DNSRow
	lastTick time.Time
	ttl      time.Duration
}

func NewAggregator(ttl time.Duration) *Aggregator {
	return &Aggregator{rows: map[RowKey]*Row{}, dns: map[DNSKey]*DNSRow{}, ttl: ttl}
}

func (a *Aggregator) addDNS(k RowKey, d *heronv1.DNSStat, now time.Time) {
	dk := DNSKey{
		Namespace: k.Namespace, Pod: k.Pod,
		ServerKind: k.PeerKind, ServerNs: k.PeerNs, Server: k.Peer,
		Name: d.Name, QType: d.Qtype,
	}
	r := a.dns[dk]
	if r == nil {
		r = &DNSRow{DNSKey: dk, SearchMiss: d.SearchMiss, FirstSeen: now}
		a.dns[dk] = r
	}
	r.cur.add(dnsFromStat(d))
	r.LastSeen = now
}

func (a *Aggregator) DNSRows() []*DNSRow {
	out := make([]*DNSRow, 0, len(a.dns))
	for _, r := range a.dns {
		out = append(out, r)
	}
	return out
}

func (a *Aggregator) Add(b *heronv1.FlowBatch, now time.Time) {
	for _, f := range b.Flows {
		k := keyFor(f)
		r := a.rows[k]
		if r == nil {
			r = &Row{RowKey: k, FirstSeen: now}
			a.rows[k] = r
		}
		r.cur.addFlow(f)
		for _, d := range f.Dns {
			a.addDNS(k, d, now)
		}
		r.TxTotal += f.TxBytes
		r.RxTotal += f.RxBytes
		if f.SrttUs > r.srttCur {
			r.srttCur = f.SrttUs
		}
		r.LastSeen = now
	}
}

// Tick closes the current interval: rates, history, health, expiry.
func (a *Aggregator) Tick(now time.Time) {
	if a.lastTick.IsZero() {
		a.lastTick = now
		return
	}
	secs := now.Sub(a.lastTick).Seconds()
	a.lastTick = now
	if secs <= 0 {
		return
	}
	for k, r := range a.rows {
		if now.Sub(r.LastSeen) > a.ttl {
			delete(a.rows, k)
			continue
		}
		r.TxRate = float64(r.cur.tx) / secs
		r.RxRate = float64(r.cur.rx) / secs
		r.Hist = append(r.Hist, r.cur)
		if len(r.Hist) > histLen {
			r.Hist = r.Hist[len(r.Hist)-histLen:]
		}
		r.cur = sample{}
		if r.srttCur > 0 {
			r.SrttUs, r.srttCur = r.srttCur, 0
		}
		r.Health = assess(r.window(healthWindow), r.SrttUs, r.PeerKind)
	}
	for k, r := range a.dns {
		if now.Sub(r.LastSeen) > a.ttl {
			delete(a.dns, k)
			continue
		}
		r.Hist = append(r.Hist, r.cur)
		if len(r.Hist) > histLen {
			r.Hist = r.Hist[len(r.Hist)-histLen:]
		}
		// Lookups are sparse; a 10s average reads better than the last tick.
		n := min(len(r.Hist), healthWindow)
		r.QRate = float64(r.window(n).queries) / (float64(n) * secs)
		r.cur = dnsSample{}
		r.Health = assessDNS(r.window(healthWindow), r.SearchMiss, r.ServerKind)
	}
}

func (a *Aggregator) Rows() []*Row {
	out := make([]*Row, 0, len(a.rows))
	for _, r := range a.rows {
		out = append(out, r)
	}
	return out
}

func keyFor(f *heronv1.Flow) RowKey {
	l, r := f.GetLocal(), f.GetRemote()
	k := RowKey{
		Namespace: l.GetNamespace(),
		Pod:       l.GetName(),
		PeerKind:  r.GetKind(),
		PeerNs:    r.GetNamespace(),
		Peer:      r.GetName(),
		Proto:     f.Protocol,
	}
	if k.Pod == "" {
		k.Pod = l.GetIp()
	}
	if k.Peer == "" {
		k.Peer = r.GetIp()
	}
	k.Dir, k.Port = classify(l.GetPort(), r.GetPort(), r.GetKind())
	return k
}

// classify guesses who is the server: the side with the lower port. Traffic to
// a Service VIP is always outbound since nothing listens on a ClusterIP.
func classify(localPort, remotePort uint32, peer heronv1.EndpointKind) (string, uint32) {
	switch {
	case peer == heronv1.EndpointKind_ENDPOINT_KIND_SERVICE:
		return DirOut, remotePort
	case localPort < remotePort:
		return DirIn, localPort
	default:
		return DirOut, remotePort
	}
}
