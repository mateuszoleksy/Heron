package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

func flow(ns, pod string, lport uint32, kind heronv1.EndpointKind, peerNs, peer string, rport uint32, tx, rx uint64) *heronv1.Flow {
	return &heronv1.Flow{
		Local:    &heronv1.Endpoint{Kind: kPod, Namespace: ns, Name: pod, Port: lport},
		Remote:   &heronv1.Endpoint{Kind: kind, Namespace: peerNs, Name: peer, Port: rport},
		Protocol: 6, TxBytes: tx, RxBytes: rx,
	}
}

func TestAggregatorCollapsesEphemeralPortsAndComputesRates(t *testing.T) {
	a := NewAggregator(time.Minute)
	t0 := time.Unix(1000, 0)
	a.Tick(t0)
	a.Add(&heronv1.FlowBatch{Flows: []*heronv1.Flow{
		flow("shop", "db-0", 5432, kPod, "shop", "api", 40001, 1000, 100),
		flow("shop", "db-0", 5432, kPod, "shop", "api", 40002, 1000, 100),
	}}, t0)
	a.Tick(t0.Add(2 * time.Second))

	rows := a.Rows()
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.Dir != DirIn || r.Port != 5432 {
		t.Fatalf("dir/port = %s %d, want %s 5432", r.Dir, r.Port, DirIn)
	}
	if r.TxRate != 1000 || r.RxRate != 100 || r.TxTotal != 2000 || len(r.Hist) != 1 {
		t.Fatalf("rates tx=%v rx=%v total=%v hist=%d", r.TxRate, r.RxRate, r.TxTotal, len(r.Hist))
	}

	a.Tick(t0.Add(2*time.Minute + 3*time.Second))
	if len(a.Rows()) != 0 {
		t.Fatal("idle row should expire after TTL")
	}
}

func TestClassifyServiceIsAlwaysOutbound(t *testing.T) {
	dir, port := classify(80, 40000, kSvc)
	if dir != DirOut || port != 40000 {
		t.Fatalf("got %s %d", dir, port)
	}
}

func TestAssess(t *testing.T) {
	cases := []struct {
		name   string
		w      sample
		srtt   uint32
		peer   heronv1.EndpointKind
		level  Level
		reason string
	}{
		{"healthy", sample{segs: 1000, retrans: 2}, 400, kPod, LevelOK, ""},
		{"too few segments to judge", sample{segs: 10, retrans: 5}, 0, kPod, LevelOK, ""},
		{"retrans warn", sample{segs: 1000, retrans: 20}, 0, kPod, LevelWarn, "retrans 2.0%"},
		{"retrans bad", sample{segs: 1000, retrans: 80}, 0, kPod, LevelBad, "retrans 8.0%"},
		{"refused is bad, not double counted as reset", sample{refused: 2, rstRecv: 2}, 0, kSvc, LevelBad, "2 refused"},
		{"timeouts", sample{timeouts: 1}, 0, kSvc, LevelBad, "1 connect timeouts"},
		{"slow in-cluster rtt", sample{}, 80000, kPod, LevelWarn, "rtt 80ms"},
		{"same rtt is fine to the internet", sample{}, 80000, kExt, LevelOK, ""},
	}
	for _, c := range cases {
		h := assess(c.w, c.srtt, c.peer)
		if h.Level != c.level {
			t.Errorf("%s: level %v, want %v (%v)", c.name, h.Level, c.level, h.Reasons)
		}
		if c.reason != "" && !strings.Contains(strings.Join(h.Reasons, ","), c.reason) {
			t.Errorf("%s: reasons %v, want %q", c.name, h.Reasons, c.reason)
		}
		if c.name == "refused is bad, not double counted as reset" && len(h.Reasons) != 1 {
			t.Errorf("refused counted twice: %v", h.Reasons)
		}
	}
}

func TestSparkline(t *testing.T) {
	if got := sparkline([]float64{0, 1, 2, 4}, 6); got != "   ▂▄█" {
		t.Fatalf("sparkline = %q", got)
	}
	if got := sparkline([]float64{1, 2, 3, 4, 5}, 3); len([]rune(got)) != 3 {
		t.Fatalf("sparkline should keep the newest values only: %q", got)
	}
}

// ---- model ---------------------------------------------------------------

func key(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func typed(s string) []tea.Msg {
	var out []tea.Msg
	for _, r := range s {
		out = append(out, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return out
}

func command(s string) []tea.Msg {
	return append(append([]tea.Msg{key(":")}, typed(s)...), key("enter"))
}

func update(m tea.Model, msgs ...tea.Msg) tea.Model {
	for _, msg := range msgs {
		m, _ = m.Update(msg)
	}
	return m
}

func view(m tea.Model) string { return ansi.Strip(m.View()) }

// testModel has two clients of svc/cart, one lossy, plus the backend side.
func testModel(t *testing.T) tea.Model {
	t.Helper()
	now := time.Unix(2000, 0)
	m0 := New(Header{Context: "test-ctx", Cluster: "https://example"})
	m0.now = func() time.Time { return now }

	lossy := flow("shop", "frontend", 40000, kSvc, "shop", "cart", 8080, 50000, 1000)
	lossy.Retransmits, lossy.DataSegsOut = 10, 100
	refused := flow("payments", "api", 41000, kSvc, "payments", "postgres", 5432, 10, 10)
	refused.ConnectRefused, refused.ResetsReceived = 1, 1

	batch := &heronv1.FlowBatch{Flows: []*heronv1.Flow{
		lossy,
		refused,
		flow("shop", "cart-1", 8080, kPod, "shop", "frontend", 40000, 1000, 45000),
		flow("shop", "checkout", 40100, kSvc, "shop", "cart", 8080, 300, 300),
	}}
	return update(m0,
		tea.WindowSizeMsg{Width: 170, Height: 40},
		ServicesMsg{Services: []*heronv1.ServiceInfo{
			{Namespace: "shop", Name: "cart", Ports: []uint32{8080}, Backends: []*heronv1.Backend{{Pod: "cart-1", Ready: true}}},
			{Namespace: "shop", Name: "idle", Ports: []uint32{80}},
		}},
		tickMsg(now),
		BatchMsg{Batch: batch},
		tickMsg(now.Add(time.Second)),
	)
}

func TestFlowsViewFilterAndNamespace(t *testing.T) {
	m := testModel(t)
	v := view(m)
	for _, want := range []string{"flows", "frontend", "svc/cart", "postgres", "test-ctx", "✖"} {
		if !strings.Contains(v, want) {
			t.Fatalf("view missing %q:\n%s", want, v)
		}
	}

	m = update(m, append(append([]tea.Msg{key("/")}, typed("postgres")...), key("enter"))...)
	if v := view(m); strings.Contains(v, "frontend ") || !strings.Contains(v, "postgres") {
		t.Fatalf("filter not applied:\n%s", v)
	}

	m = update(m, key("esc"))
	m = update(m, command("ns payments")...)
	if v := view(m); strings.Contains(v, "cart-1") || !strings.Contains(v, "ns:payments") {
		t.Fatalf(":ns payments not applied:\n%s", v)
	}
}

func TestProblemsView(t *testing.T) {
	m := update(testModel(t), command("problems")...)
	v := view(m)
	if !strings.Contains(v, "problems [2]") || !strings.Contains(v, "svc/postgres") || strings.Contains(v, "checkout") {
		t.Fatalf("problems view should list only unhealthy rows:\n%s", v)
	}
}

func TestServicesViewAndFollow(t *testing.T) {
	m := update(testModel(t), command("svc")...)
	v := view(m)
	if !strings.Contains(v, "services") || !strings.Contains(v, "1/1") || !strings.Contains(v, "idle") {
		t.Fatalf("services view:\n%s", v)
	}

	m = selectSvc(t, m, "cart")
	mm := m.(Model)
	if s := mm.selectedSvc(); s == nil || s.Name != "cart" {
		t.Fatalf("expected cart selected, got %+v", s)
	}
	m = update(m, key("enter"))
	v = view(m)
	// Clients of svc/cart and the backend's inbound side, but not unrelated flows.
	for _, want := range []string{"services › svc/shop/cart", "frontend", "checkout", "cart-1"} {
		if !strings.Contains(v, want) {
			t.Fatalf("drill-down missing %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "postgres") {
		t.Fatalf("drill-down shows unrelated flow:\n%s", v)
	}

	m = update(m, key("esc"))
	if v := view(m); !strings.Contains(v, "idle") {
		t.Fatalf("esc should go back to services:\n%s", v)
	}
}

func TestFollowPeerPod(t *testing.T) {
	m := testModel(t)
	mm := m.(Model)
	// Select the backend's row (cart-1 ← frontend) and follow its peer.
	for i := 0; i < 10; i++ {
		if r := mm.selectedRow(); r != nil && r.Pod == "cart-1" {
			break
		}
		m = update(m, key("j"))
		mm = m.(Model)
	}
	if r := mm.selectedRow(); r == nil || r.Pod != "cart-1" {
		t.Fatal("could not select cart-1 row")
	}
	m = update(m, key("enter"))
	v := view(m)
	if !strings.Contains(v, "pod/shop/frontend") || strings.Contains(v, "postgres") {
		t.Fatalf("follow to pod/frontend failed:\n%s", v)
	}
	if _, cmd := m.Update(key("q")); cmd == nil {
		t.Fatal("q should quit")
	}
}

func TestFollowDoesNotLoop(t *testing.T) {
	m := update(testModel(t), command("svc")...)
	m = update(selectSvc(t, m, "cart"), key("enter"))
	mm := m.(Model)
	if mm.nav.focus.name != "cart" {
		t.Fatalf("expected to be in svc/cart, got %v", mm.nav.focus)
	}
	// Select a client row (frontend → svc/cart): its peer is the service we
	// are already in, so enter must go to the client pod instead.
	for i := 0; i < 5; i++ {
		if r := mm.selectedRow(); r != nil && r.Pod == "frontend" {
			break
		}
		m = update(m, key("j"))
		mm = m.(Model)
	}
	m = update(m, key("enter"))
	mm = m.(Model)
	if mm.nav.focus != (focus{kind: focusPod, ns: "shop", name: "frontend"}) {
		t.Fatalf("expected pod/frontend, got %v", mm.nav.focus)
	}
	depth := len(mm.stack)

	// From frontend, following svc/cart goes back to the existing trail entry
	// instead of stacking another copy.
	for i := 0; i < 5; i++ {
		if r := mm.selectedRow(); r != nil && r.Peer == "cart" {
			break
		}
		m = update(m, key("j"))
		mm = m.(Model)
	}
	m = update(m, key("enter"))
	mm = m.(Model)
	if mm.nav.focus.name != "cart" || len(mm.stack) >= depth {
		t.Fatalf("cycle grew the trail: focus=%v stack=%d (was %d)", mm.nav.focus, len(mm.stack), depth)
	}
}

func TestDetailIsAnOverlay(t *testing.T) {
	m := testModel(t) // 40 rows high, detail on by default
	mm := m.(Model)
	full := mm.table.height
	m = update(m, key("d"))
	if got := m.(Model).table.height; got != full {
		t.Fatalf("table height changed with the detail pane: %d -> %d", full, got)
	}

	m = update(m, key("d")) // back on
	lines := strings.Split(view(m), "\n")
	overlayAt := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "│ ╭─") {
			overlayAt = i
		}
	}
	if overlayAt < len(lines)/2 {
		t.Fatalf("overlay should sit at the bottom when the cursor is at the top (line %d of %d)", overlayAt, len(lines))
	}

	// Enough rows to run under the overlay, cursor on the last one: the
	// overlay moves to the top so the selected row stays visible.
	var flows []*heronv1.Flow
	for i := 0; i < 20; i++ {
		flows = append(flows, flow("bulk", fmt.Sprintf("pod-%02d", i), 8080, kPod, "bulk", "client", uint32(40000+i), 100, 100))
	}
	mm = m.(Model)
	now := mm.now()
	m = update(m, BatchMsg{Batch: &heronv1.FlowBatch{Flows: flows}}, tickMsg(now.Add(2*time.Second)), key("G"))
	lines = strings.Split(view(m), "\n")
	if !strings.HasPrefix(lines[6], "│ ╭─") {
		t.Fatalf("overlay should move to the top when it would hide the selected row:\n%s", strings.Join(lines, "\n"))
	}
	final := m.(Model)
	sel, _ := final.table.Selected()
	if !strings.Contains(view(m), sel.cells[2]) {
		t.Fatalf("selected row %q is hidden", sel.cells[2])
	}
}

func TestRowOrderIsStable(t *testing.T) {
	m := testModel(t)
	order := func(m tea.Model) []string {
		var keys []string
		mm := m.(Model)
		for _, r := range mm.table.rows {
			keys = append(keys, r.key)
		}
		return keys
	}
	before := order(m)

	// Same flows, very different per-second rates.
	now := m.(Model).now()
	b := &heronv1.FlowBatch{Flows: []*heronv1.Flow{
		flow("payments", "api", 41000, kSvc, "payments", "postgres", 5432, 900000, 900000),
		flow("shop", "frontend", 40000, kSvc, "shop", "cart", 8080, 1, 1),
	}}
	m = update(m, BatchMsg{Batch: b}, tickMsg(now.Add(2*time.Second)))
	if after := order(m); strings.Join(after, ",") != strings.Join(before, ",") {
		t.Fatalf("default (name) order changed with traffic:\n%v\n%v", before, after)
	}
}

// selectSvc moves the cursor in the services view to the named service.
func selectSvc(t *testing.T, m tea.Model, name string) tea.Model {
	t.Helper()
	for i := 0; i < 20; i++ {
		mm := m.(Model)
		if s := mm.selectedSvc(); s != nil && s.Name == name {
			return m
		}
		m = update(m, key("j"))
	}
	t.Fatalf("service %q not found", name)
	return m
}

func TestAssessDNS(t *testing.T) {
	cases := []struct {
		name       string
		w          dnsSample
		searchMiss bool
		server     heronv1.EndpointKind
		level      Level
	}{
		{"healthy", dnsSample{queries: 10, noerror: 10, latSum: 10 * uint64(time.Millisecond)}, false, kSvc, LevelOK},
		{"expected search miss", dnsSample{queries: 5, nx: 5}, true, kSvc, LevelOK},
		{"missing service", dnsSample{queries: 5, nx: 5}, false, kSvc, LevelWarn},
		{"servfail", dnsSample{queries: 5, noerror: 4, servfail: 1}, false, kSvc, LevelBad},
		{"timeouts", dnsSample{queries: 5, timeouts: 1}, false, kExt, LevelBad},
		{"slow in cluster", dnsSample{queries: 2, noerror: 2, latSum: 200 * uint64(time.Millisecond)}, false, kSvc, LevelWarn},
		{"same latency to the internet is fine", dnsSample{queries: 2, noerror: 2, latSum: 200 * uint64(time.Millisecond)}, false, kExt, LevelOK},
	}
	for _, c := range cases {
		if h := assessDNS(c.w, c.searchMiss, c.server); h.Level != c.level {
			t.Errorf("%s: level %v, want %v (%v)", c.name, h.Level, c.level, h.Reasons)
		}
	}
}

func TestDNSP99(t *testing.T) {
	w := dnsSample{buckets: [dnsBuckets]uint32{98, 1, 0, 0, 1, 0}}
	if label, _ := w.p99(); label != "≤5ms" {
		t.Fatalf("p99 = %s, want ≤5ms", label)
	}
	w.buckets[4] = 5
	if label, _ := w.p99(); label != "≤500ms" {
		t.Fatalf("p99 = %s, want ≤500ms", label)
	}
}

func TestDNSView(t *testing.T) {
	now := time.Unix(3000, 0)
	m0 := New(Header{Context: "t"})
	m0.now = func() time.Time { return now }

	lookup := flow("shop", "frontend", 50000, kSvc, "kube-system", "kube-dns", 53, 100, 200)
	lookup.Protocol = 17
	lookup.Dns = []*heronv1.DNSStat{
		{Name: "cart.shop.svc.cluster.local", Qtype: "A", Queries: 4, Noerror: 4, LatencyNsSum: 2e6, LatencyBuckets: []uint32{4, 0, 0, 0, 0, 0}},
		{Name: "api.example.com.shop.svc.cluster.local", Qtype: "A", Queries: 2, Nxdomain: 2, SearchMiss: true, LatencyBuckets: []uint32{2, 0, 0, 0, 0, 0}},
		{Name: "flaky.example.org", Qtype: "A", Queries: 3, Noerror: 1, Servfail: 2, LatencyBuckets: []uint32{0, 0, 0, 3, 0, 0}},
	}
	var m tea.Model = update(m0,
		tea.WindowSizeMsg{Width: 170, Height: 40},
		tickMsg(now),
		BatchMsg{Batch: &heronv1.FlowBatch{Flows: []*heronv1.Flow{lookup}}},
		tickMsg(now.Add(time.Second)),
	)

	// The DNS failures make the flow itself a problem.
	if v := view(update(m, command("problems")...)); !strings.Contains(v, "svc/kube-system/kube-dns") || !strings.Contains(v, "dns failures") {
		t.Fatalf("SERVFAIL should surface in :problems:\n%s", v)
	}

	m = update(m, command("dns")...)
	v := view(m)
	for _, want := range []string{"dns [3]", "cart.shop.svc.cluster.local", "flaky.example.org", "2~"} {
		if !strings.Contains(v, want) {
			t.Fatalf(":dns view missing %q:\n%s", want, v)
		}
	}

	// Health order puts the SERVFAIL name first; enter goes to the pod.
	m = update(m, key("H"), key("g"))
	mm := m.(Model)
	if r := mm.selectedDNS(); r == nil || r.Name != "flaky.example.org" || r.Health.Level != LevelBad {
		t.Fatalf("expected flaky.example.org selected and bad, got %+v", r)
	}
	if v := view(m); !strings.Contains(v, "SERVFAIL 2") {
		t.Fatalf("detail pane should break down result codes:\n%s", v)
	}
	m = update(m, key("enter"))
	if f := m.(Model).nav.focus; f != (focus{kind: focusPod, ns: "shop", name: "frontend"}) {
		t.Fatalf("enter should open the pod, got %v", f)
	}
}

func TestBatchedKeysOpenThePrompt(t *testing.T) {
	m := testModel(t)
	// ":dns" arriving as one key message, then enter.
	m = update(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(":dns")}, key("enter"))
	if v := m.(Model).nav.view; v != viewDNS {
		t.Fatalf("view = %v, want dns", v)
	}
}

func inspectModel(t *testing.T) tea.Model {
	t.Helper()
	now := time.Unix(4000, 0)
	m0 := New(Header{Context: "t"}).WithInspector(DemoInspector{})
	m0.now = func() time.Time { return now }
	var m tea.Model = update(m0, tea.WindowSizeMsg{Width: 160, Height: 40}, ServicesMsg{demoServices}, tickMsg(now))
	now = now.Add(time.Second)
	return update(m, BatchMsg{&heronv1.FlowBatch{Flows: demoBatch(0)}}, tickMsg(now))
}

// run executes a command and feeds its message back, like the tea runtime.
// Timers (ticks, cursor blink) would block, so commands get a short deadline.
func run(m tea.Model, cmd tea.Cmd) tea.Model {
	if cmd == nil {
		return m
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(50 * time.Millisecond):
		return m
	}
	switch msg := msg.(type) {
	case nil, tickMsg:
	case tea.BatchMsg:
		for _, c := range msg {
			m = run(m, c)
		}
	default:
		m, _ = m.Update(msg)
	}
	return m
}

// press sends keys and runs the commands they return.
func press(m tea.Model, msgs ...tea.Msg) tea.Model {
	for _, msg := range msgs {
		var cmd tea.Cmd
		m, cmd = m.Update(msg)
		m = run(m, cmd)
	}
	return m
}

func TestDescribeYAMLLogsFromSelection(t *testing.T) {
	// :svc → cart, D describes the Service itself.
	m := update(inspectModel(t), command("svc")...)
	m = press(selectSvc(t, m, "cart"), key("D"))
	if v := view(m); !strings.Contains(v, "describe service/shop/cart") || !strings.Contains(v, "Selector:") {
		t.Fatalf("D on a service should describe it:\n%s", v)
	}
	// y switches to YAML of the same object; l is refused for a Service.
	m = press(m, key("y"))
	if v := view(m); !strings.Contains(v, "yaml service/shop/cart") || !strings.Contains(v, "kind: Service") {
		t.Fatalf("y should show YAML:\n%s", v)
	}
	m = press(m, key("l"))
	if v := view(m); !strings.Contains(v, "yaml service/shop/cart") {
		t.Fatalf("logs on a Service should be refused, viewer unchanged:\n%s", v)
	}
	m = press(m, key("esc"))
	if m.(Model).viewer != nil {
		t.Fatal("esc should close the viewer")
	}

	// From a flow row, l shows the pod's logs, following the newest line.
	m = press(update(m, command("flows")...), key("l"))
	v := view(m)
	if !strings.Contains(v, "logs pod/") || !strings.Contains(v, "INFO") {
		t.Fatalf("l on a flow should show the pod's logs:\n%s", v)
	}
	if !m.(Model).viewer.follow {
		t.Fatal("logs should follow by default")
	}
	m = press(m, key("k"))
	if m.(Model).viewer.follow {
		t.Fatal("scrolling up should stop following")
	}
	m = press(m, key("G"))
	if !m.(Model).viewer.follow {
		t.Fatal("G should resume following")
	}
}

func TestDescribeCommand(t *testing.T) {
	m := press(inspectModel(t), command("describe pod/shop/cart-6b7f8-w4m1s")...)
	v := view(m)
	for _, want := range []string{"describe pod/shop/cart-6b7f8-w4m1s", "ImagePullBackOff", "v2.4.0-rc1"} {
		if !strings.Contains(v, want) {
			t.Fatalf(":describe missing %q:\n%s", want, v)
		}
	}
	// Logs of a pod that never started explain why.
	m = press(m, key("l"))
	if v := view(m); !strings.Contains(v, "waiting to start") {
		t.Fatalf("logs of a broken pod should show the error:\n%s", v)
	}

	// Without a cluster connection there's nothing to inspect.
	plain := update(testModel(t), key("D"))
	if plain.(Model).viewer != nil || !strings.Contains(view(plain), "needs a cluster") {
		t.Fatalf("D without an inspector should explain itself:\n%s", view(plain))
	}
}

func TestParseRef(t *testing.T) {
	cases := []struct {
		args          []string
		res, ns, name string
	}{
		{[]string{"web-1"}, "pod", "cur", "web-1"},
		{[]string{"shop/web-1"}, "pod", "shop", "web-1"},
		{[]string{"deploy/web"}, "deploy", "cur", "web"},
		{[]string{"deploy/shop/web"}, "deploy", "shop", "web"},
		{[]string{"deployment", "web", "-n", "shop"}, "deployment", "shop", "web"},
		{[]string{"svc", "shop/cart"}, "svc", "shop", "cart"},
		{[]string{"node/worker-1"}, "node", "", "worker-1"},            // cluster-scoped
		{[]string{"-n", "x", "deploy/shop/web"}, "deploy", "x", "web"}, // -n wins
	}
	for _, c := range cases {
		ref, err := parseRef(c.args, "cur")
		if err != nil || ref.Resource != c.res || ref.Namespace != c.ns || ref.Name != c.name {
			t.Errorf("parseRef(%v) = %+v, %v; want %s %s/%s", c.args, ref, err, c.res, c.ns, c.name)
		}
	}
	if _, err := parseRef(nil, "cur"); err == nil {
		t.Error("no arguments should be an error")
	}
}

func TestDescribeOpensAtTheBottom(t *testing.T) {
	m := update(inspectModel(t), tea.WindowSizeMsg{Width: 160, Height: 20}) // shorter than the describe text
	m = press(m, command("describe pod/shop/cart-6b7f8-w4m1s")...)
	v := view(m)
	if !strings.Contains(v, "Error: ImagePullBackOff") || strings.Contains(v, "Priority:") {
		t.Fatalf("describe should open at the bottom (events), not the top:\n%s", v)
	}
	m = press(m, key("g"))
	if v := view(m); !strings.Contains(v, "Priority:") {
		t.Fatalf("g should go to the top:\n%s", v)
	}
	// YAML reads top-down.
	m = press(m, key("y"))
	if v := view(m); !strings.Contains(v, "apiVersion:") {
		t.Fatalf("yaml should open at the top:\n%s", v)
	}
}
