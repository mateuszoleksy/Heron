//go:build !linux

package agent

import (
	"context"
	"errors"
	"time"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

// Collector is only functional on Linux; this stub keeps the package building elsewhere.
type Collector struct{}

// Options configure what the collector captures.
type Options struct {
	DNS bool
}

func NewCollector(string, Options) (*Collector, error) {
	return nil, errors.New("heron-agent requires Linux with eBPF and cgroup v2")
}

func (*Collector) Close() error { return nil }

func (*Collector) Run(context.Context, string, time.Duration, func(*heronv1.FlowBatch)) error {
	return errors.New("unsupported platform")
}
