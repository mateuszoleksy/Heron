package hub

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	corelisters "k8s.io/client-go/listers/core/v1"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const (
	reconcileInterval = 5 * time.Second
	reconnectBackoff  = 2 * time.Second
)

// AgentPool keeps one streaming connection per running agent pod.
type AgentPool struct {
	pods     corelisters.PodNamespaceLister
	selector labels.Selector
	port     int
	onBatch  func(*heronv1.FlowBatch)

	mu    sync.Mutex
	conns map[string]*agentConn // by pod name
}

type agentConn struct {
	node, addr string
	cancel     context.CancelFunc

	mu        sync.Mutex
	connected bool
	err       string
}

func NewAgentPool(pods corelisters.PodNamespaceLister, selector labels.Selector, port int, onBatch func(*heronv1.FlowBatch)) *AgentPool {
	return &AgentPool{pods: pods, selector: selector, port: port, onBatch: onBatch, conns: map[string]*agentConn{}}
}

func (p *AgentPool) Run(ctx context.Context) {
	t := time.NewTicker(reconcileInterval)
	defer t.Stop()
	for {
		p.reconcile(ctx)
		select {
		case <-ctx.Done():
			p.mu.Lock()
			for _, c := range p.conns {
				c.cancel()
			}
			p.mu.Unlock()
			return
		case <-t.C:
		}
	}
}

func (p *AgentPool) reconcile(ctx context.Context) {
	pods, err := p.pods.List(p.selector)
	if err != nil {
		slog.Warn("list agent pods", "err", err)
		return
	}
	desired := map[string]*corev1.Pod{}
	for _, pod := range pods {
		if pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" && pod.DeletionTimestamp == nil {
			desired[pod.Name] = pod
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for name, c := range p.conns {
		pod, ok := desired[name]
		if !ok || c.addr != p.addr(pod) {
			c.cancel()
			delete(p.conns, name)
		}
	}
	for name, pod := range desired {
		if _, ok := p.conns[name]; ok {
			continue
		}
		cctx, cancel := context.WithCancel(ctx)
		c := &agentConn{node: pod.Spec.NodeName, addr: p.addr(pod), cancel: cancel}
		p.conns[name] = c
		go c.run(cctx, p.onBatch)
	}
}

func (p *AgentPool) addr(pod *corev1.Pod) string {
	return net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(p.port))
}

func (c *agentConn) setState(connected bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected = connected
	c.err = ""
	if err != nil {
		c.err = err.Error()
	}
}

func (c *agentConn) run(ctx context.Context, onBatch func(*heronv1.FlowBatch)) {
	for ctx.Err() == nil {
		err := c.stream(ctx, onBatch)
		c.setState(false, err)
		if ctx.Err() == nil {
			slog.Warn("agent stream ended", "node", c.node, "addr", c.addr, "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(reconnectBackoff):
		}
	}
}

func (c *agentConn) stream(ctx context.Context, onBatch func(*heronv1.FlowBatch)) error {
	conn, err := grpc.NewClient(c.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	stream, err := heronv1.NewAgentServiceClient(conn).StreamFlows(ctx, &heronv1.StreamFlowsRequest{})
	if err != nil {
		return err
	}
	for {
		b, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("recv: %w", err)
		}
		c.setState(true, nil)
		if b.Node == "" {
			b.Node = c.node
		}
		onBatch(b)
	}
}

func (p *AgentPool) Status() []*heronv1.AgentStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*heronv1.AgentStatus, 0, len(p.conns))
	for _, c := range p.conns {
		c.mu.Lock()
		out = append(out, &heronv1.AgentStatus{Node: c.node, Address: c.addr, Connected: c.connected, Error: c.err})
		c.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Node < out[j].Node })
	return out
}
