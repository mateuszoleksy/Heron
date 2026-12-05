package tui

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/kube"
)

// DemoSource emits synthetic traffic for a small shop-like app, with a few
// deliberate problems, so the UI can be developed without a cluster.
type DemoSource struct{}

const (
	kPod  = heronv1.EndpointKind_ENDPOINT_KIND_POD
	kSvc  = heronv1.EndpointKind_ENDPOINT_KIND_SERVICE
	kExt  = heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL
	kNode = heronv1.EndpointKind_ENDPOINT_KIND_NODE

	tcp = 6
	udp = 17
)

type demoEdge struct {
	ns, pod       string
	kind          heronv1.EndpointKind
	peerNs, peer  string
	lport, rport  uint32
	proto         uint32
	tx, rx        float64 // mean bytes/s
	srttUs        uint32
	retransPct    float64
	rstPerMin     float64
	connPerSec    float64
	connLatUs     float64
	refusedPerMin float64

	// Server-side rows mirror a client row so both ends agree: rx = client
	// tx * share * (1-loss), tx = client rx * share.
	mirror string // client pod
	via    string // service (or pod) the client talks to
	share  float64
	loss   float64
}

const (
	frontend = "frontend-7d9c5-x2k4p"
	cartA    = "cart-6b7f8-qq9zl"
	cartB    = "cart-6b7f8-k2p9x"
	catalogA = "catalog-55c4d-m8v2n"
	catalogB = "catalog-55c4d-p3x8w"
	checkout = "checkout-84f6b-z7d1c"
	payAPI   = "payments-api-6c9-4hjt2"
	postgres = "postgres-0"
	redis    = "redis-0"
	coredns  = "coredns-5d78c-8kq2w"
	prom     = "prometheus-0"
)

var demoEdges = []demoEdge{
	// ingress traffic into the frontend
	{ns: "shop", pod: frontend, kind: kExt, peer: "203.0.113.24", lport: 8080, rport: 51544, proto: tcp, tx: 180e3, rx: 22e3, srttUs: 28000},

	// frontend -> services, and the backends' side of it
	{ns: "shop", pod: frontend, kind: kSvc, peerNs: "shop", peer: "cart", lport: 40112, rport: 8080, proto: tcp, tx: 12e3, rx: 48e3, srttUs: 400, connPerSec: 2, connLatUs: 600},
	{ns: "shop", pod: cartA, kind: kPod, peerNs: "shop", peer: frontend, lport: 8080, rport: 40112, proto: tcp, tx: 38e3, rx: 9.5e3, srttUs: 400, mirror: frontend, via: "cart", share: 0.8, loss: 0},
	{ns: "shop", pod: cartB, kind: kPod, peerNs: "shop", peer: frontend, lport: 8080, rport: 40113, proto: tcp, tx: 10e3, rx: 2.5e3, srttUs: 450, mirror: frontend, via: "cart", share: 0.2, loss: 0},
	{ns: "shop", pod: frontend, kind: kSvc, peerNs: "shop", peer: "catalog", lport: 40220, rport: 8080, proto: tcp, tx: 8e3, rx: 310e3, srttUs: 350, connPerSec: 1, connLatUs: 500},
	{ns: "shop", pod: catalogA, kind: kPod, peerNs: "shop", peer: frontend, lport: 8080, rport: 40220, proto: tcp, tx: 250e3, rx: 6.4e3, srttUs: 350, mirror: frontend, via: "catalog", share: 0.8, loss: 0},
	{ns: "shop", pod: catalogB, kind: kPod, peerNs: "shop", peer: frontend, lport: 8080, rport: 40221, proto: tcp, tx: 60e3, rx: 1.6e3, srttUs: 380, mirror: frontend, via: "catalog", share: 0.2, loss: 0},

	// cart-A -> redis is lossy: retransmits, and redis sees ~10% less than cart sends
	{ns: "shop", pod: cartA, kind: kSvc, peerNs: "shop", peer: "redis", lport: 39010, rport: 6379, proto: tcp, tx: 6e3, rx: 4e3, srttUs: 9000, retransPct: 4.5},
	{ns: "shop", pod: cartB, kind: kSvc, peerNs: "shop", peer: "redis", lport: 39011, rport: 6379, proto: tcp, tx: 1.5e3, rx: 1e3, srttUs: 300},
	{ns: "shop", pod: redis, kind: kPod, peerNs: "shop", peer: cartA, lport: 6379, rport: 39010, proto: tcp, tx: 4e3, rx: 5.4e3, srttUs: 9000, mirror: cartA, via: "redis", share: 1, loss: 0.1},
	{ns: "shop", pod: redis, kind: kPod, peerNs: "shop", peer: cartB, lport: 6379, rport: 39011, proto: tcp, tx: 1e3, rx: 1.5e3, srttUs: 300, mirror: cartB, via: "redis", share: 1, loss: 0},

	// checkout -> payments-api keeps getting refused
	{ns: "shop", pod: checkout, kind: kSvc, peerNs: "payments", peer: "payments-api", lport: 41870, rport: 8443, proto: tcp, tx: 3e3, rx: 2e3, srttUs: 700, connPerSec: 0.5, connLatUs: 900, refusedPerMin: 18},
	{ns: "payments", pod: payAPI, kind: kPod, peerNs: "shop", peer: checkout, lport: 8443, rport: 41870, proto: tcp, tx: 2e3, rx: 3e3, srttUs: 700, mirror: checkout, via: "payments-api", share: 1, loss: 0},

	// payments-api -> postgres, and a slow-ish external API with occasional resets
	{ns: "payments", pod: payAPI, kind: kSvc, peerNs: "payments", peer: "postgres", lport: 42011, rport: 5432, proto: tcp, tx: 25e3, rx: 90e3, srttUs: 300},
	{ns: "payments", pod: postgres, kind: kPod, peerNs: "payments", peer: payAPI, lport: 5432, rport: 42011, proto: tcp, tx: 90e3, rx: 25e3, srttUs: 300, mirror: payAPI, via: "postgres", share: 1, loss: 0},
	{ns: "payments", pod: payAPI, kind: kExt, peer: "52.84.10.3", lport: 43512, rport: 443, proto: tcp, tx: 4e3, rx: 6e3, srttUs: 85000, rstPerMin: 4, connPerSec: 0.3, connLatUs: 170000},

	// monitoring
	{ns: "monitoring", pod: prom, kind: kPod, peerNs: "shop", peer: frontend, lport: 43110, rport: 9090, proto: tcp, tx: 1e3, rx: 40e3, srttUs: 500},
	{ns: "monitoring", pod: prom, kind: kNode, peer: "worker-1", lport: 43200, rport: 10250, proto: tcp, tx: 2e3, rx: 120e3, srttUs: 1100},

	// DNS
	{ns: "kube-system", pod: coredns, kind: kExt, peer: "1.1.1.1", lport: 53312, rport: 53, proto: udp, tx: 1.5e3, rx: 3e3},
	{ns: "shop", pod: frontend, kind: kSvc, peerNs: "kube-system", peer: "kube-dns", lport: 50000, rport: 53, proto: udp, tx: 200, rx: 400},
	{ns: "shop", pod: cartA, kind: kSvc, peerNs: "kube-system", peer: "kube-dns", lport: 50001, rport: 53, proto: udp, tx: 150, rx: 300},
	{ns: "shop", pod: checkout, kind: kSvc, peerNs: "kube-system", peer: "kube-dns", lport: 50002, rport: 53, proto: udp, tx: 120, rx: 240},
	{ns: "payments", pod: payAPI, kind: kSvc, peerNs: "kube-system", peer: "kube-dns", lport: 50003, rport: 53, proto: udp, tx: 180, rx: 360},
}

func backend(pod, node string, ready bool) *heronv1.Backend {
	return &heronv1.Backend{Pod: pod, Node: node, Ready: ready}
}

var demoServices = []*heronv1.ServiceInfo{
	{Namespace: "shop", Name: "frontend", ClusterIps: []string{"10.96.12.4"}, Ports: []uint32{80}, Backends: []*heronv1.Backend{backend(frontend, "worker-1", true)}},
	{Namespace: "shop", Name: "cart", ClusterIps: []string{"10.96.12.10"}, Ports: []uint32{8080}, Backends: []*heronv1.Backend{
		backend(cartA, "worker-1", true), backend(cartB, "worker-2", true), backend("cart-6b7f8-w4m1s", "worker-3", false)}},
	{Namespace: "shop", Name: "catalog", ClusterIps: []string{"10.96.12.11"}, Ports: []uint32{8080}, Backends: []*heronv1.Backend{
		backend(catalogA, "worker-2", true), backend(catalogB, "worker-3", true)}},
	{Namespace: "shop", Name: "redis", ClusterIps: []string{"10.96.12.20"}, Ports: []uint32{6379}, Backends: []*heronv1.Backend{backend(redis, "worker-3", true)}},
	{Namespace: "shop", Name: "checkout", ClusterIps: []string{"10.96.12.12"}, Ports: []uint32{8080}, Backends: []*heronv1.Backend{backend(checkout, "worker-1", true)}},
	{Namespace: "payments", Name: "payments-api", ClusterIps: []string{"10.96.40.2"}, Ports: []uint32{8443}, Backends: []*heronv1.Backend{backend(payAPI, "worker-2", true)}},
	{Namespace: "payments", Name: "postgres", ClusterIps: []string{"10.96.40.9"}, Ports: []uint32{5432}, Backends: []*heronv1.Backend{backend(postgres, "worker-2", true)}},
	{Namespace: "kube-system", Name: "kube-dns", ClusterIps: []string{"10.96.0.10"}, Ports: []uint32{53, 9153}, Backends: []*heronv1.Backend{backend(coredns, "worker-1", true)}},
	{Namespace: "monitoring", Name: "prometheus", ClusterIps: []string{"10.96.50.1"}, Ports: []uint32{9090}, Backends: []*heronv1.Backend{backend(prom, "worker-3", true)}},
}

func (DemoSource) Run(ctx context.Context, sink Sink) {
	sink.Status(Status{Connected: true, Message: "synthetic data", Agents: 3, AgentsAll: 3})
	sink.Services(demoServices)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	phase := 0.0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			phase += 0.15
			b := &heronv1.FlowBatch{Node: "demo", TimestampUnixNano: now.UnixNano(), IntervalNano: int64(time.Second)}
			b.Flows = demoBatch(phase)
			sink.Batch(b)
		}
	}
}

// demoBatch produces one tick of flows; mirrored server-side rows are derived
// from their client rows so both ends of a conversation agree.
func demoBatch(phase float64) []*heronv1.Flow {
	clients := map[string]*heronv1.Flow{}
	var flows []*heronv1.Flow
	for _, e := range demoEdges {
		if e.mirror != "" {
			continue
		}
		f := demoFlow(e, phase)
		clients[e.pod+"→"+e.peer] = f
		flows = append(flows, f)
	}
	for _, e := range demoEdges {
		if e.mirror == "" {
			continue
		}
		f := demoFlow(e, phase)
		if c := clients[e.mirror+"→"+e.via]; c != nil {
			f.RxBytes = uint64(float64(c.TxBytes) * e.share * (1 - e.loss))
			f.TxBytes = uint64(float64(c.RxBytes) * e.share)
			f.DataSegsOut = uint32(f.TxBytes/1200) + 1
		}
		flows = append(flows, f)
	}
	for _, f := range flows {
		if f.Protocol == udp && f.Remote.Port == 53 {
			f.Dns = demoLookups(f.Local.Name)
		}
	}
	return flows
}

type demoLookup struct {
	name, qtype           string
	qps                   float64
	latMs                 float64
	nx, servfail, timeout float64 // probability per query
	searchMiss            bool    // expected ndots:5 expansion
}

// What each demo pod resolves. payments-api shows the usual ndots:5 search
// expansions (expected NXDOMAIN), one lookup for a Service that doesn't exist
// (real NXDOMAIN), and coredns has a flaky upstream.
var demoDNSLookups = map[string][]demoLookup{
	frontend: {
		{name: "cart.shop.svc.cluster.local", qtype: "A", qps: 2, latMs: 0.4},
		{name: "catalog.shop.svc.cluster.local", qtype: "A", qps: 1.5, latMs: 0.5},
		{name: "catalog.shop.svc.cluster.local", qtype: "AAAA", qps: 1.5, latMs: 0.5},
	},
	cartA:    {{name: "redis.shop.svc.cluster.local", qtype: "A", qps: 1, latMs: 0.3}},
	checkout: {{name: "payments-api.payments.svc.cluster.local", qtype: "A", qps: 0.5, latMs: 0.6}},
	payAPI: {
		{name: "postgres.payments.svc.cluster.local", qtype: "A", qps: 0.5, latMs: 0.4},
		{name: "api.stripe.com.payments.svc.cluster.local", qtype: "A", qps: 0.3, latMs: 0.4, nx: 1, searchMiss: true},
		{name: "api.stripe.com.svc.cluster.local", qtype: "A", qps: 0.3, latMs: 0.4, nx: 1, searchMiss: true},
		{name: "api.stripe.com.cluster.local", qtype: "A", qps: 0.3, latMs: 0.4, nx: 1, searchMiss: true},
		{name: "api.stripe.com", qtype: "A", qps: 0.3, latMs: 24},
		{name: "payments-db.payments.svc.cluster.local", qtype: "A", qps: 0.2, latMs: 0.5, nx: 1},
	},
	coredns: {
		{name: "api.stripe.com", qtype: "A", qps: 0.3, latMs: 22},
		{name: "flaky.partner.example", qtype: "A", qps: 0.5, latMs: 140, servfail: 0.3, timeout: 0.1},
	},
}

func demoLookups(pod string) []*heronv1.DNSStat {
	var out []*heronv1.DNSStat
	for _, l := range demoDNSLookups[pod] {
		st := &heronv1.DNSStat{Name: l.name, Qtype: l.qtype, SearchMiss: l.searchMiss, LatencyBuckets: make([]uint32, dnsBuckets)}
		for q := events(l.qps); q > 0; q-- {
			st.Queries++
			r := rand.Float64()
			switch {
			case r < l.timeout:
				st.Timeouts++
				continue
			case r < l.timeout+l.servfail:
				st.Servfail++
			case rand.Float64() < l.nx:
				st.Nxdomain++
			default:
				st.Noerror++
			}
			lat := time.Duration(l.latMs * (0.6 + 0.8*rand.Float64()) * float64(time.Millisecond))
			st.LatencyNsSum += uint64(lat)
			st.LatencyNsMax = max(st.LatencyNsMax, uint64(lat))
			i := 0
			for i < len(dnsBucketBounds) && lat > dnsBucketBounds[i] {
				i++
			}
			st.LatencyBuckets[i]++
		}
		if st.Queries > 0 {
			out = append(out, st)
		}
	}
	return out
}

// events returns a whole number of events whose expected value is mean.
func events(mean float64) uint32 {
	n := uint32(mean)
	if rand.Float64() < mean-float64(n) {
		n++
	}
	return n
}

func demoFlow(e demoEdge, phase float64) *heronv1.Flow {
	wave := 1 + 0.5*math.Sin(phase+float64(len(e.pod)+len(e.peer)))
	jitter := func(mean float64) uint64 {
		return uint64(mean * wave * (0.7 + 0.6*rand.Float64()))
	}
	f := &heronv1.Flow{
		Local:    &heronv1.Endpoint{Kind: kPod, Namespace: e.ns, Name: e.pod, Port: e.lport},
		Remote:   &heronv1.Endpoint{Kind: e.kind, Namespace: e.peerNs, Name: e.peer, Port: e.rport},
		Protocol: e.proto,
		TxBytes:  jitter(e.tx),
		RxBytes:  jitter(e.rx),
	}
	if e.kind == kExt {
		f.Remote.Ip = e.peer
	}
	if e.proto != tcp {
		return f
	}
	if e.srttUs > 0 {
		f.SrttUs = uint32(float64(e.srttUs) * (0.8 + 0.4*rand.Float64()))
	}
	f.DataSegsOut = uint32(f.TxBytes/1200) + 1
	f.Retransmits = events(float64(f.DataSegsOut) * e.retransPct / 100)
	f.ResetsReceived = events(e.rstPerMin / 60)
	f.Connects = events(e.connPerSec)
	f.ConnectLatencyNsSum = uint64(float64(f.Connects) * e.connLatUs * 1000 * (0.8 + 0.5*rand.Float64()))
	if refused := events(e.refusedPerMin / 60); refused > 0 {
		f.ConnectRefused = refused
		f.ResetsReceived += refused
	}
	return f
}

// DemoInspector answers describe/yaml/logs with plausible text. The
// not-ready cart backend is stuck pulling an image tag that doesn't exist.
type DemoInspector struct{}

const brokenDemoPod = "cart-6b7f8-w4m1s"

func demoImage(name string) string {
	if name == brokenDemoPod {
		return "ghcr.io/acme/cart:v2.4.0-rc1"
	}
	return "ghcr.io/acme/" + strings.SplitN(name, "-", 2)[0] + ":v2.3.0"
}

func (DemoInspector) Describe(_ context.Context, ref kube.Ref) (string, error) {
	if !isPod(ref) {
		return fmt.Sprintf(`Name:              %s
Namespace:         %s
Labels:            app=%s
Annotations:       <none>
Selector:          app=%s
Type:              ClusterIP
IP:                10.96.12.10
Port:              http  8080/TCP
TargetPort:        8080/TCP
Events:            <none>
`, ref.Name, ref.Namespace, ref.Name, ref.Name), nil
	}
	app := strings.SplitN(ref.Name, "-", 2)[0]
	image := demoImage(ref.Name)
	state := `    State:          Running
      Started:      Fri, 05 Dec 2026 09:12:44 +0100
    Ready:          True`
	events := `  Type    Reason     Age   From               Message
  ----    ------     ----  ----               -------
  Normal  Scheduled  3h    default-scheduler  Successfully assigned ` + ref.Namespace + "/" + ref.Name + ` to worker-1
  Normal  Pulled     3h    kubelet            Container image "` + image + `" already present on machine
  Normal  Started    3h    kubelet            Started container ` + app
	status := "Running"
	if ref.Name == brokenDemoPod {
		status = "Pending"
		state = `    State:          Waiting
      Reason:       ImagePullBackOff
    Ready:          False`
		events = `  Type     Reason     Age                 From               Message
  ----     ------     ----                ----               -------
  Normal   Scheduled  7m                  default-scheduler  Successfully assigned shop/` + ref.Name + ` to worker-3
  Normal   Pulling    5m (x6 over 7m)     kubelet            Pulling image "` + image + `"
  Warning  Failed     5m (x6 over 7m)     kubelet            Failed to pull image "` + image + `": rpc error: code = NotFound desc = failed to pull and unpack image "` + image + `": not found
  Warning  Failed     5m (x6 over 7m)     kubelet            Error: ErrImagePull
  Normal   BackOff    12s (x27 over 7m)   kubelet            Back-off pulling image "` + image + `"
  Warning  Failed     12s (x27 over 7m)   kubelet            Error: ImagePullBackOff`
	}
	return fmt.Sprintf(`Name:             %s
Namespace:        %s
Priority:         0
Service Account:  default
Node:             worker-3/192.168.5.13
Labels:           app=%s
Status:           %s
IP:               10.42.2.31
Containers:
  %s:
    Image:          %s
    Port:           8080/TCP
%s
    Restart Count:  0
Conditions:
  Type              Status
  PodScheduled      True
  Ready             %v
Events:
%s
`, ref.Name, ref.Namespace, app, status, app, image, state, ref.Name != brokenDemoPod, events), nil
}

func (DemoInspector) YAML(_ context.Context, ref kube.Ref) (string, error) {
	kind, apiVersion := "Service", "v1"
	if isPod(ref) {
		kind = "Pod"
	}
	return fmt.Sprintf(`apiVersion: %s
kind: %s
metadata:
  name: %s
  namespace: %s
  labels:
    app: %s
spec:
  containers:
  - name: %s
    image: %s
    ports:
    - containerPort: 8080
`, apiVersion, kind, ref.Name, ref.Namespace, strings.SplitN(ref.Name, "-", 2)[0], strings.SplitN(ref.Name, "-", 2)[0], demoImage(ref.Name)), nil
}

func (DemoInspector) Logs(_ context.Context, ns, pod string, tail int64) (string, error) {
	if pod == brokenDemoPod {
		return "", fmt.Errorf(`container "cart" in pod %q is waiting to start: trying and failing to pull image`, pod)
	}
	now := time.Now()
	var b strings.Builder
	for i := int(tail) - 1; i >= 0; i-- {
		t := now.Add(-time.Duration(i) * 500 * time.Millisecond).Format(time.RFC3339)
		switch {
		case i%37 == 5:
			fmt.Fprintf(&b, "%s WARN  upstream slow: redis.%s.svc.cluster.local:6379 took 180ms\n", t, ns)
		case i%53 == 11:
			fmt.Fprintf(&b, "%s ERROR request failed: dial tcp 10.96.40.2:8443: connect: connection refused\n", t)
		default:
			fmt.Fprintf(&b, "%s INFO  GET /api/items/%d 200 %dms\n", t, 1000+i, 3+i%17)
		}
	}
	return b.String(), nil
}
