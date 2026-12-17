# Heron

A k9s-style terminal UI for Kubernetes network traffic, powered by eBPF.

<img width="1710" height="915" alt="Heron screenshot" src="https://github.com/user-attachments/assets/400ec7cc-2539-4f35-a5ee-93e017abf497" />

See who talks to whom in your cluster, how much, and how healthy it is:
throughput, RTT, retransmits, resets, refused/timed-out connects and DNS
errors, per pod and per Service. Works on any CNI.

## Install

Requires Linux nodes with cgroup v2 and kernel ≥ 5.8 with BTF.

```sh
# cluster: agent DaemonSet + hub
kubectl apply -k 'https://github.com/mateuszoleksy/Heron//deploy/base?ref=main'

# laptop: the TUI (or download from GitHub releases)
go install github.com/mateuszoleksy/heron/cmd/heron@latest
heron                       # current kubeconfig context
heron --context my-cluster
```

To pin a release, use `?ref=v0.1.0` and the `:0.1.0` images
(`kustomize edit set image …`).

## How it works

```
 heron-agent (DaemonSet)  eBPF cgroup_skb hooks → per-pod flows, TCP health, DNS
        │ gRPC
 heron-hub (Deployment)   merges all nodes, adds pod / service / node names
        │ kube port-forward
 heron (TUI)              Bubble Tea, on your laptop
```

- The **agent** counts traffic per pod and tracks TCP health and DNS lookups.
  DNS (UDP 53) is the only payload it reads; disable with `--dns=false`.
- The **hub** labels each endpoint as a pod, `svc`, `node` or `ext`, and hides
  Heron's own traffic (`--hide-selector=""` to show it).
- The **TUI** connects through your kubeconfig, like kubectl.

Traffic to a Service shows up as `pod → svc/name`.

## Usage

| View | Shows |
|---|---|
| `:flows` | one row per conversation: traffic trend, RTT, retransmits, resets |
| `:svc` | Services: clients, ready backends, traffic, connect latency |
| `:problems` | only unhealthy conversations, worst first |
| `:dns` | DNS queries per pod: rate, NXDOMAIN, failures, latency |

| Key | Action |
|---|---|
| `j`/`k`, `↑`/`↓`, `g`/`G` | navigate |
| `enter` / `esc` | follow to peer / go back |
| `d` | detail pane |
| `D` / `y` / `l` | describe / YAML / logs of the selected pod or Service |
| `/` | filter |
| `:ns <name>`, `:ns all` | namespace scope |
| `T` `R` `N` `H` | sort by TX, RX, name, health |
| `p` / `?` / `q` | pause / help / quit |

Rows are marked `·` ok, `▲` warn or `✖` bad based on the last 10s
(e.g. retransmits ≥5%, refused connects or timeouts are bad). Expected DNS
search-path misses from `ndots:5` are shown dimmed with `~` and don't count
as problems.

## Development

```sh
make demo       # TUI on synthetic data, no cluster needed
make test       # unit tests
make build      # binaries in bin/
make redeploy   # build :dev images and deploy them
make run        # TUI against the current context
make traffic    # demo workload in namespace heron-demo (make traffic-down removes it)
make bpf        # regenerate eBPF objects (needs clang with BPF target)
```

On kind, load the `:dev` images with `kind load docker-image` first.

Releases: pushing to `main` publishes `:main` images to GHCR; pushing a tag
`vX.Y.Z` publishes versioned images and a GitHub release with binaries.

## Roadmap

- Packet drops with kernel drop reasons
- Opt-in HTTP/1 metrics
- Per-user RBAC in the hub
- Rewind through recent history
- Generate NetworkPolicies from observed traffic
- k9s plugin
- Narrower capabilities instead of `privileged`
