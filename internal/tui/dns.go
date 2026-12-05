package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

// DNSKey is one name looked up by one pod through one server.
type DNSKey struct {
	Namespace, Pod   string
	ServerKind       heronv1.EndpointKind
	ServerNs, Server string
	Name, QType      string
}

func (k DNSKey) String() string {
	return fmt.Sprintf("dns:%s/%s>%d:%s/%s?%s/%s", k.Namespace, k.Pod, k.ServerKind, k.ServerNs, k.Server, k.Name, k.QType)
}

const dnsBuckets = 6

var dnsBucketLabels = [dnsBuckets]string{"≤1ms", "≤5ms", "≤20ms", "≤100ms", "≤500ms", ">500ms"}
var dnsBucketBounds = [dnsBuckets - 1]time.Duration{
	time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond, 500 * time.Millisecond,
}

// dnsSample is one tick of lookups for one DNSKey.
type dnsSample struct {
	queries, noerror, nx, servfail, other, timeouts uint32
	latSum, latMax                                  uint64
	buckets                                         [dnsBuckets]uint32
}

func dnsFromStat(d *heronv1.DNSStat) dnsSample {
	s := dnsSample{
		queries: d.Queries, noerror: d.Noerror, nx: d.Nxdomain, servfail: d.Servfail,
		other: d.OtherErrors, timeouts: d.Timeouts, latSum: d.LatencyNsSum, latMax: d.LatencyNsMax,
	}
	for i := 0; i < len(d.LatencyBuckets) && i < dnsBuckets; i++ {
		s.buckets[i] = d.LatencyBuckets[i]
	}
	return s
}

func (s *dnsSample) add(o dnsSample) {
	s.queries += o.queries
	s.noerror += o.noerror
	s.nx += o.nx
	s.servfail += o.servfail
	s.other += o.other
	s.timeouts += o.timeouts
	s.latSum += o.latSum
	s.latMax = max(s.latMax, o.latMax)
	for i := range s.buckets {
		s.buckets[i] += o.buckets[i]
	}
}

func (s dnsSample) answered() uint32 { return s.noerror + s.nx + s.servfail + s.other }

func (s dnsSample) avg() time.Duration {
	if s.answered() == 0 {
		return 0
	}
	return time.Duration(s.latSum / uint64(s.answered()))
}

// p99 returns the latency bucket holding the 99th percentile.
func (s dnsSample) p99() (label string, bound time.Duration) {
	var total uint32
	for _, b := range s.buckets {
		total += b
	}
	if total == 0 {
		return "-", 0
	}
	target := (total*99 + 99) / 100
	var cum uint32
	for i, b := range s.buckets {
		cum += b
		if cum >= target {
			if i < len(dnsBucketBounds) {
				return dnsBucketLabels[i], dnsBucketBounds[i]
			}
			return dnsBucketLabels[i], time.Duration(s.latMax)
		}
	}
	return "-", 0
}

type DNSRow struct {
	DNSKey
	SearchMiss bool
	QRate      float64
	FirstSeen  time.Time
	LastSeen   time.Time
	Hist       []dnsSample
	Health     Health

	cur dnsSample
}

func (r *DNSRow) window(n int) dnsSample {
	var w dnsSample
	for i := max(0, len(r.Hist)-n); i < len(r.Hist); i++ {
		w.add(r.Hist[i])
	}
	return w
}

func (r *DNSRow) queriesSeries() []float64 {
	out := make([]float64, len(r.Hist))
	for i, s := range r.Hist {
		out[i] = float64(s.queries)
	}
	return out
}

// assessDNS judges lookups over the recent window. An NXDOMAIN from a
// search-path expansion is expected and never a problem.
func assessDNS(w dnsSample, searchMiss bool, server heronv1.EndpointKind) Health {
	h := Health{RetransPct: -1}
	if w.servfail > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d SERVFAIL", w.servfail))
	}
	if w.other > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d dns errors", w.other))
	}
	if w.timeouts > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d dns timeouts", w.timeouts))
	}
	if w.nx > 0 && !searchMiss {
		h.raise(LevelWarn, fmt.Sprintf("%d NXDOMAIN", w.nx))
	}
	limit := 50 * time.Millisecond
	if server == heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL {
		limit = 300 * time.Millisecond
	}
	if avg := w.avg(); avg > limit {
		h.raise(LevelWarn, "dns avg "+humanDur(avg))
	}
	h.Score = float64(h.Level)*100 + float64(w.servfail+w.other+w.timeouts)*25
	if !searchMiss {
		h.Score += float64(w.nx) * 5
	}
	return h
}

// serverLabel is short on purpose: the DNS server is nearly always kube-dns.
func serverLabel(k DNSKey) string {
	switch k.ServerKind {
	case heronv1.EndpointKind_ENDPOINT_KIND_SERVICE:
		return "svc/" + k.Server
	case heronv1.EndpointKind_ENDPOINT_KIND_POD:
		return "pod/" + k.Server
	case heronv1.EndpointKind_ENDPOINT_KIND_NODE:
		return "node/" + k.Server
	}
	return k.Server
}

// ---- table ---------------------------------------------------------------

var dnsColumns = []column{
	{width: 1},
	{title: "NAMESPACE", width: 12, minTerm: 110},
	{title: "POD", flex: 4},
	{title: "NAME", flex: 6},
	{title: "TYPE", width: 5},
	{title: "SERVER", flex: 3, minTerm: 125},
	{title: "Q/s", width: 6, right: true},
	{title: "NX", width: 4, right: true},
	{title: "FAIL", width: 4, right: true},
	{title: "AVG", width: 6, right: true},
	{title: "P99", width: 7, right: true},
	{title: "TREND", width: trendWidth, color: cWater, minTerm: 100},
}

func dnsTableRow(r *DNSRow) tableRow {
	w := r.window(healthWindow)
	p99, _ := w.p99()
	nx := countOrDash(w.nx)
	if r.SearchMiss && w.nx > 0 {
		nx += "~" // expected search-path miss
	}
	return tableRow{
		key:   r.DNSKey.String(),
		level: r.Health.Level,
		dim:   r.SearchMiss && r.Health.Level == LevelOK,
		cells: []string{
			"", r.Namespace, r.Pod, r.Name, r.QType, serverLabel(r.DNSKey),
			fmt.Sprintf("%.1f", r.QRate), nx, countOrDash(w.servfail + w.other + w.timeouts),
			humanDur(w.avg()), p99, sparkline(r.queriesSeries(), trendWidth),
		},
	}
}

func dnsText(r *DNSRow) string {
	return strings.Join([]string{r.Namespace, r.Pod, r.Name, r.QType, serverLabel(r.DNSKey)}, " ")
}

func sortDNS(rows []*DNSRow, by sortField, asc bool) {
	name := func(r *DNSRow) string { return r.Namespace + "/" + r.Pod + "/" + r.Name + "/" + r.QType }
	key := func(r *DNSRow) float64 {
		if by == sortHealth {
			return r.Health.Score
		}
		return r.QRate
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if by != sortName {
			if ka, kb := key(a), key(b); ka != kb {
				if asc {
					return ka < kb
				}
				return ka > kb
			}
		}
		if by == sortName && asc {
			return name(a) > name(b)
		}
		return name(a) < name(b)
	})
}

// latencyBars renders the window's latency histogram as one line.
func latencyBars(w dnsSample, width int) string {
	var total uint32
	for _, b := range w.buckets {
		total += b
	}
	if total == 0 {
		return sMuted.Render("no answers in the last 10s")
	}
	per := max(4, (width-dnsBuckets*10)/dnsBuckets)
	var parts []string
	for i, b := range w.buckets {
		n := int(float64(b) / float64(total) * float64(per))
		if b > 0 && n == 0 {
			n = 1
		}
		parts = append(parts, sLabel.Render(fmt.Sprintf("%-6s", dnsBucketLabels[i]))+
			sWater.Render(strings.Repeat("█", n))+sMuted.Render(strings.Repeat("·", per-n)))
	}
	return strings.Join(parts, " ")
}
