package hub

import (
	"sort"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

const serviceIndex = "service"

// Catalog lists Services with their backend pods, from EndpointSlices.
type Catalog struct {
	services corelisters.ServiceLister
	slices   cache.SharedIndexInformer

	// Hide selects services left out of the catalog (Heron's own by default).
	Hide labels.Selector
}

func NewCatalog(factory informers.SharedInformerFactory) (*Catalog, error) {
	c := &Catalog{
		services: factory.Core().V1().Services().Lister(),
		slices:   factory.Discovery().V1().EndpointSlices().Informer(),
	}
	if err := c.slices.SetTransform(stripManagedFields); err != nil {
		return nil, err
	}
	if err := c.slices.AddIndexers(cache.Indexers{serviceIndex: sliceService}); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Catalog) HasSynced() bool { return c.slices.HasSynced() }

func sliceService(obj any) ([]string, error) {
	s := obj.(*discoveryv1.EndpointSlice)
	name := s.Labels[discoveryv1.LabelServiceName]
	if name == "" {
		return nil, nil
	}
	return []string{s.Namespace + "/" + name}, nil
}

func (c *Catalog) List() ([]*heronv1.ServiceInfo, error) {
	svcs, err := c.services.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	out := make([]*heronv1.ServiceInfo, 0, len(svcs))
	for _, s := range svcs {
		if c.Hide != nil && !c.Hide.Empty() && c.Hide.Matches(labels.Set(s.Labels)) {
			continue
		}
		out = append(out, c.describe(s))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (c *Catalog) describe(s *corev1.Service) *heronv1.ServiceInfo {
	info := &heronv1.ServiceInfo{Namespace: s.Namespace, Name: s.Name}
	for _, ip := range s.Spec.ClusterIPs {
		if ip != "" && ip != corev1.ClusterIPNone {
			info.ClusterIps = append(info.ClusterIps, ip)
		}
	}
	for _, p := range s.Spec.Ports {
		info.Ports = append(info.Ports, uint32(p.Port))
	}

	slices, _ := c.slices.GetIndexer().ByIndex(serviceIndex, s.Namespace+"/"+s.Name)
	seen := map[string]bool{}
	for _, obj := range slices {
		for _, ep := range obj.(*discoveryv1.EndpointSlice).Endpoints {
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" || seen[ep.TargetRef.Name] {
				continue
			}
			seen[ep.TargetRef.Name] = true
			b := &heronv1.Backend{Pod: ep.TargetRef.Name, Ready: ep.Conditions.Ready == nil || *ep.Conditions.Ready}
			if ep.NodeName != nil {
				b.Node = *ep.NodeName
			}
			info.Backends = append(info.Backends, b)
		}
	}
	sort.Slice(info.Backends, func(i, j int) bool { return info.Backends[i].Pod < info.Backends[j].Pod })
	return info
}
