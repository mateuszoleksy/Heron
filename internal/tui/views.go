package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

type viewKind int

const (
	viewFlows viewKind = iota
	viewServices
	viewProblems
	viewDNS
)

func (v viewKind) String() string {
	switch v {
	case viewServices:
		return "services"
	case viewProblems:
		return "problems"
	case viewDNS:
		return "dns"
	}
	return "flows"
}

type focusKind int

const (
	focusNone focusKind = iota
	focusPod
	focusSvc
)

type focus struct {
	kind     focusKind
	ns, name string
}

func (f focus) String() string {
	switch f.kind {
	case focusPod:
		return "pod/" + f.ns + "/" + f.name
	case focusSvc:
		return "svc/" + f.ns + "/" + f.name
	}
	return ""
}

const trendWidth = 12

var flowColumns = []column{
	{width: 1},
	{title: "NAMESPACE", width: 12, minTerm: 110},
	{title: "POD", flex: 5},
	{title: "", width: 1},
	{title: "PEER", flex: 6},
	{title: "KIND", width: 4, minTerm: 130},
	{title: "PORT", width: 5, right: true},
	{title: "PROTO", width: 5, minTerm: 145},
	{title: "TX/s", width: 9, right: true},
	{title: "RX/s", width: 9, right: true},
	{title: "TREND", width: trendWidth, color: cWater, minTerm: 100},
	{title: "RTT", width: 6, right: true},
	{title: "RETR", width: 5, right: true},
	{title: "RST", width: 4, right: true, minTerm: 120},
	{title: "AGE", width: 4, right: true, minTerm: 155},
}

var serviceColumns = []column{
	{width: 1},
	{title: "NAMESPACE", width: 12, minTerm: 100},
	{title: "SERVICE", flex: 1},
	{title: "PORTS", width: 11, minTerm: 120},
	{title: "CLIENTS", width: 7, right: true},
	{title: "BACKENDS", width: 8, right: true},
	{title: "TX/s", width: 9, right: true},
	{title: "RX/s", width: 9, right: true},
	{title: "TREND", width: trendWidth, color: cWater, minTerm: 100},
	{title: "CONN", width: 6, right: true},
	{title: "RETR", width: 5, right: true},
	{title: "RST", width: 4, right: true, minTerm: 115},
}

// ---- flows ---------------------------------------------------------------

func peerLabel(r *Row) string {
	switch r.PeerKind {
	case heronv1.EndpointKind_ENDPOINT_KIND_SERVICE:
		if r.PeerNs != r.Namespace {
			return "svc/" + r.PeerNs + "/" + r.Peer
		}
		return "svc/" + r.Peer
	case heronv1.EndpointKind_ENDPOINT_KIND_NODE:
		return "node/" + r.Peer
	case heronv1.EndpointKind_ENDPOINT_KIND_POD:
		if r.PeerNs != "" && r.PeerNs != r.Namespace {
			return r.PeerNs + "/" + r.Peer
		}
	}
	return r.Peer
}

func kindLabel(k heronv1.EndpointKind) string {
	switch k {
	case heronv1.EndpointKind_ENDPOINT_KIND_POD:
		return "pod"
	case heronv1.EndpointKind_ENDPOINT_KIND_SERVICE:
		return "svc"
	case heronv1.EndpointKind_ENDPOINT_KIND_NODE:
		return "node"
	case heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL:
		return "ext"
	}
	return "?"
}

func protoLabel(p uint32) string {
	switch p {
	case 6:
		return "TCP"
	case 17:
		return "UDP"
	case 1, 58:
		return "ICMP"
	}
	return fmt.Sprint(p)
}

func rttLabel(us uint32) string {
	return humanDur(time.Duration(us) * time.Microsecond)
}

func flowTableRow(r *Row, now time.Time) tableRow {
	return tableRow{
		key:   r.RowKey.String(),
		level: r.Health.Level,
		cells: []string{
			"", r.Namespace, r.Pod, r.Dir, peerLabel(r), kindLabel(r.PeerKind),
			fmt.Sprint(r.Port), protoLabel(r.Proto),
			humanRate(r.TxRate), humanRate(r.RxRate),
			sparkline(r.series(sampleTotal), trendWidth),
			rttLabel(r.SrttUs), humanPct(r.Health.RetransPct), countOrDash(r.Health.Resets),
			humanAge(now.Sub(r.FirstSeen)),
		},
	}
}

func rowText(r *Row) string {
	return strings.Join([]string{r.Namespace, r.Pod, peerLabel(r), kindLabel(r.PeerKind), protoLabel(r.Proto), fmt.Sprint(r.Port)}, " ")
}

// ---- services ------------------------------------------------------------

type svcRow struct {
	Ns, Name       string
	Info           *heronv1.ServiceInfo // nil if the hub hasn't reported it
	Clients        map[string]bool
	TxRate, RxRate float64
	Trend          []float64
	Health         Health
	SrttUs         uint32
	Idle           bool
}

func (s *svcRow) key() string { return "svc:" + s.Ns + "/" + s.Name }

func (s *svcRow) backendsLabel() string {
	if s.Info == nil {
		return "?"
	}
	ready := 0
	for _, b := range s.Info.Backends {
		if b.Ready {
			ready++
		}
	}
	return fmt.Sprintf("%d/%d", ready, len(s.Info.Backends))
}

func (s *svcRow) portsLabel() string {
	if s.Info == nil {
		return ""
	}
	var p []string
	for _, port := range s.Info.Ports {
		p = append(p, fmt.Sprint(port))
	}
	return strings.Join(p, ",")
}

// buildServices groups client-side rows by the Service they call, and adds
// catalog services nobody is talking to.
func buildServices(rows []*Row, catalog map[string]*heronv1.ServiceInfo) []*svcRow {
	byKey := map[string]*svcRow{}
	windows := map[string]*sample{}
	get := func(ns, name string) *svcRow {
		k := ns + "/" + name
		s := byKey[k]
		if s == nil {
			s = &svcRow{Ns: ns, Name: name, Info: catalog[k], Clients: map[string]bool{}, Trend: make([]float64, histLen)}
			byKey[k] = s
			windows[k] = &sample{}
		}
		return s
	}
	for _, r := range rows {
		if r.PeerKind != heronv1.EndpointKind_ENDPOINT_KIND_SERVICE {
			continue
		}
		s := get(r.PeerNs, r.Peer)
		s.Clients[r.Namespace+"/"+r.Pod] = true
		s.TxRate += r.TxRate
		s.RxRate += r.RxRate
		s.SrttUs = max(s.SrttUs, r.SrttUs)
		windows[r.PeerNs+"/"+r.Peer].add(r.window(healthWindow))
		// Histories are tick-aligned at their ends.
		for i, v := range r.series(sampleTotal) {
			s.Trend[histLen-len(r.Hist)+i] += v
		}
	}
	for k, s := range byKey {
		s.Health = assess(*windows[k], s.SrttUs, heronv1.EndpointKind_ENDPOINT_KIND_SERVICE)
	}
	for k, info := range catalog {
		if _, ok := byKey[k]; !ok {
			byKey[k] = &svcRow{Ns: info.Namespace, Name: info.Name, Info: info, Clients: map[string]bool{}, Idle: true, Health: Health{RetransPct: -1}}
		}
	}
	out := make([]*svcRow, 0, len(byKey))
	for _, s := range byKey {
		out = append(out, s)
	}
	return out
}

func svcTableRow(s *svcRow) tableRow {
	return tableRow{
		key:   s.key(),
		level: s.Health.Level,
		dim:   s.Idle,
		cells: []string{
			"", s.Ns, s.Name, s.portsLabel(),
			fmt.Sprint(len(s.Clients)), s.backendsLabel(),
			humanRate(s.TxRate), humanRate(s.RxRate),
			sparkline(s.Trend, trendWidth),
			humanDur(s.Health.ConnAvg), humanPct(s.Health.RetransPct), countOrDash(s.Health.Resets),
		},
	}
}

// ---- sorting -------------------------------------------------------------

type sortField int

const (
	sortTx sortField = iota
	sortRx
	sortName
	sortHealth
)

var sortTitles = map[sortField]string{sortTx: "TX/s", sortRx: "RX/s", sortHealth: ""}

// Rate sorts use the average over the health window rather than the last
// tick, so the order only changes when traffic really changes. Ties fall back
// to the name so equal rows never swap.
func avgRate(r *Row, f func(sample) uint64) float64 {
	n := min(len(r.Hist), healthWindow)
	if n == 0 {
		return 0
	}
	var sum uint64
	for _, s := range r.Hist[len(r.Hist)-n:] {
		sum += f(s)
	}
	return float64(sum) / float64(n)
}

func rowName(r *Row) string {
	return r.Namespace + "/" + r.Pod + "/" + r.Peer + "/" + fmt.Sprint(r.Port)
}

func sortRows(rows []*Row, by sortField, asc bool) {
	key := func(r *Row) float64 {
		switch by {
		case sortRx:
			return avgRate(r, sampleRx)
		case sortHealth:
			return r.Health.Score
		default:
			return avgRate(r, sampleTx)
		}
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
		// Name order: A→Z by default, Z→A when reversed.
		if by == sortName && asc {
			return rowName(a) > rowName(b)
		}
		return rowName(a) < rowName(b)
	})
}

func sortServices(rows []*svcRow, by sortField, asc bool) {
	key := func(s *svcRow) float64 {
		switch by {
		case sortRx:
			return s.RxRate
		case sortHealth:
			return s.Health.Score
		default:
			return s.TxRate + s.RxRate
		}
	}
	name := func(s *svcRow) string { return s.Ns + "/" + s.Name }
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
