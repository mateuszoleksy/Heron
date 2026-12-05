package agent

import (
	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
	"github.com/mateuszoleksy/heron/internal/broadcast"
)

// Server streams the collector's batches to any connected hub.
type Server struct {
	heronv1.UnimplementedAgentServiceServer
	batches *broadcast.Broadcaster[*heronv1.FlowBatch]
}

func NewServer(b *broadcast.Broadcaster[*heronv1.FlowBatch]) *Server {
	return &Server{batches: b}
}

func (s *Server) StreamFlows(_ *heronv1.StreamFlowsRequest, stream heronv1.AgentService_StreamFlowsServer) error {
	ch, cancel := s.batches.Subscribe(64)
	defer cancel()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case b, ok := <-ch:
			if !ok {
				return nil
			}
			if err := stream.Send(b); err != nil {
				return err
			}
		}
	}
}
