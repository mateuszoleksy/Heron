package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

type inputMode int

const (
	modeNormal inputMode = iota
	modeFilter
	modeCommand
)

const rowTTL = 2 * time.Minute

// Header is the static part of the top info block.
type Header struct {
	Context string
	Cluster string
}

// Messages fed in from the data source goroutine via tea.Program.Send.
type (
	BatchMsg    struct{ Batch *heronv1.FlowBatch }
	StatusMsg   Status
	ServicesMsg struct{ Services []*heronv1.ServiceInfo }
	tickMsg     time.Time
)

// navState is one entry of the drill-down history (esc goes back).
type navState struct {
	view   viewKind
	focus  focus
	filter string
	cursor string
}

type Model struct {
	hdr      Header
	status   Status
	agg      *Aggregator
	services map[string]*heronv1.ServiceInfo

	nav       navState
	stack     []navState
	namespace string // "" = all

	table Table
	input textinput.Model
	mode  inputMode

	sortBy  sortField
	asc     bool
	paused  bool
	help    bool
	detail  bool
	flash   string
	flashAt time.Time

	// What the table currently shows.
	flowRows []*Row
	svcRows  []*svcRow
	dnsRows  []*DNSRow
	allRows  []*Row

	inspector Inspector
	viewer    *viewerState

	width, height int
	now           func() time.Time
}

func New(h Header) Model {
	in := textinput.New()
	in.Prompt = ""
	in.CharLimit = 128
	return Model{
		hdr:      h,
		status:   Status{Message: "connecting…"},
		agg:      NewAggregator(rowTTL),
		services: map[string]*heronv1.ServiceInfo{},
		input:    in,
		detail:   true,
		sortBy:   sortName, // stable: rows don't reshuffle every tick
		now:      time.Now,
	}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m Model) Init() tea.Cmd { return tick() }

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		return m, nil

	case BatchMsg:
		m.agg.Add(msg.Batch, m.now())
		return m, nil

	case StatusMsg:
		m.status = Status(msg)
		return m, nil

	case ServicesMsg:
		m.services = make(map[string]*heronv1.ServiceInfo, len(msg.Services))
		for _, s := range msg.Services {
			m.services[s.Namespace+"/"+s.Name] = s
		}
		return m, nil

	case tickMsg:
		m.agg.Tick(time.Time(msg))
		if !m.paused {
			m.refresh()
		}
		cmds := []tea.Cmd{tick()}
		// Keep an open viewer fresh: watch a pod recover, follow logs.
		if v := m.viewer; v != nil && !v.loading && m.now().Sub(v.fetchedAt) > v.action.refresh() {
			cmds = append(cmds, m.fetchViewer())
		}
		return m, tea.Batch(cmds...)

	case viewerMsg:
		if v := m.viewer; v != nil && v.action == msg.action && v.ref == msg.ref {
			v.loading, v.fetchedAt, v.err = false, m.now(), msg.err
			if msg.err == nil {
				v.lines = strings.Split(strings.TrimRight(msg.text, "\n"), "\n")
			}
		}
		return m, nil

	case tea.KeyMsg:
		if m.mode != modeNormal {
			return m.updateInput(msg)
		}
		if m.viewer != nil && msg.String() != ":" {
			return m.updateViewer(msg)
		}
		// Fast typing, SSH and pastes can deliver several keys as one
		// message (":dns"). Replay them one by one so ':' still opens the
		// prompt and the rest is typed into it.
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 1 && !msg.Paste {
			var cmds []tea.Cmd
			var next tea.Model = m
			for _, r := range msg.Runes {
				var cmd tea.Cmd
				next, cmd = next.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
				cmds = append(cmds, cmd)
			}
			return next, tea.Batch(cmds...)
		}
		return m.updateNormal(msg)
	}
	return m, nil
}

func (m Model) updateNormal(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?":
		m.help = !m.help
	case "/":
		return m.startInput(modeFilter, m.nav.filter)
	case ":":
		return m.startInput(modeCommand, "")
	case "esc":
		m.back()
	case "enter":
		m.follow()
	case "d":
		m.detail = !m.detail
		m.layout()
	case "D":
		return m, m.openViewer(actDescribe, m.selectionRef())
	case "y":
		return m, m.openViewer(actYAML, m.selectionRef())
	case "l":
		return m, m.openViewer(actLogs, m.selectionRef())
	case "p":
		m.paused = !m.paused
		if m.paused {
			m.setFlash("paused — p to resume")
		} else {
			m.setFlash("resumed")
			m.refresh()
		}
	case "T":
		m.setSort(sortTx)
	case "R":
		m.setSort(sortRx)
	case "N":
		m.setSort(sortName)
	case "H":
		m.setSort(sortHealth)
	default:
		if m.table.Update(msg) {
			if r, ok := m.table.Selected(); ok {
				m.nav.cursor = r.key
			}
		}
	}
	return m, nil
}

func (m Model) startInput(mode inputMode, value string) (tea.Model, tea.Cmd) {
	m.mode = mode
	m.input.SetValue(value)
	m.input.CursorEnd()
	return m, m.input.Focus()
}

func (m Model) updateInput(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		if m.mode == modeFilter {
			m.nav.filter = ""
			m.refresh()
		}
		m.endInput()
		return m, nil
	case "enter":
		val := strings.TrimSpace(m.input.Value())
		mode := m.mode
		m.endInput()
		if mode == modeFilter {
			m.nav.filter = val
			m.refresh()
			return m, nil
		}
		return m.runCommand(val)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.mode == modeFilter { // live filtering
		m.nav.filter = strings.TrimSpace(m.input.Value())
		m.refresh()
	}
	return m, cmd
}

func (m *Model) endInput() {
	m.mode = modeNormal
	m.input.Blur()
}

func (m Model) runCommand(cmd string) (tea.Model, tea.Cmd) {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return m, nil
	}
	switch fields[0] {
	case "q", "q!", "quit", "exit":
		return m, tea.Quit
	case "ns", "namespace":
		if len(fields) < 2 || fields[1] == "all" || fields[1] == "-A" {
			m.namespace = ""
		} else {
			m.namespace = fields[1]
		}
		m.setFlash("namespace: " + orAll(m.namespace))
		m.refresh()
	case "flows", "flow", "fl":
		m.switchView(viewFlows)
	case "svc", "service", "services":
		m.switchView(viewServices)
	case "problems", "problem", "pr":
		m.switchView(viewProblems)
	case "dns":
		m.switchView(viewDNS)
	case "describe", "desc":
		if ref, ok := m.commandRef(fields[1:]); ok {
			return m, m.openViewer(actDescribe, ref)
		}
	case "yaml":
		if ref, ok := m.commandRef(fields[1:]); ok {
			return m, m.openViewer(actYAML, ref)
		}
	case "logs", "log":
		if ref, ok := m.commandRef(fields[1:]); ok {
			return m, m.openViewer(actLogs, ref)
		}
	case "help":
		m.help = true
	default:
		m.setFlash(fmt.Sprintf("unknown command %q — try :flows :svc :problems :ns <name>", fields[0]))
	}
	return m, nil
}

func orAll(ns string) string {
	if ns == "" {
		return "all"
	}
	return ns
}

// switchView jumps to a top-level view and clears the drill-down history.
func (m *Model) switchView(v viewKind) {
	m.viewer = nil
	m.stack = nil
	m.nav = navState{view: v}
	m.help = false
	m.sortBy, m.asc = sortName, false
	if v == viewProblems {
		m.sortBy = sortHealth
	}
	m.table.Reset()
	m.layout()
	m.refresh()
}

func (m *Model) push(n navState) {
	m.stack = append(m.stack, m.nav)
	m.nav = n
	m.table.Reset()
	m.layout()
	m.refresh()
}

// back closes help, then clears the filter, then pops the drill-down stack.
func (m *Model) back() {
	switch {
	case m.help:
		m.help = false
	case m.nav.filter != "":
		m.nav.filter = ""
		m.refresh()
	case len(m.stack) > 0:
		m.nav = m.stack[len(m.stack)-1]
		m.stack = m.stack[:len(m.stack)-1]
		m.layout()
		m.refresh()
	}
}

// follow drills into the selected row: a service, or the far side of a flow.
func (m *Model) follow() {
	if m.nav.view == viewServices {
		if s := m.selectedSvc(); s != nil {
			m.goTo(navState{view: viewFlows, focus: focus{kind: focusSvc, ns: s.Ns, name: s.Name}})
		}
		return
	}
	if m.nav.view == viewDNS {
		// From a lookup to the pod that made it.
		if r := m.selectedDNS(); r != nil {
			m.goTo(navState{view: viewFlows, focus: focus{kind: focusPod, ns: r.Namespace, name: r.Pod}})
		}
		return
	}
	r := m.selectedRow()
	if r == nil {
		return
	}
	target, ok := peerFocus(r)
	// In a service's view, client rows point back at the service itself;
	// the interesting next hop is the client pod.
	if !ok || target == m.nav.focus {
		target, ok = focus{kind: focusPod, ns: r.Namespace, name: r.Pod}, true
	}
	if target == m.nav.focus {
		m.setFlash("already here")
		return
	}
	if !ok {
		m.setFlash(fmt.Sprintf("can't follow %s %s — it isn't a pod or service", kindLabel(r.PeerKind), r.Peer))
		return
	}
	m.goTo(navState{view: viewFlows, focus: target})
}

// peerFocus is the drill-down target for a row's peer, if it has one.
func peerFocus(r *Row) (focus, bool) {
	switch r.PeerKind {
	case heronv1.EndpointKind_ENDPOINT_KIND_POD:
		ns := r.PeerNs
		if ns == "" {
			ns = r.Namespace
		}
		return focus{kind: focusPod, ns: ns, name: r.Peer}, true
	case heronv1.EndpointKind_ENDPOINT_KIND_SERVICE:
		return focus{kind: focusSvc, ns: r.PeerNs, name: r.Peer}, true
	}
	return focus{}, false
}

// goTo pushes n, unless the same place is already in the trail: then it
// returns there, so going around a cycle doesn't grow the history.
func (m *Model) goTo(n navState) {
	for i, s := range m.stack {
		if s.view == n.view && s.focus == n.focus {
			m.nav = s
			m.stack = m.stack[:i]
			m.layout()
			m.refresh()
			return
		}
	}
	m.push(n)
}

func (m *Model) setSort(f sortField) {
	if m.sortBy == f {
		m.asc = !m.asc
	} else {
		m.sortBy, m.asc = f, false
	}
	m.layout()
	m.refresh()
}

func (m *Model) setFlash(s string) {
	m.flash, m.flashAt = s, m.now()
}

func (m *Model) selectedRow() *Row {
	r, ok := m.table.Selected()
	if !ok {
		return nil
	}
	for _, fr := range m.flowRows {
		if fr.RowKey.String() == r.key {
			return fr
		}
	}
	return nil
}

func (m *Model) selectedDNS() *DNSRow {
	r, ok := m.table.Selected()
	if !ok {
		return nil
	}
	for _, d := range m.dnsRows {
		if d.DNSKey.String() == r.key {
			return d
		}
	}
	return nil
}

// dnsInScope applies the drill-down focus, or the namespace when not focused.
func (m *Model) dnsInScope(r *DNSRow) bool {
	f := m.nav.focus
	switch f.kind {
	case focusPod:
		return r.Namespace == f.ns && r.Pod == f.name
	case focusSvc:
		return r.ServerKind == heronv1.EndpointKind_ENDPOINT_KIND_SERVICE && r.ServerNs == f.ns && r.Server == f.name
	}
	return m.namespace == "" || r.Namespace == m.namespace
}

func (m *Model) selectedSvc() *svcRow {
	r, ok := m.table.Selected()
	if !ok {
		return nil
	}
	for _, s := range m.svcRows {
		if s.key() == r.key {
			return s
		}
	}
	return nil
}

// backends returns the backend pod names of a service, from the catalog.
func (m *Model) backends(ns, name string) map[string]bool {
	out := map[string]bool{}
	if info := m.services[ns+"/"+name]; info != nil {
		for _, b := range info.Backends {
			out[b.Pod] = true
		}
	}
	return out
}

// inScope applies the drill-down focus, or the namespace when not focused.
func (m *Model) inScope(r *Row, backends map[string]bool) bool {
	f := m.nav.focus
	switch f.kind {
	case focusPod:
		return r.Namespace == f.ns && r.Pod == f.name
	case focusSvc:
		isClient := r.PeerKind == heronv1.EndpointKind_ENDPOINT_KIND_SERVICE && r.PeerNs == f.ns && r.Peer == f.name
		isBackend := r.Namespace == f.ns && backends[r.Pod] && r.Dir == DirIn
		return isClient || isBackend
	}
	return m.namespace == "" || r.Namespace == m.namespace || r.PeerNs == m.namespace
}

func matches(text, filter string) bool {
	return filter == "" || strings.Contains(strings.ToLower(text), strings.ToLower(filter))
}

// refresh rebuilds the current view's rows.
func (m *Model) refresh() {
	now := m.now()
	m.allRows = m.agg.Rows()
	m.flowRows, m.svcRows, m.dnsRows = nil, nil, nil
	var trs []tableRow

	switch m.nav.view {
	case viewDNS:
		m.table.empty = "no DNS lookups yet"
		for _, r := range m.agg.DNSRows() {
			if m.dnsInScope(r) && matches(dnsText(r), m.nav.filter) {
				m.dnsRows = append(m.dnsRows, r)
			}
		}
		sortDNS(m.dnsRows, m.sortBy, m.asc)
		for _, r := range m.dnsRows {
			trs = append(trs, dnsTableRow(r))
		}

	case viewServices:
		m.table.empty = "no services yet"
		for _, s := range buildServices(m.allRows, m.services) {
			if m.namespace != "" && s.Ns != m.namespace {
				continue
			}
			if !matches(s.Ns+" "+s.Name, m.nav.filter) {
				continue
			}
			m.svcRows = append(m.svcRows, s)
		}
		sortServices(m.svcRows, m.sortBy, m.asc)
		for _, s := range m.svcRows {
			trs = append(trs, svcTableRow(s))
		}

	default:
		var backends map[string]bool
		if m.nav.focus.kind == focusSvc {
			backends = m.backends(m.nav.focus.ns, m.nav.focus.name)
		}
		m.table.empty = "no flows yet — waiting for traffic"
		if m.nav.view == viewProblems {
			m.table.empty = "no problems detected"
		}
		for _, r := range m.allRows {
			if m.nav.view == viewProblems && r.Health.Level == LevelOK {
				continue
			}
			if !m.inScope(r, backends) || !matches(rowText(r), m.nav.filter) {
				continue
			}
			m.flowRows = append(m.flowRows, r)
		}
		sortRows(m.flowRows, m.sortBy, m.asc)
		for _, r := range m.flowRows {
			trs = append(trs, flowTableRow(r, now))
		}
	}
	m.table.SetRows(trs, m.nav.cursor)
	if r, ok := m.table.Selected(); ok {
		m.nav.cursor = r.key
	}
}

// summary aggregates health across all rows for the header.
func (m *Model) summary() (tx, rx float64, bad, warn int, retransPct float64, rstPerSec float64) {
	var w sample
	for _, r := range m.allRows {
		tx += r.TxRate
		rx += r.RxRate
		switch r.Health.Level {
		case LevelBad:
			bad++
		case LevelWarn:
			warn++
		}
		w.add(r.window(healthWindow))
	}
	retransPct = -1
	if w.segs >= minSegs {
		retransPct = float64(w.retrans) / float64(w.segs) * 100
	}
	rstPerSec = float64(w.rstSent+w.rstRecv) / healthWindow
	return
}
