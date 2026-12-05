// heron-agent runs on every node, accounts pod traffic with eBPF and streams
// per-interval flow deltas over gRPC.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/agent"
	"github.com/mateuszoleksy/heron/internal/broadcast"
)

func main() {
	var (
		listen     = flag.String("listen", ":9091", "gRPC listen address")
		cgroupRoot = flag.String("cgroup-root", "/host/sys/fs/cgroup", "host cgroup v2 mount")
		interval   = flag.Duration("interval", time.Second, "flow export interval")
		node       = flag.String("node", os.Getenv("NODE_NAME"), "node name (defaults to $NODE_NAME)")
		dns        = flag.Bool("dns", true, "parse DNS lookups made by pods (names, result codes, latency)")
	)
	flag.Parse()
	if *node == "" {
		*node, _ = os.Hostname()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	collector, err := agent.NewCollector(*cgroupRoot, agent.Options{DNS: *dns})
	if err != nil {
		slog.Error("start collector", "err", err)
		os.Exit(1)
	}
	defer collector.Close()

	batches := broadcast.New[*heronv1.FlowBatch]()

	lis, err := net.Listen("tcp", *listen)
	if err != nil {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
	srv := grpc.NewServer()
	heronv1.RegisterAgentServiceServer(srv, agent.NewServer(batches))
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	go func() {
		if err := collector.Run(ctx, *node, *interval, batches.Publish); err != nil {
			slog.Error("collector stopped", "err", err)
			stop()
		}
	}()

	slog.Info("heron-agent started", "node", *node, "listen", *listen, "cgroup_root", *cgroupRoot)
	if err := srv.Serve(lis); err != nil {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
}
