# Heron

A k9s-style terminal UI for Kubernetes network traffic, powered by eBPF.

```
 ┌── node (DaemonSet) ───────────────────────┐
 │ cgroup_skb ingress/egress (eBPF)          │   flows: LRU hash keyed by
 │        │ BPF maps                          │   pod cgroup + local/remote
 │ heron-agent ── gRPC StreamFlows :9091     │   addr:port + proto
 └────────┬──────────────────────────────────┘
          │ one stream per node
 ┌────────▼──────────────────────────────────┐
 │ heron-hub (Deployment)                    │   informers: pod UID / IP → pod,
 │  fan-in · k8s enrichment · fan-out :9090  │   ClusterIP → service, IP → node
 └────────┬──────────────────────────────────┘
          │ kube port-forward (your kubeconfig)
 ┌────────▼────────┐
 │ heron (TUI)     │   Bubble Tea
 └─────────────────┘
```

## Demo

<img width="1710" height="915" alt="image" src="https://github.com/user-attachments/assets/400ec7cc-2539-4f35-a5ee-93e017abf497" />


## How it works

- **Agent** (`cmd/heron-agent`): attaches two `cgroup_skb` programs to the
  root cgroup v2. They work the same on any CNI and give each packet's pod
  identity through its cgroup id. Only cgroups found under `kubepods`
  are counted. The agent discovers them by walking the host cgroup fs, so it
  needs no API-server access. Loopback traffic (for example app ↔ sidecar) is
  ignored. Every second it reads the flow map, computes deltas and streams them out.
- **TCP health** comes from the same hooks, without tracepoints:
  - retransmits, segment counts and smoothed RTT from `bpf_tcp_sock()`
  - resets from the RST flag
  - connect latency from our SYN to the peer's SYN-ACK
  - *refused* connects: a RST received while our SYN is outstanding
  - connect *timeouts*: SYNs the agent sweeps after 10s without an answer
- **Hub** (`cmd/heron-hub`): watches pods, services, nodes and
  EndpointSlices, connects to every agent pod, enriches flows (pod UID →
  `ns/name`, ClusterIP → `svc`, node IP → `node`, otherwise `ext`) and serves
  them on one gRPC endpoint, together with a catalog of Services and their
  backends. Heron's own traffic (hub ↔ agents, hub ↔ API server) and its
  Service are hidden. Pass `--hide-selector=""` to see them, or use another
  selector to hide other infrastructure.
- **TUI** (`cmd/heron`): reads your current kubeconfig context and
  port-forwards to the hub, the same way kubectl does. It merges flows into one
  row per conversation, so ephemeral client ports are collapsed, and shows rates.

Traffic to a Service shows up as `pod → svc/name`, because the egress hook
runs in the pod's network namespace before kube-proxy DNAT.

## Install

Requirements: Linux nodes with cgroup v2 and a kernel ≥ 5.8 with BTF.

```sh
# cluster side: agent DaemonSet + hub, images from GHCR (tag :main)
kubectl apply -k 'https://github.com/mateuszoleksy/Heron//deploy/base?ref=main'

# laptop side: the TUI. Download from the GitHub releases page, or:
go install github.com/mateuszoleksy/heron/cmd/heron@latest
heron                      # current kubeconfig context
heron --context my-cluster
```

To pin a release instead of `main`, use `?ref=v0.1.0` and set the images to
`ghcr.io/mateuszoleksy/heron-agent:0.1.0` and `ghcr.io/mateuszoleksy/heron-hub:0.1.0`
(`kustomize edit set image …`).

## Development

```sh
make demo                 # TUI on synthetic data, no cluster needed
make test                 # unit tests
make build                # bin/heron (+ linux agent/hub binaries)
make redeploy             # build :dev images, deploy them (deploy/dev), restart pods
make run                  # TUI against the current context
make traffic              # demo workload in namespace heron-demo
```

Rancher Desktop (moby) and Docker Desktop share locally built images with the
cluster. On kind, run
`kind load docker-image ghcr.io/mateuszoleksy/heron-agent:dev ghcr.io/mateuszoleksy/heron-hub:dev`
first.

## CI and releases

| Trigger | What happens |
|---|---|
| pull request, push to `main` | gofmt, vet, `go test -race`, builds for Linux and macOS, manifests render (`ci.yml`) |
| push to `main` | images `ghcr.io/mateuszoleksy/heron-{agent,hub}:main` and `:sha-<commit>`, for amd64 and arm64 (`release.yml`) |
| tag `v1.2.3` | images `:1.2.3`, `:1.2`, `:latest`, plus a GitHub release with `heron` binaries for macOS and Linux (amd64 and arm64) and checksums |

To cut a release from `main`:

```sh
git tag v0.1.0 && git push origin v0.1.0
```

### Demo traffic

`make traffic` deploys a small app into the `heron-demo` namespace that
produces every kind of flow Heron shows:
- web traffic through a Service with 2 backends
- Redis traffic and DNS lookups
- HTTPS to the internet (`ext`)
- a refused connection
- a connection that times out because a NetworkPolicy drops it

`make traffic-down` removes it.

## Views

| View | What it shows |
|---|---|
| `:flows` | One row per conversation, with a 12s trend, RTT, retransmit % and resets. Rows are colored by health. |
| `:svc` | Services with their client count, ready/total backends, traffic, connect latency and health. Services with no traffic are dimmed. |
| `:problems` | Only unhealthy conversations, worst first. |

Press **enter** to follow. On a flow it opens the peer: the peer's pod, or for
a Service its clients plus its backends' inbound side. On a service it opens
that Service. **esc** goes back one level, and the breadcrumbs at the bottom
show where you are. If a flow's peer is the service you're already looking at,
enter opens the client pod instead. Following back to something already in the
trail returns to it rather than adding a copy, so going around a cycle like
`svc → pod → svc` doesn't keep growing the history.

The **detail pane** (`d`) floats over the table as an overlay, so the table always uses the full window height. It sits at the bottom and moves to the top when it would hide the selected row. It shows the selected flow from both ends:
- For a pod peer: what the peer received compared with what we sent. A large
  gap means loss on the way.
- For a Service peer: what each backend received from this pod.
- For a pod reached through a Service: this backend's share of the client's traffic.

### Health

Health is judged over the last 10s.

| | Meaning |
|---|---|
| `·` ok | nothing notable |
| `▲` warn | retransmits ≥1%, resets, RTT >50ms in-cluster (>300ms external), connect >200ms (>1s external) |
| `✖` bad | retransmits ≥5%, refused connects or connect timeouts |

## Keys

| Key | Action |
|---|---|
| `j`/`k`, `↑`/`↓`, `g`/`G`, `ctrl+d`/`ctrl+u` | navigate |
| `enter` / `esc` | follow / back |
| `d` | toggle the detail pane |
| `/` | live filter, `esc` clears |
| `:flows` `:svc` `:problems` | switch view |
| `:ns <name>`, `:ns all` | namespace scope |
| `T` `R` `N` `H` | sort by TX, RX, name, health (press again to reverse) |
| `p` | pause |
| `?` | help |
| `q`, `:q` | quit |

## Code layout

| Path | What |
|---|---|
| `proto/heron/v1/heron.proto` | agent and hub API (`make proto`) |
| `bpf/heron.bpf.c` | eBPF program; `make bpf` regenerates `internal/agent/heron_bpfel.{go,o}` (needs clang with the BPF target; on macOS use `brew install llvm`) |
| `bpf/headers` | vendored libbpf v1.5.0 / UAPI headers |
| `internal/agent` | cgroup discovery, map polling, gRPC stream |
| `internal/hub` | enrichment, agent pool, subscriptions |
| `internal/tui` | Bubble Tea model, aggregation, demo source |
| `deploy/base` | manifests using the GHCR images; `deploy/dev` overlays them with the local `:dev` images |

## Roadmap

- Drops with kernel drop reasons (`skb/kfree_skb`)
- DNS latency and errors
- Server-side namespace filters and per-user RBAC (SubjectAccessReview) in the hub
- Rewind: step back through a few minutes of history kept by the agents
- Generate a NetworkPolicy from observed traffic
- A k9s plugin to open Heron scoped to the selected pod
- Server-side RST for connections to closed ports (sent by the kernel's control socket, so not attributed to a pod yet)
- Narrower capabilities instead of `privileged`
