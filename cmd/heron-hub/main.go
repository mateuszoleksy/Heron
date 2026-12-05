// heron-hub fans in all heron-agents, enriches flows with Kubernetes metadata
// and serves them to clients over a single gRPC endpoint.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/broadcast"
	"github.com/mateuszoleksy/heron/internal/hub"
)

func main() {
	var (
		listen        = flag.String("listen", ":9090", "gRPC listen address")
		namespace     = flag.String("namespace", envOr("POD_NAMESPACE", "heron"), "namespace of the agent pods")
		agentSelector = flag.String("agent-selector", "app.kubernetes.io/name=heron-agent", "label selector of agent pods")
		agentPort     = flag.Int("agent-port", 9091, "agent gRPC port")
		kubeconfig    = flag.String("kubeconfig", "", "kubeconfig for out-of-cluster development")
		hide          = flag.String("hide-selector", "app.kubernetes.io/part-of=heron", "drop traffic of pods matching this label selector (empty = show everything)")
	)
	flag.Parse()

	if err := run(*listen, *namespace, *agentSelector, *agentPort, *kubeconfig, *hide); err != nil {
		slog.Error("heron-hub", "err", err)
		os.Exit(1)
	}
}

func run(listen, namespace, agentSelector string, agentPort int, kubeconfig, hide string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := restConfig(kubeconfig)
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	selector, err := labels.Parse(agentSelector)
	if err != nil {
		return err
	}

	factory := informers.NewSharedInformerFactory(cs, 0)
	enricher, err := hub.NewEnricher(factory)
	if err != nil {
		return err
	}
	if enricher.Hide, err = labels.Parse(hide); err != nil {
		return fmt.Errorf("--hide-selector: %w", err)
	}
	catalog, err := hub.NewCatalog(factory)
	if err != nil {
		return err
	}
	catalog.Hide = enricher.Hide
	podLister := factory.Core().V1().Pods().Lister()
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), enricher.HasSynced, catalog.HasSynced) {
		return ctx.Err()
	}

	batches := broadcast.New[*heronv1.FlowBatch]()
	pool := hub.NewAgentPool(podLister.Pods(namespace), selector, agentPort, func(b *heronv1.FlowBatch) {
		batches.Publish(enricher.EnrichBatch(b))
	})
	go pool.Run(ctx)

	lis, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	srv := grpc.NewServer()
	heronv1.RegisterHubServiceServer(srv, hub.NewServer(batches, pool.Status, catalog))
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	slog.Info("heron-hub started", "listen", listen, "agent_namespace", namespace)
	return srv.Serve(lis)
}

func restConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig == "" {
		if cfg, err := rest.InClusterConfig(); err == nil {
			return cfg, nil
		}
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
