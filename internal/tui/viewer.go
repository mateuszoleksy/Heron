package tui

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/mateuszoleksy/heron/internal/kube"
)

// Inspector reads resources with the user's kubeconfig; *kube.Client
// implements it.
type Inspector interface {
	Describe(ctx context.Context, ref kube.Ref) (string, error)
	YAML(ctx context.Context, ref kube.Ref) (string, error)
	Logs(ctx context.Context, namespace, pod string, tail int64) (string, error)
}

type viewAction int

const (
	actDescribe viewAction = iota
	actYAML
	actLogs
)

func (a viewAction) String() string {
	switch a {
	case actYAML:
		return "yaml"
	case actLogs:
		return "logs"
	}
	return "describe"
}

func (a viewAction) refresh() time.Duration {
	if a == actLogs {
		return 2 * time.Second
	}
	return 5 * time.Second
}

const logTail = 200

type viewerState struct {
	action    viewAction
	ref       kube.Ref
	lines     []string
	err       error
	loading   bool
	fetchedAt time.Time
	scroll    int
	maxScroll int  // set by the renderer, which knows the wrapped height
	follow    bool // stick to the bottom (newest log lines, describe's Events)
}

// startsAtBottom: describe ends with state, conditions and Events, and logs
// with the newest lines; that's what you open them for. YAML reads top-down.
func (a viewAction) startsAtBottom() bool { return a != actYAML }

type viewerMsg struct {
	action viewAction
	ref    kube.Ref
	text   string
	err    error
}

// WithInspector enables describe, YAML and logs (D, y, l).
func (m Model) WithInspector(i Inspector) Model {
	m.inspector = i
	return m
}

func isPod(r kube.Ref) bool {
	switch strings.ToLower(r.Resource) {
	case "pod", "pods", "po":
		return true
	}
	return false
}

func (m *Model) fetchViewer() tea.Cmd {
	v, in := m.viewer, m.inspector
	if v == nil || in == nil {
		return nil
	}
	v.loading = true
	action, ref := v.action, v.ref
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var text string
		var err error
		switch action {
		case actYAML:
			text, err = in.YAML(ctx, ref)
		case actLogs:
			text, err = in.Logs(ctx, ref.Namespace, ref.Name, logTail)
		default:
			text, err = in.Describe(ctx, ref)
		}
		return viewerMsg{action: action, ref: ref, text: text, err: err}
	}
}

func (m *Model) openViewer(action viewAction, ref kube.Ref) tea.Cmd {
	if m.inspector == nil {
		m.setFlash(action.String() + " needs a cluster connection")
		return nil
	}
	if ref.Name == "" {
		m.setFlash("nothing to " + action.String() + " here")
		return nil
	}
	if action == actLogs && !isPod(ref) {
		m.setFlash("logs are for pods — " + ref.Resource + " has none")
		return nil
	}
	m.help = false
	m.viewer = &viewerState{action: action, ref: ref, follow: action.startsAtBottom()}
	return m.fetchViewer()
}

// selectionRef is the resource behind the selected row.
func (m *Model) selectionRef() kube.Ref {
	switch m.nav.view {
	case viewServices:
		if s := m.selectedSvc(); s != nil {
			return kube.Ref{Resource: "service", Namespace: s.Ns, Name: s.Name}
		}
	case viewDNS:
		if r := m.selectedDNS(); r != nil {
			return kube.Ref{Resource: "pod", Namespace: r.Namespace, Name: r.Pod}
		}
	default:
		if r := m.selectedRow(); r != nil && r.Namespace != "" {
			return kube.Ref{Resource: "pod", Namespace: r.Namespace, Name: r.Pod}
		}
	}
	return kube.Ref{}
}

// parseRef understands kubectl-ish arguments:
//
//	web-123                   pod in the current namespace
//	deploy/web  deploy web    a kind and a name
//	deploy/shop/web           kind, namespace and name
//	shop/web-123              namespace/pod (when the first part isn't a kind)
//	... -n shop               explicit namespace
func parseRef(args []string, defaultNs string) (kube.Ref, error) {
	ref := kube.Ref{Resource: "pod", Namespace: defaultNs}
	var rest []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" || a == "--namespace":
			if i+1 >= len(args) {
				return ref, fmt.Errorf("%s needs a namespace", a)
			}
			ref.Namespace = args[i+1]
			i++
		case strings.HasPrefix(a, "--namespace="):
			ref.Namespace = strings.TrimPrefix(a, "--namespace=")
		default:
			rest = append(rest, a)
		}
	}
	explicitNs := ref.Namespace != defaultNs
	setNs := func(ns string) {
		if !explicitNs {
			ref.Namespace = ns
		}
	}
	switch len(rest) {
	case 1:
		parts := strings.Split(rest[0], "/")
		switch len(parts) {
		case 1:
			ref.Name = parts[0]
		case 2:
			if knownKind(parts[0]) {
				ref.Resource, ref.Name = parts[0], parts[1]
			} else {
				setNs(parts[0])
				ref.Name = parts[1]
			}
		case 3:
			ref.Resource, ref.Name = parts[0], parts[2]
			setNs(parts[1])
		default:
			return ref, fmt.Errorf("can't parse %q", rest[0])
		}
	case 2:
		ref.Resource = rest[0]
		if ns, name, ok := strings.Cut(rest[1], "/"); ok {
			setNs(ns)
			ref.Name = name
		} else {
			ref.Name = rest[1]
		}
	default:
		return ref, fmt.Errorf("usage: <name> | <kind>/<name> | <kind> <name> [-n namespace]")
	}
	switch {
	case clusterScoped(ref.Resource):
		ref.Namespace = "" // kube resolves the scope anyway; this keeps titles honest
	case ref.Namespace == "":
		ref.Namespace = "default"
	}
	return ref, nil
}

func clusterScoped(kind string) bool {
	switch strings.ToLower(kind) {
	case "no", "node", "nodes", "ns", "namespace", "namespaces", "pv", "persistentvolume", "persistentvolumes",
		"clusterrole", "clusterroles", "clusterrolebinding", "clusterrolebindings", "crd",
		"customresourcedefinition", "customresourcedefinitions", "sc", "storageclass", "storageclasses",
		"ingressclass", "ingressclasses", "priorityclass", "priorityclasses":
		return true
	}
	return false
}

// knownKind recognises common kinds and short names so "deploy/web" isn't
// read as namespace "deploy". Unknown kinds still work as "<kind> <name>".
func knownKind(s string) bool {
	switch strings.ToLower(s) {
	case "po", "pod", "pods", "svc", "service", "services", "deploy", "deployment", "deployments",
		"ds", "daemonset", "daemonsets", "sts", "statefulset", "statefulsets", "rs", "replicaset", "replicasets",
		"job", "jobs", "cj", "cronjob", "cronjobs", "no", "node", "nodes", "ns", "namespace", "namespaces",
		"cm", "configmap", "configmaps", "secret", "secrets", "sa", "serviceaccount", "serviceaccounts",
		"ing", "ingress", "ingresses", "netpol", "networkpolicy", "networkpolicies", "ep", "endpoints",
		"endpointslice", "endpointslices", "pvc", "pv", "hpa", "pdb", "role", "rolebinding",
		"clusterrole", "clusterrolebinding", "crd", "event", "events", "ev":
		return true
	}
	return false
}

func (m *Model) commandRef(args []string) (kube.Ref, bool) {
	if len(args) == 0 {
		ref := m.selectionRef()
		if ref.Name == "" {
			m.setFlash("select a row, or give a resource: :describe deploy/web")
			return ref, false
		}
		return ref, true
	}
	ref, err := parseRef(args, m.namespace)
	if err != nil {
		m.setFlash(err.Error())
		return ref, false
	}
	return ref, true
}

func (m Model) updateViewer(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.viewer
	page := max(1, m.table.height/2)
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q":
		m.viewer = nil
		return m, nil
	case "r":
		return m, m.fetchViewer()
	case "D":
		return m, m.openViewer(actDescribe, v.ref)
	case "y":
		return m, m.openViewer(actYAML, v.ref)
	case "l":
		return m, m.openViewer(actLogs, v.ref)
	case "j", "down":
		v.scroll++
	case "k", "up":
		v.scroll--
	case "ctrl+d", "pgdown", " ":
		v.scroll += page
	case "ctrl+u", "pgup":
		v.scroll -= page
	case "g", "home":
		v.scroll = 0
	case "G", "end":
		v.scroll = 1 << 30
	}
	v.scroll = max(0, min(v.scroll, v.maxScroll))
	// Stay at the bottom across refreshes while you're there; scrolling up stops it.
	v.follow = v.action.startsAtBottom() && v.scroll >= v.maxScroll
	return m, nil
}

var (
	reYAMLKey     = regexp.MustCompile(`^(\s*-?\s*)([\w./-]+:)(.*)$`)
	reDescribeKey = regexp.MustCompile(`^(\s*)([A-Z][\w ./-]*:)(.*)$`)
	reBad         = regexp.MustCompile(`(?i)(backoff|crashloop|errimagepull|oomkilled|failed|unhealthy|evicted|\berror\b|panic|fatal)`)
	reWarn        = regexp.MustCompile(`(?i)(warning|\bwarn\b|not ready|pending)`)
)

func styleLine(action viewAction, l string) string {
	switch {
	case reBad.MatchString(l):
		return sBad.UnsetBold().Render(l)
	case reWarn.MatchString(l):
		return sWarn.UnsetBold().Render(l)
	}
	switch action {
	case actYAML:
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			return sMuted.Render(l)
		}
		if mm := reYAMLKey.FindStringSubmatch(l); mm != nil {
			return mm[1] + sLabel.Render(mm[2]) + sText.Render(mm[3])
		}
	case actDescribe:
		if mm := reDescribeKey.FindStringSubmatch(l); mm != nil {
			return mm[1] + sLabel.Render(mm[2]) + sText.Render(mm[3])
		}
	}
	return sText.Render(l)
}

// viewViewer fills the table area with the resource text.
func (m Model) viewViewer() string {
	v := m.viewer
	width, h := m.width-4, m.table.height+1
	var raw []string
	switch {
	case v.err != nil && len(v.lines) == 0:
		raw = []string{"✖ " + v.err.Error()}
	case v.lines == nil:
		raw = []string{"loading…"}
	case len(v.lines) == 0:
		raw = []string{"(empty)"}
	default:
		for _, l := range v.lines {
			l = strings.ReplaceAll(ansi.Strip(l), "\t", "    ")
			raw = append(raw, strings.Split(ansi.Hardwrap(l, width, true), "\n")...)
		}
	}
	// v is shared state: remember where we are so keys scroll from here.
	v.maxScroll = max(0, len(raw)-h)
	if v.follow {
		v.scroll = v.maxScroll
	}
	v.scroll = min(v.scroll, v.maxScroll)
	out := make([]string, 0, h)
	for _, l := range raw[v.scroll:min(len(raw), v.scroll+h)] {
		out = append(out, fit(" "+styleLine(v.action, l), m.width-2, false))
	}
	for len(out) < h {
		out = append(out, "")
	}
	return strings.Join(out, "\n")
}

func (m Model) viewerTitle() string {
	v := m.viewer
	t := sBrand.Render(" "+v.action.String()+" ") + sLabel.Render(v.ref.String()+" ")
	if v.loading {
		t += sMuted.Render("refreshing… ")
	} else if v.err != nil && len(v.lines) > 0 {
		t += sWarn.Render("stale: " + v.err.Error() + " ")
	}
	return t
}

func (m Model) viewerHints() string {
	h := " j/k scroll · g/G top/bottom · D describe · y yaml"
	if isPod(m.viewer.ref) {
		h += " · l logs"
	}
	return sMuted.Render(h + " · r reload · esc close ")
}
