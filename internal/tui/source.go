package tui

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/kube"
)

// Status describes the connection to the data source, shown in the header.
type Status struct {
	Connected bool
	Message   string
	Agents    int // connected agents
	AgentsAll int
	Warning   string // e.g. agent pods that can't start
}

// Sink receives everything a Source produces.
type Sink interface {
	Batch(*heronv1.FlowBatch)
	Status(Status)
	Services([]*heronv1.ServiceInfo)
}

// Source produces data until ctx is cancelled.
type Source interface {
	Run(ctx context.Context, sink Sink)
}

// HubSource connects to heron-hub, either directly (Addr) or via a kube
// port-forward, and reconnects on failure.
type HubSource struct {
	Kube          *kube.Client
	Namespace     string
	Selector      string
	AgentSelector string // agent pods, checked for trouble (ImagePullBackOff, ...)
	Port          int
	Addr          string // if set, skip port-forwarding
}

// agentTrouble describes agent pods that aren't running, if any.
func (s *HubSource) agentTrouble(ctx context.Context) string {
	if s.Kube == nil || s.AgentSelector == "" {
		return ""
	}
	trouble, err := s.Kube.PodTrouble(ctx, s.Namespace, s.AgentSelector)
	if err != nil || len(trouble) == 0 {
		return ""
	}
	msg := fmt.Sprintf("%d agent pod(s) not running — %s", len(trouble), trouble[0])
	return msg
}

const retryDelay = 3 * time.Second

func (s *HubSource) Run(ctx context.Context, sink Sink) {
	for ctx.Err() == nil {
		err := s.once(ctx, sink)
		if ctx.Err() != nil {
			return
		}
		sink.Status(Status{Message: fmt.Sprintf("%v (retrying)", err)})
		select {
		case <-ctx.Done():
		case <-time.After(retryDelay):
		}
	}
}

func (s *HubSource) once(ctx context.Context, sink Sink) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	addr, via := s.Addr, s.Addr
	var fwDone <-chan error
	if addr == "" {
		sink.Status(Status{Message: "port-forwarding to hub…"})
		port, pod, done, err := s.Kube.PortForward(ctx, s.Namespace, s.Selector, s.Port)
		if err != nil {
			return err
		}
		addr, via, fwDone = "127.0.0.1:"+strconv.Itoa(port), s.Namespace+"/"+pod, done
	}

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	client := heronv1.NewHubServiceClient(conn)

	stream, err := client.Subscribe(ctx, &heronv1.SubscribeRequest{})
	if err != nil {
		return err
	}

	errCh := make(chan error, 2)
	if fwDone != nil {
		go func() { errCh <- fmt.Errorf("port-forward: %v", <-fwDone) }()
	}
	go s.poll(ctx, client, via, sink)
	go func() {
		for {
			b, err := stream.Recv()
			if err != nil {
				errCh <- err
				return
			}
			sink.Batch(b)
		}
	}()
	return <-errCh
}

// poll refreshes agent status and the service catalog.
func (s *HubSource) poll(ctx context.Context, client heronv1.HubServiceClient, via string, sink Sink) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if resp, err := client.ListAgents(ctx, &heronv1.ListAgentsRequest{}); err == nil {
			st := Status{Connected: true, Message: via, AgentsAll: len(resp.Agents), Warning: s.agentTrouble(ctx)}
			for _, a := range resp.Agents {
				if a.Connected {
					st.Agents++
				}
			}
			sink.Status(st)
		}
		if resp, err := client.ListServices(ctx, &heronv1.ListServicesRequest{}); err == nil {
			sink.Services(resp.Services)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
