package agent

import (
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const (
	dnsTimeout       = 5 * time.Second
	maxPendingDNS    = 50000 // outstanding queries tracked per node
	maxNamesPerFlow  = 64    // cardinality cap; the rest goes to dnsOverflow
	dnsOverflow      = "(other)"
	dnsBucketsLength = 6
)

// Upper bounds of the latency buckets; the last bucket is open-ended.
var dnsBucketBounds = []time.Duration{
	time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond,
	100 * time.Millisecond, 500 * time.Millisecond,
}

func dnsBucket(d time.Duration) int {
	for i, b := range dnsBucketBounds {
		if d <= b {
			return i
		}
	}
	return len(dnsBucketBounds)
}

// dnsEvent is one captured DNS message, from the client's point of view.
type dnsEvent struct {
	key    flowKey
	tsNs   uint64 // CLOCK_MONOTONIC, same clock as the flow map
	egress bool   // query leaving the pod (vs. response arriving)
	data   []byte // DNS message, possibly truncated after the question
}

type pendingDNS struct {
	key flowKey
	id  uint16
}

type dnsQuery struct {
	tsNs  uint64
	name  string
	qtype string
}

type nameType struct{ name, qtype string }

// dnsTracker matches queries to responses and aggregates per flow and name.
// handle is called from the ring buffer reader, flush from the poller.
type dnsTracker struct {
	mu      sync.Mutex
	pending map[pendingDNS]dnsQuery
	stats   map[flowKey]map[nameType]*heronv1.DNSStat
}

func newDNSTracker() *dnsTracker {
	return &dnsTracker{
		pending: map[pendingDNS]dnsQuery{},
		stats:   map[flowKey]map[nameType]*heronv1.DNSStat{},
	}
}

func (t *dnsTracker) stat(k flowKey, name, qtype string) *heronv1.DNSStat {
	byName := t.stats[k]
	if byName == nil {
		byName = map[nameType]*heronv1.DNSStat{}
		t.stats[k] = byName
	}
	nt := nameType{name, qtype}
	if s := byName[nt]; s != nil {
		return s
	}
	if len(byName) >= maxNamesPerFlow {
		nt = nameType{dnsOverflow, ""}
		if s := byName[nt]; s != nil {
			return s
		}
	}
	s := &heronv1.DNSStat{
		Name: nt.name, Qtype: nt.qtype,
		LatencyBuckets: make([]uint32, dnsBucketsLength),
		SearchMiss:     isSearchExpansion(nt.name),
	}
	byName[nt] = s
	return s
}

// handle records one captured message. Malformed messages are ignored.
func (t *dnsTracker) handle(ev dnsEvent) {
	var p dnsmessage.Parser
	h, err := p.Start(ev.data)
	if err != nil {
		return
	}
	q, err := p.Question()
	if err != nil {
		return
	}
	name := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
	qtype := strings.TrimPrefix(q.Type.String(), "Type")
	pk := pendingDNS{ev.key, h.ID}

	t.mu.Lock()
	defer t.mu.Unlock()

	if !h.Response {
		if !ev.egress {
			return // a query arriving at us: we are the server, not tracked
		}
		t.stat(ev.key, name, qtype).Queries++
		if len(t.pending) < maxPendingDNS {
			t.pending[pk] = dnsQuery{ev.tsNs, name, qtype}
		}
		return
	}
	if ev.egress {
		return // a response we send: we are the server
	}
	q0, ok := t.pending[pk]
	if !ok {
		return // query not seen (e.g. sent before the agent started)
	}
	delete(t.pending, pk)

	s := t.stat(ev.key, q0.name, q0.qtype)
	switch h.RCode {
	case dnsmessage.RCodeSuccess:
		s.Noerror++
	case dnsmessage.RCodeNameError:
		s.Nxdomain++
	case dnsmessage.RCodeServerFailure:
		s.Servfail++
	default:
		s.OtherErrors++
	}
	if ev.tsNs > q0.tsNs {
		lat := ev.tsNs - q0.tsNs
		s.LatencyNsSum += lat
		s.LatencyNsMax = max(s.LatencyNsMax, lat)
		s.LatencyBuckets[dnsBucket(time.Duration(lat))]++
	}
}

// flush expires unanswered queries as timeouts and returns this interval's
// stats per flow, resetting them.
func (t *dnsTracker) flush(nowNs uint64) map[flowKey][]*heronv1.DNSStat {
	t.mu.Lock()
	defer t.mu.Unlock()
	for pk, q := range t.pending {
		if nowNs > q.tsNs && nowNs-q.tsNs > uint64(dnsTimeout) {
			t.stat(pk.key, q.name, q.qtype).Timeouts++
			delete(t.pending, pk)
		}
	}
	out := make(map[flowKey][]*heronv1.DNSStat, len(t.stats))
	for k, byName := range t.stats {
		for _, s := range byName {
			out[k] = append(out[k], s)
		}
	}
	t.stats = map[flowKey]map[nameType]*heronv1.DNSStat{}
	return out
}

// isSearchExpansion reports whether a name looks like the resolver trying a
// resolv.conf search domain on a name that already has dots, e.g.
// api.example.com.shop.svc.cluster.local. Those NXDOMAINs are expected with
// Kubernetes' default ndots:5; an NXDOMAIN for cart.shop.svc.cluster.local
// (a Service that doesn't exist) is not.
func isSearchExpansion(name string) bool {
	if rest, ok := strings.CutSuffix(name, ".svc.cluster.local"); ok {
		// rest is "<name>.<namespace>" or "<name>"
		if i := strings.LastIndexByte(rest, '.'); i >= 0 {
			rest = rest[:i]
		}
		return strings.Contains(rest, ".")
	}
	if rest, ok := strings.CutSuffix(name, ".cluster.local"); ok {
		return strings.Contains(rest, ".") && !strings.HasSuffix(rest, ".svc")
	}
	return false
}
