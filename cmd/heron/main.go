// heron is a k9s-style terminal UI for Kubernetes network flows.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	tea "github.com/charmbracelet/bubbletea"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/kube"
	"github.com/mateuszoleksy/heron/internal/tui"
)

// version is stamped at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	var (
		kubeconfig  = flag.String("kubeconfig", "", "path to kubeconfig (default: $KUBECONFIG or ~/.kube/config)")
		kubeContext = flag.String("context", "", "kubeconfig context (default: current-context)")
		hubNs       = flag.String("hub-namespace", "heron", "namespace where heron-hub runs")
		hubSelector = flag.String("hub-selector", "app.kubernetes.io/name=heron-hub", "label selector of the hub pod")
		hubPort     = flag.Int("hub-port", 9090, "hub gRPC port")
		hubAddr     = flag.String("hub-addr", "", "connect to this hub address directly instead of port-forwarding")
		demo        = flag.Bool("demo", false, "show synthetic data; no cluster needed")
		showVersion = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("heron", version)
		return
	}

	if err := run(*kubeconfig, *kubeContext, *hubNs, *hubSelector, *hubPort, *hubAddr, *demo); err != nil {
		fmt.Fprintln(os.Stderr, "heron:", err)
		os.Exit(1)
	}
}

func run(kubeconfig, kubeContext, hubNs, hubSelector string, hubPort int, hubAddr string, demo bool) error {
	var (
		src tui.Source
		hdr tui.Header
		dsc tui.Inspector
	)
	if demo {
		src = tui.DemoSource{}
		hdr = tui.Header{Context: "demo", Cluster: "synthetic"}
		dsc = tui.DemoInspector{}
	} else {
		kc, err := kube.Load(kube.Options{Kubeconfig: kubeconfig, Context: kubeContext})
		if err != nil {
			return err
		}
		src = &tui.HubSource{Kube: kc, Namespace: hubNs, Selector: hubSelector, AgentSelector: "app.kubernetes.io/name=heron-agent", Port: hubPort, Addr: hubAddr}
		hdr = tui.Header{Context: kc.Context, Cluster: kc.Server}
		dsc = kc
	}

	p := tea.NewProgram(tui.New(hdr).WithInspector(dsc), tea.WithAltScreen())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go src.Run(ctx, programSink{p})

	_, err := p.Run()
	return err
}

// programSink forwards source events into the Bubble Tea event loop.
type programSink struct{ p *tea.Program }

func (s programSink) Batch(b *heronv1.FlowBatch)           { s.p.Send(tui.BatchMsg{Batch: b}) }
func (s programSink) Status(st tui.Status)                 { s.p.Send(tui.StatusMsg(st)) }
func (s programSink) Services(svcs []*heronv1.ServiceInfo) { s.p.Send(tui.ServicesMsg{Services: svcs}) }
