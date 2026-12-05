package hub

import (
	"context"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/broadcast"
)

// Server exposes enriched flows to clients.
type Server struct {
	heronv1.UnimplementedHubServiceServer
	batches *broadcast.Broadcaster[*heronv1.FlowBatch]
	agents  func() []*heronv1.AgentStatus
	catalog *Catalog
}

func NewServer(b *broadcast.Broadcaster[*heronv1.FlowBatch], agents func() []*heronv1.AgentStatus, catalog *Catalog) *Server {
	return &Server{batches: b, agents: agents, catalog: catalog}
}

func (s *Server) ListServices(context.Context, *heronv1.ListServicesRequest) (*heronv1.ListServicesResponse, error) {
	svcs, err := s.catalog.List()
	if err != nil {
		return nil, err
	}
	return &heronv1.ListServicesResponse{Services: svcs}, nil
}

func (s *Server) Subscribe(req *heronv1.SubscribeRequest, stream heronv1.HubService_SubscribeServer) error {
	ns := make(map[string]bool, len(req.Namespaces))
	for _, n := range req.Namespaces {
		ns[n] = true
	}
	ch, cancel := s.batches.Subscribe(256)
	defer cancel()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case b, ok := <-ch:
			if !ok {
				return nil
			}
			if b = filterBatch(b, ns); b == nil {
				continue
			}
			if err := stream.Send(b); err != nil {
				return err
			}
		}
	}
}

func (s *Server) ListAgents(context.Context, *heronv1.ListAgentsRequest) (*heronv1.ListAgentsResponse, error) {
	return &heronv1.ListAgentsResponse{Agents: s.agents()}, nil
}

// filterBatch returns a batch containing only flows touching namespaces, or
// nil if none match. The input batch is shared between subscribers and is
// never modified.
func filterBatch(b *heronv1.FlowBatch, namespaces map[string]bool) *heronv1.FlowBatch {
	if len(b.Flows) == 0 {
		return nil
	}
	if len(namespaces) == 0 {
		return b
	}
	var flows []*heronv1.Flow
	for _, f := range b.Flows {
		if namespaces[f.GetLocal().GetNamespace()] || namespaces[f.GetRemote().GetNamespace()] {
			flows = append(flows, f)
		}
	}
	if len(flows) == 0 {
		return nil
	}
	return &heronv1.FlowBatch{
		Node:              b.Node,
		TimestampUnixNano: b.TimestampUnixNano,
		IntervalNano:      b.IntervalNano,
		Flows:             flows,
	}
}
