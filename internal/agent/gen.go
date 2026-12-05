package agent

// Bindings are committed, so a plain `go build` needs no clang. Regenerate with `make bpf`.
//go:generate go tool bpf2go -tags linux -target bpfel -type flow_key -type flow_stats -type dns_event heron ../../bpf/heron.bpf.c -- -I../../bpf/headers -O2 -g -Wall -Werror
