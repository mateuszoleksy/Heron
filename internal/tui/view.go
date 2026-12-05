package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const (
	headerHeight = 3
	gapHeight    = 1
	bottomHeight = 1
	detailHeight = 10 // including borders
	flashTTL     = 4 * time.Second
)

// detailShown reports whether the detail overlay is drawn. It floats over
// the table, so it needs the table to be comfortably taller than itself.
func (m *Model) detailShown() bool {
	return m.detail && !m.help && m.viewer == nil && m.table.height >= detailHeight+4
}

// layout sizes the table to the terminal.
func (m *Model) layout() {
	if m.width == 0 {
		return
	}
	cols := flowColumns
	switch m.nav.view {
	case viewServices:
		cols = serviceColumns
	case viewDNS:
		cols = dnsColumns
	}
	m.table.SetColumns(cols)
	// The table always gets the full height; the detail pane is an overlay.
	h := m.height - headerHeight - gapHeight - 2 - 1 - bottomHeight
	m.table.SetSize(m.width-2, max(3, h))
}

func (m Model) View() string {
	if m.width == 0 {
		return "starting heron…"
	}
	box := m.viewBox()
	if m.detailShown() {
		box = m.overlayDetail(box)
	}
	return strings.Join([]string{m.viewHeader(), "", box, m.viewBottom()}, "\n")
}

// overlayDetail floats the detail pane over the table: at the bottom, or at
// the top when the selected row would be hidden underneath it.
func (m Model) overlayDetail(box string) string {
	lines := strings.Split(box, "\n")
	const firstRow = 2       // top border, column header
	bottom := len(lines) - 1 // bottom border
	start := bottom - detailHeight
	if cursorLine := firstRow + m.table.cursor - m.table.offset; cursorLine >= start {
		start = firstRow
	}
	side := sBorder.Render("│")
	for i, l := range strings.Split(m.viewDetail(m.width-4), "\n") {
		if start+i < bottom {
			lines[start+i] = side + " " + l + " " + side
		}
	}
	return strings.Join(lines, "\n")
}

// ---- header --------------------------------------------------------------

func (m Model) viewHeader() string {
	tx, rx, bad, warn, retr, rst := m.summary()

	hub := sBad.Render("●") + " " + sText.Render(m.status.Message)
	if m.status.Connected {
		hub = sOK.Render("●") + " " + sText.Render(m.status.Message) +
			sMuted.Render(fmt.Sprintf(" · %d/%d agents", m.status.Agents, m.status.AgentsAll))
		if m.status.Warning != "" {
			hub = sWarn.Render("▲") + " " + sText.Render(m.status.Message) + " " + sWarn.UnsetBold().Render(m.status.Warning)
		}
	}

	health := sOK.Render("● healthy")
	if bad+warn > 0 {
		var parts []string
		if bad > 0 {
			parts = append(parts, sBad.Render(fmt.Sprintf("✖ %d", bad)))
		}
		if warn > 0 {
			parts = append(parts, sWarn.Render(fmt.Sprintf("▲ %d", warn)))
		}
		health = strings.Join(parts, "  ")
	}
	health += sMuted.Render(fmt.Sprintf("  retr %s  rst %.1f/s", humanPct(retr), rst))

	colW := max(20, (m.width-len([]rune(logoLines[0]))-4)/2)
	line := func(l1, v1, l2, v2 string) string {
		a := sLabel.Render(fmt.Sprintf("%-4s ", l1)) + v1
		b := sLabel.Render(fmt.Sprintf("%-8s ", l2)) + v2
		return fit(a, colW, false) + "  " + fit(b, colW, false)
	}
	info := []string{
		line("ctx", sText.Render(m.hdr.Context), "hub", hub),
		line("api", sText.Render(m.hdr.Cluster), "traffic", sText.Render("↑ "+humanRate(tx)+"  ↓ "+humanRate(rx))),
		line("ns", sText.Render(orAll(m.namespace)), "health", health),
	}
	var out []string
	for i := range logoLines {
		out = append(out, " "+sBrand.Render(logoLines[i])+"   "+info[i])
	}
	return strings.Join(out, "\n")
}

// ---- main box ------------------------------------------------------------

func (m Model) boxTitle() string {
	if m.help {
		return sBrand.Render(" help ")
	}
	t := sBrand.Render(" " + m.nav.view.String() + " ")
	if f := m.nav.focus.String(); f != "" {
		t += sLabel.Render(f + " ")
	}
	if m.nav.filter != "" {
		t += sWarn.Render("/" + m.nav.filter + " ")
	}
	n := len(m.flowRows)
	switch m.nav.view {
	case viewServices:
		n = len(m.svcRows)
	case viewDNS:
		n = len(m.dnsRows)
	}
	t += sText.Render(fmt.Sprintf("[%d] ", n))
	if m.paused {
		t += sBad.Render("PAUSED ")
	}
	return t
}

func (m Model) sortLabel() string {
	name := map[sortField]string{sortTx: "tx", sortRx: "rx", sortName: "name", sortHealth: "health"}[m.sortBy]
	arrow := "↓"
	if m.asc {
		arrow = "↑"
	}
	return sMuted.Render(" sort:" + name + arrow + " ")
}

// frameTop draws a rounded top border with a title on the left and a label
// on the right.
func frameTop(width int, title, right string) string {
	fill := width - 3 - lipgloss.Width(title) - lipgloss.Width(right) - 1
	if fill < 1 {
		right, fill = "", max(1, width-3-lipgloss.Width(title))
	}
	return sBorder.Render("╭─") + title + sBorder.Render(strings.Repeat("─", fill)) + right + sBorder.Render("─╮")
}

func frame(width int, body string) string {
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder(), false, true, true, true).
		BorderForeground(cSlate).
		Width(width - 2).
		Render(body)
}

func (m Model) viewBox() string {
	right := m.sortLabel()
	if m.help {
		right = ""
	}
	body, title := m.table.View(), m.boxTitle()
	switch {
	case m.viewer != nil:
		body, title, right = m.viewViewer(), m.viewerTitle(), m.viewerHints()
	case m.help:
		body = m.viewHelp()
	}
	return frameTop(m.width, title, right) + "\n" + frame(m.width, body)
}

func (m Model) viewHelp() string {
	sections := []struct {
		name string
		keys [][2]string
	}{
		{"VIEWS", [][2]string{{":flows", "conversations"}, {":svc", "services"}, {":problems", "unhealthy only"}, {":dns", "DNS lookups"}, {":ns <name>", "namespace"}, {":ns all", "all namespaces"}, {":describe deploy/web", "any resource"}}},
		{"DRILL DOWN", [][2]string{{"enter", "follow peer / service"}, {"esc", "back"}, {"d", "detail pane"}, {"D", "describe (kubectl)"}, {"y", "yaml"}, {"l", "logs (pods)"}, {"/", "filter (live)"}}},
		{"SORT", [][2]string{{"T / R", "tx / rx rate"}, {"N", "name"}, {"H", "health"}, {"(again)", "reverse"}}},
		{"GENERAL", [][2]string{{"j k ↑ ↓", "move"}, {"g G", "top / bottom"}, {"p", "pause"}, {"q  :q", "quit"}}},
	}
	var cols []string
	for _, s := range sections {
		lines := []string{sLabel.Bold(true).Render(s.name)}
		for _, k := range s.keys {
			lines = append(lines, sKey.Render(fmt.Sprintf("%-12s", k[0]))+sMuted.Render(k[1]))
		}
		cols = append(cols, lipgloss.NewStyle().Width(34).Padding(1, 2).Render(strings.Join(lines, "\n")))
	}
	legend := "  " + sMuted.Render("health  ") + sMuted.Render("· ok   ") + sWarn.Render("▲ warn") +
		sMuted.Render(" retrans ≥1%, resets, slow rtt/connect   ") + sBad.Render("✖ bad") +
		sMuted.Render(" retrans ≥5%, refused or timed-out connects")
	body := lipgloss.JoinHorizontal(lipgloss.Top, cols...) + "\n" + legend
	lines := strings.Count(body, "\n") + 1
	return body + strings.Repeat("\n", max(0, m.table.height+1-lines))
}

// ---- detail pane ---------------------------------------------------------

func (m Model) viewDetail(width int) string {
	var title string
	var lines []string
	switch m.nav.view {
	case viewServices:
		if s := m.selectedSvc(); s != nil {
			title, lines = m.svcDetail(s)
		}
	case viewDNS:
		if r := m.selectedDNS(); r != nil {
			title, lines = m.dnsDetail(r, width)
		}
	default:
		if r := m.selectedRow(); r != nil {
			title, lines = m.flowDetail(r)
		}
	}
	if title == "" {
		title, lines = sLabel.Render(" details "), []string{sMuted.Render("select a row")}
	}
	inner := detailHeight - 2
	for len(lines) < inner {
		lines = append(lines, "")
	}
	for i := range lines[:inner] {
		lines[i] = fit(" "+lines[i], width-2, false)
	}
	return frameTop(width, title, "") + "\n" + frame(width, strings.Join(lines[:inner], "\n"))
}

func healthLine(h Health) string {
	glyph, _ := levelGlyph(h.Level)
	if h.Level == LevelOK {
		return sOK.Render("● healthy")
	}
	return levelStyle(h.Level).Render(glyph + " " + strings.Join(h.Reasons, " · "))
}

func kv(label, value string) string {
	return sLabel.Render(label+" ") + sText.Render(value)
}

func (m Model) flowDetail(r *Row) (string, []string) {
	title := sBrand.Render(" "+r.Namespace+"/"+r.Pod+" ") + sText.Render(r.Dir+" "+peerLabel(r)+fmt.Sprintf(":%d %s ", r.Port, protoLabel(r.Proto)))
	sparkW := max(10, (m.width-60)/2)
	h := r.Health

	retr := "-"
	if h.RetransPct >= 0 {
		retr = fmt.Sprintf("%s (%d/%d segs)", humanPct(h.RetransPct), h.Retrans, h.Segs)
	}
	conn := "-"
	if h.Connects+h.Refused+h.Timeouts > 0 {
		conn = fmt.Sprintf("%d ok · avg %s · %d refused · %d timeouts", h.Connects, humanDur(h.ConnAvg), h.Refused, h.Timeouts)
	}

	lines := []string{
		kv("tx", fmt.Sprintf("%-9s", humanRate(r.TxRate))) + " " + sWater.Render(sparkline(r.series(sampleTx), sparkW)) +
			"   " + kv("rx", fmt.Sprintf("%-9s", humanRate(r.RxRate))) + " " + sWater.Render(sparkline(r.series(sampleRx), sparkW)),
		kv("total", "↑ "+humanBytes(float64(r.TxTotal))+"  ↓ "+humanBytes(float64(r.RxTotal))) +
			"   " + kv("seen", humanAge(m.now().Sub(r.FirstSeen))+" ago"),
		kv("rtt", rttLabel(r.SrttUs)) + "   " + kv("retrans", retr) + "   " + kv("resets", countOrDash(h.Resets)) +
			"   " + kv("connects", conn),
		healthLine(h),
		"",
	}
	if r.Proto == 17 && r.Port == 53 {
		return title, append(lines, m.topLookups(r)...)
	}
	return title, append(lines, m.peerSide(r)...)
}

// topLookups lists the busiest names a pod looked up over a DNS flow.
func (m Model) topLookups(r *Row) []string {
	var rows []*DNSRow
	for _, d := range m.agg.DNSRows() {
		if d.Namespace == r.Namespace && d.Pod == r.Pod && d.Server == r.Peer && d.ServerNs == r.PeerNs {
			rows = append(rows, d)
		}
	}
	if len(rows) == 0 {
		return []string{sMuted.Render("lookups  none captured (agent started with --dns=false?)")}
	}
	sortDNS(rows, sortHealth, false) // problems first, then busiest
	out := []string{sLabel.Render("lookups") + sMuted.Render(fmt.Sprintf("  %d names · :dns for all", len(rows)))}
	for _, d := range rows[:min(3, len(rows))] {
		w := d.window(healthWindow)
		glyph, _ := levelGlyph(d.Health.Level)
		p99, _ := w.p99()
		name := d.Name
		if d.SearchMiss {
			name += sMuted.Render(" (search-path miss)")
		}
		out = append(out, fmt.Sprintf("  %s %-5s %s  %s", levelStyle(d.Health.Level).Render(glyph), d.QType, name,
			sMuted.Render(fmt.Sprintf("%.1f q/s · avg %s · p99 %s", d.QRate, humanDur(w.avg()), p99))))
	}
	return out
}

func (m Model) dnsDetail(r *DNSRow, width int) (string, []string) {
	title := sBrand.Render(" "+r.Name+" ") + sText.Render(r.QType+" via "+serverLabel(r.DNSKey)+" ")
	w := r.window(healthWindow)
	p99, _ := w.p99()
	codes := fmt.Sprintf("NOERROR %d · NXDOMAIN %d · SERVFAIL %d · other %d · timeouts %d", w.noerror, w.nx, w.servfail, w.other, w.timeouts)
	lines := []string{
		kv("asked by", r.Namespace+"/"+r.Pod) + "   " + kv("rate", fmt.Sprintf("%.1f q/s", r.QRate)) +
			" " + sWater.Render(sparkline(r.queriesSeries(), 30)),
		kv("last 10s", fmt.Sprintf("%d queries", w.queries)) + "   " + sText.Render(codes),
		kv("latency", "avg "+humanDur(w.avg())+" · p99 "+p99+" · max "+humanDur(time.Duration(w.latMax))),
		latencyBars(w, width-4),
		healthLine(r.Health),
	}
	if r.SearchMiss {
		lines = append(lines, sMuted.Render("NXDOMAIN here is expected: with ndots:5 the resolver tries each search domain before the name itself."))
	}
	return title, lines
}

// peerSide shows the same conversation as seen from the other end.
func (m Model) peerSide(r *Row) []string {
	ourTx := r.window(healthWindow).tx
	compare := func(theirRx uint64) string {
		if ourTx < 4096 {
			return ""
		}
		d := (float64(theirRx) - float64(ourTx)) / float64(ourTx) * 100
		s := fmt.Sprintf(" (%+.0f%% vs our tx)", d)
		if d < -10 || d > 10 {
			return sWarn.Render(s)
		}
		return sMuted.Render(s)
	}

	switch r.PeerKind {
	case heronv1.EndpointKind_ENDPOINT_KIND_POD:
		peerNs := r.PeerNs
		if peerNs == "" {
			peerNs = r.Namespace
		}
		var rx uint64
		found := false
		for _, c := range m.allRows {
			if c.Namespace == peerNs && c.Pod == r.Peer && c.Peer == r.Pod && c.Port == r.Port && c.Dir != r.Dir {
				rx += c.window(healthWindow).rx
				found = true
			}
		}
		if !found {
			return m.peerViaService(r, peerNs)
		}
		return []string{kv("peer side", peerNs+"/"+r.Peer) + "  " + kv("rx", humanBytes(float64(rx))+"/10s") + compare(rx)}

	case heronv1.EndpointKind_ENDPOINT_KIND_SERVICE:
		info := m.services[r.PeerNs+"/"+r.Peer]
		if info == nil || len(info.Backends) == 0 {
			return []string{sMuted.Render("backends  unknown")}
		}
		var total uint64
		per := map[string]uint64{}
		for _, c := range m.allRows {
			if c.Namespace == r.PeerNs && c.Dir == DirIn && c.Peer == r.Pod {
				rx := c.window(healthWindow).rx
				per[c.Pod] += rx
				total += rx
			}
		}
		out := []string{kv("backends", fmt.Sprintf("%d", len(info.Backends))) + "  " + kv("rx from this pod", humanBytes(float64(total))+"/10s") + compare(total)}
		for i, b := range info.Backends {
			if i == 2 && len(info.Backends) > 3 {
				out = append(out, sMuted.Render(fmt.Sprintf("  +%d more", len(info.Backends)-2)))
				break
			}
			out = append(out, backendLine(b, per[b.Pod], total, ""))
		}
		return out
	}
	return []string{sMuted.Render("peer side  outside the observed pods")}
}

// peerViaService handles a pod that reaches us through a Service: the peer's
// rows point at the Service, and we are one of its backends.
func (m Model) peerViaService(r *Row, peerNs string) []string {
	var sent uint64
	var via []string
	for _, c := range m.allRows {
		if c.Namespace != peerNs || c.Pod != r.Peer || c.PeerKind != heronv1.EndpointKind_ENDPOINT_KIND_SERVICE {
			continue
		}
		if !m.backends(c.PeerNs, c.Peer)[r.Pod] {
			continue
		}
		sent += c.window(healthWindow).tx
		via = append(via, "svc/"+c.Peer)
	}
	if len(via) == 0 {
		return []string{sMuted.Render("peer side  not observed (no agent on the peer's node?)")}
	}
	got := r.window(healthWindow).rx
	share := "-"
	if sent > 0 {
		share = fmt.Sprintf("%.0f%%", float64(got)/float64(sent)*100)
	}
	return []string{
		kv("peer side", peerNs+"/"+r.Peer) + sMuted.Render(" reaches this pod via ") + sText.Render(strings.Join(via, ", ")),
		kv("it sent", humanBytes(float64(sent))+"/10s") + "   " + kv("this backend received", humanBytes(float64(got))+"/10s") + sMuted.Render(" ("+share+" of it)"),
	}
}

func backendLine(b *heronv1.Backend, bytes, total uint64, spark string) string {
	dot := sOK.Render("●")
	if !b.Ready {
		dot = sBad.Render("○")
	}
	share := "-"
	if total > 0 {
		share = fmt.Sprintf("%.0f%%", float64(bytes)/float64(total)*100)
	}
	node := b.Node
	if node == "" {
		node = "?"
	}
	return fmt.Sprintf("  %s %s %s %s %s",
		dot, sText.Render(fmt.Sprintf("%-28s", ansi.Truncate(b.Pod, 28, "…"))),
		sMuted.Render(fmt.Sprintf("%-14s", ansi.Truncate(node, 14, "…"))),
		sText.Render(fmt.Sprintf("%9s/10s %5s", humanBytes(float64(bytes)), share)),
		sWater.Render(spark))
}

func (m Model) svcDetail(s *svcRow) (string, []string) {
	title := sBrand.Render(" svc/"+s.Ns+"/"+s.Name+" ") + sText.Render(s.portsLabel()+" ")
	ips := "-"
	if s.Info != nil && len(s.Info.ClusterIps) > 0 {
		ips = strings.Join(s.Info.ClusterIps, ",")
	}
	var clients []string
	for c := range s.Clients {
		clients = append(clients, c)
	}
	sort.Strings(clients)
	clientList := strings.Join(clients, ", ")
	if clientList == "" {
		clientList = "none observed"
	}

	lines := []string{
		kv("clusterIP", ips) + "   " + kv("clients", clientList),
		kv("traffic", humanRate(s.TxRate+s.RxRate)) + " " + sWater.Render(sparkline(s.Trend, max(10, m.width-40))),
		healthLine(s.Health),
	}

	if s.Info == nil || len(s.Info.Backends) == 0 {
		return title, append(lines, sMuted.Render("backends  none known"))
	}
	per := map[string]uint64{}
	trend := map[string][]float64{}
	var total uint64
	for _, c := range m.allRows {
		if c.Namespace != s.Ns || c.Dir != DirIn {
			continue
		}
		w := c.window(healthWindow)
		per[c.Pod] += w.tx + w.rx
		total += w.tx + w.rx
		t := trend[c.Pod]
		if t == nil {
			t = make([]float64, histLen)
		}
		for i, v := range c.series(sampleTotal) {
			t[histLen-len(c.Hist)+i] += v
		}
		trend[c.Pod] = t
	}
	var shown uint64
	for _, b := range s.Info.Backends {
		shown += per[b.Pod]
	}
	lines = append(lines, kv("backends", s.backendsLabel()+" ready")+sMuted.Render("  (inbound traffic share, last 10s)"))
	room := detailHeight - 2 - len(lines)
	for i, b := range s.Info.Backends {
		if i == room-1 && len(s.Info.Backends) > room {
			lines = append(lines, sMuted.Render(fmt.Sprintf("  +%d more", len(s.Info.Backends)-i)))
			break
		}
		lines = append(lines, backendLine(b, per[b.Pod], shown, sparkline(trend[b.Pod], 20)))
	}
	return title, lines
}

// ---- bottom bar ----------------------------------------------------------

func (m Model) crumbs() string {
	segs := []string{}
	for _, n := range m.stack {
		segs = append(segs, crumb(n))
	}
	segs = append(segs, crumb(m.nav))
	for i := range segs {
		if i == len(segs)-1 {
			segs[i] = sBrand.Render(segs[i])
		} else {
			segs[i] = sLabel.Render(segs[i])
		}
	}
	return strings.Join(segs, sMuted.Render(" › "))
}

func crumb(n navState) string {
	if f := n.focus.String(); f != "" {
		return f
	}
	return n.view.String()
}

func (m Model) viewBottom() string {
	pill := sPill.Render("ns:" + orAll(m.namespace))
	if m.mode != modeNormal {
		prefix, hint := "/", "  enter apply · esc clear"
		if m.mode == modeCommand {
			prefix, hint = ":", "  flows · svc · problems · ns <name> · q"
		}
		left := " " + pill + " " + sBrand.Render(prefix) + m.input.View()
		return left + strings.Repeat(" ", max(1, m.width-lipgloss.Width(left)-lipgloss.Width(hint))) + sMuted.Render(hint)
	}

	left := " " + pill + " " + m.crumbs()
	if m.flash != "" && m.now().Sub(m.flashAt) < flashTTL {
		left += "  " + sWarn.Render(m.flash)
	}
	hints := []string{"enter follow", "esc back", "d detail", "D describe", "/ filter", ": cmd", "? help"}
	switch m.nav.view {
	case viewServices:
		hints[0] = "enter open"
	case viewDNS:
		hints[0] = "enter pod"
	}
	var hs []string
	for _, h := range hints {
		k, v, _ := strings.Cut(h, " ")
		hs = append(hs, sKey.Render(k)+" "+sMuted.Render(v))
	}
	right := strings.Join(hs, "  ") + " "
	if lipgloss.Width(left)+lipgloss.Width(right)+2 > m.width {
		right = sKey.Render("?") + sMuted.Render(" help ")
	}
	return left + strings.Repeat(" ", max(1, m.width-lipgloss.Width(left)-lipgloss.Width(right))) + right
}
