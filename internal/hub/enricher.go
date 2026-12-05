package hub

import (
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const (
	ipIndex  = "ip"
	uidIndex = "uid"
)

// Enricher resolves IPs and pod UIDs to Kubernetes objects using informer caches.
type Enricher struct {
	pods  cache.SharedIndexInformer
	svcs  cache.SharedIndexInformer
	nodes cache.SharedIndexInformer

	// Hide selects pods whose traffic is dropped, Heron's own by default
	// (hub <-> agent streams, hub <-> API server). Nil hides nothing.
	Hide labels.Selector
}

// NewEnricher registers informers on factory. Call factory.Start and
// WaitForCacheSync afterwards.
func NewEnricher(factory informers.SharedInformerFactory) (*Enricher, error) {
	e := &Enricher{
		pods:  factory.Core().V1().Pods().Informer(),
		svcs:  factory.Core().V1().Services().Informer(),
		nodes: factory.Core().V1().Nodes().Informer(),
	}
	for _, inf := range []cache.SharedIndexInformer{e.pods, e.svcs, e.nodes} {
		if err := inf.SetTransform(stripManagedFields); err != nil {
			return nil, err
		}
	}
	if err := e.pods.AddIndexers(cache.Indexers{ipIndex: podIPs, uidIndex: podUID}); err != nil {
		return nil, err
	}
	if err := e.svcs.AddIndexers(cache.Indexers{ipIndex: serviceIPs}); err != nil {
		return nil, err
	}
	if err := e.nodes.AddIndexers(cache.Indexers{ipIndex: nodeIPs}); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Enricher) HasSynced() bool {
	return e.pods.HasSynced() && e.svcs.HasSynced() && e.nodes.HasSynced()
}

func stripManagedFields(obj any) (any, error) {
	if m, err := meta.Accessor(obj); err == nil {
		m.SetManagedFields(nil)
	}
	return obj, nil
}

func podIPs(obj any) ([]string, error) {
	p := obj.(*corev1.Pod)
	// hostNetwork pods share the node IP; finished pods may have had their IP reused.
	if p.Spec.HostNetwork || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return nil, nil
	}
	ips := make([]string, 0, len(p.Status.PodIPs))
	for _, ip := range p.Status.PodIPs {
		ips = append(ips, ip.IP)
	}
	return ips, nil
}

func podUID(obj any) ([]string, error) {
	return []string{string(obj.(*corev1.Pod).UID)}, nil
}

func serviceIPs(obj any) ([]string, error) {
	s := obj.(*corev1.Service)
	var ips []string
	for _, ip := range s.Spec.ClusterIPs {
		if ip != "" && ip != corev1.ClusterIPNone {
			ips = append(ips, ip)
		}
	}
	return ips, nil
}

// CNI annotations carrying a node's tunnel/gateway address on the pod network.
var nodeTunnelAnnotations = []string{
	"projectcalico.org/IPv4IPIPTunnelAddr",
	"projectcalico.org/IPv4VXLANTunnelAddr",
	"projectcalico.org/IPv6VXLANTunnelAddr",
	"projectcalico.org/IPv4WireguardInterfaceAddr",
}

// nodeIPs indexes every address traffic "from the node" can carry. Besides
// the node's own IPs that includes its pod-network gateway: kubelet probes
// and host-network traffic to local pods are sourced from the bridge address
// (e.g. cni0 = 10.42.0.1 on k3s/flannel), and traffic from other nodes from
// the tunnel address (flannel.1 = the subnet's network address).
func nodeIPs(obj any) ([]string, error) {
	n := obj.(*corev1.Node)
	var ips []string
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP || a.Type == corev1.NodeExternalIP {
			ips = append(ips, a.Address)
		}
	}
	cidrs := n.Spec.PodCIDRs
	if len(cidrs) == 0 && n.Spec.PodCIDR != "" {
		cidrs = []string{n.Spec.PodCIDR}
	}
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil {
			network := p.Masked().Addr()
			ips = append(ips, network.String(), network.Next().String())
		}
	}
	for _, a := range nodeTunnelAnnotations {
		if v := n.Annotations[a]; v != "" {
			ips = append(ips, v)
		}
	}
	return ips, nil
}

func first[T any](inf cache.SharedIndexInformer, index, key string) *T {
	objs, err := inf.GetIndexer().ByIndex(index, key)
	if err != nil || len(objs) == 0 {
		return nil
	}
	return objs[0].(*T)
}

// Enrich fills in kind/namespace/name for both sides of the flow in place.
// It returns false if the flow involves a hidden pod and should be dropped.
func (e *Enricher) Enrich(f *heronv1.Flow) bool {
	keep := true
	if f.Local != nil {
		var p *corev1.Pod
		if f.Local.PodUid != "" {
			p = first[corev1.Pod](e.pods, uidIndex, f.Local.PodUid)
		}
		if p != nil {
			setPod(f.Local, p)
			keep = !e.hidden(p)
		} else {
			keep = e.resolveIP(f.Local)
		}
	}
	if f.Remote != nil && !e.resolveIP(f.Remote) {
		keep = false
	}
	return keep
}

// EnrichBatch enriches every flow and returns a batch without hidden flows.
func (e *Enricher) EnrichBatch(b *heronv1.FlowBatch) *heronv1.FlowBatch {
	kept := b.Flows[:0]
	for _, f := range b.Flows {
		if e.Enrich(f) {
			kept = append(kept, f)
		}
	}
	b.Flows = kept
	return b
}

func (e *Enricher) hidden(p *corev1.Pod) bool {
	return e.Hide != nil && !e.Hide.Empty() && e.Hide.Matches(labels.Set(p.Labels))
}

// resolveIP names the endpoint; it returns false if it is a hidden pod.
func (e *Enricher) resolveIP(ep *heronv1.Endpoint) bool {
	if ep.Ip == "" {
		return true
	}
	if p := first[corev1.Pod](e.pods, ipIndex, ep.Ip); p != nil {
		setPod(ep, p)
		return !e.hidden(p)
	}
	if s := first[corev1.Service](e.svcs, ipIndex, ep.Ip); s != nil {
		ep.Kind, ep.Namespace, ep.Name = heronv1.EndpointKind_ENDPOINT_KIND_SERVICE, s.Namespace, s.Name
		return true
	}
	if n := first[corev1.Node](e.nodes, ipIndex, ep.Ip); n != nil {
		ep.Kind, ep.Name = heronv1.EndpointKind_ENDPOINT_KIND_NODE, n.Name
		return true
	}
	ep.Kind = heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL
	return true
}

func setPod(ep *heronv1.Endpoint, p *corev1.Pod) {
	ep.Kind, ep.Namespace, ep.Name = heronv1.EndpointKind_ENDPOINT_KIND_POD, p.Namespace, p.Name
	ep.PodUid = string(p.UID)
}
