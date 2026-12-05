package hub

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

func TestEnrich(t *testing.T) {
	cs := fake.NewClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "uid-web"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.0.0.5"}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "shop", UID: "uid-old"},
			Status:     corev1.PodStatus{Phase: corev1.PodSucceeded, PodIPs: []corev1.PodIP{{IP: "10.0.0.9"}}},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "data"},
			Spec:       corev1.ServiceSpec{ClusterIPs: []string{"10.96.0.20"}},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
			Spec:       corev1.NodeSpec{PodCIDRs: []string{"10.42.0.0/24"}},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.1.10"}}},
		},
	)
	factory := informers.NewSharedInformerFactory(cs, 0)
	e, err := NewEnricher(factory)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), e.HasSynced) {
		t.Fatal("cache sync failed")
	}

	cases := []struct {
		remoteIP string
		kind     heronv1.EndpointKind
		ns, name string
	}{
		{"10.96.0.20", heronv1.EndpointKind_ENDPOINT_KIND_SERVICE, "data", "db"},
		{"192.168.1.10", heronv1.EndpointKind_ENDPOINT_KIND_NODE, "", "worker-1"},
		{"10.42.0.1", heronv1.EndpointKind_ENDPOINT_KIND_NODE, "", "worker-1"}, // cni0 bridge: kubelet probes
		{"10.42.0.0", heronv1.EndpointKind_ENDPOINT_KIND_NODE, "", "worker-1"}, // flannel.1 tunnel
		{"10.0.0.9", heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL, "", ""},      // finished pod is not indexed
		{"8.8.8.8", heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL, "", ""},
	}
	for _, c := range cases {
		f := &heronv1.Flow{
			Local:  &heronv1.Endpoint{Ip: "10.0.0.5", PodUid: "uid-web"},
			Remote: &heronv1.Endpoint{Ip: c.remoteIP},
		}
		e.Enrich(f)
		if f.Local.Kind != heronv1.EndpointKind_ENDPOINT_KIND_POD || f.Local.Namespace != "shop" || f.Local.Name != "web" {
			t.Errorf("local not resolved: %+v", f.Local)
		}
		if f.Remote.Kind != c.kind || f.Remote.Namespace != c.ns || f.Remote.Name != c.name {
			t.Errorf("remote %s = %v %s/%s, want %v %s/%s", c.remoteIP, f.Remote.Kind, f.Remote.Namespace, f.Remote.Name, c.kind, c.ns, c.name)
		}
	}
}

func TestFilterBatch(t *testing.T) {
	b := &heronv1.FlowBatch{Node: "n1", Flows: []*heronv1.Flow{
		{Local: &heronv1.Endpoint{Namespace: "shop"}, Remote: &heronv1.Endpoint{Namespace: "data"}},
		{Local: &heronv1.Endpoint{Namespace: "kube-system"}, Remote: &heronv1.Endpoint{}},
	}}
	if got := filterBatch(b, nil); got != b {
		t.Fatal("no filter should return the batch unchanged")
	}
	if got := filterBatch(b, map[string]bool{"data": true}); got == nil || len(got.Flows) != 1 || got.Node != "n1" {
		t.Fatalf("filter by remote ns: %+v", got)
	}
	if got := filterBatch(b, map[string]bool{"nope": true}); got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
	if len(b.Flows) != 2 {
		t.Fatal("input batch was modified")
	}
}

func TestCatalog(t *testing.T) {
	ready, notReady := true, false
	node := "worker-1"
	cs := fake.NewClientset(
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "cart", Namespace: "shop"},
			Spec:       corev1.ServiceSpec{ClusterIPs: []string{"10.96.0.5"}, Ports: []corev1.ServicePort{{Port: 8080}}},
		},
		&discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Name: "cart-abc", Namespace: "shop", Labels: map[string]string{discoveryv1.LabelServiceName: "cart"}},
			Endpoints: []discoveryv1.Endpoint{
				{TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "cart-1"}, NodeName: &node, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
				{TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "cart-2"}, Conditions: discoveryv1.EndpointConditions{Ready: &notReady}},
			},
		},
	)
	factory := informers.NewSharedInformerFactory(cs, 0)
	c, err := NewCatalog(factory)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	svcs, err := c.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(svcs) != 1 || len(svcs[0].Backends) != 2 || svcs[0].Ports[0] != 8080 {
		t.Fatalf("unexpected catalog %+v", svcs)
	}
	b := svcs[0].Backends
	if b[0].Pod != "cart-1" || !b[0].Ready || b[0].Node != "worker-1" || b[1].Ready {
		t.Fatalf("unexpected backends %+v", b)
	}
}

func TestHideHeronTraffic(t *testing.T) {
	heron := map[string]string{"app.kubernetes.io/part-of": "heron"}
	cs := fake.NewClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "heron-agent-x", Namespace: "heron", UID: "uid-agent", Labels: heron},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.0.0.2"}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "heron-hub-y", Namespace: "heron", UID: "uid-hub", Labels: heron},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.0.0.3"}}},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "uid-web"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.0.0.5"}}},
		},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "heron-hub", Namespace: "heron", Labels: heron}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}},
	)
	factory := informers.NewSharedInformerFactory(cs, 0)
	e, err := NewEnricher(factory)
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewCatalog(factory)
	if err != nil {
		t.Fatal(err)
	}
	sel := labels.SelectorFromSet(heron)
	e.Hide, c.Hide = sel, sel
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	b := e.EnrichBatch(&heronv1.FlowBatch{Flows: []*heronv1.Flow{
		{Local: &heronv1.Endpoint{PodUid: "uid-hub"}, Remote: &heronv1.Endpoint{Ip: "10.0.0.2"}},   // hub -> agent
		{Local: &heronv1.Endpoint{PodUid: "uid-agent"}, Remote: &heronv1.Endpoint{Ip: "10.0.0.3"}}, // agent side
		{Local: &heronv1.Endpoint{PodUid: "uid-web"}, Remote: &heronv1.Endpoint{Ip: "10.0.0.3"}},   // something talking to heron
		{Local: &heronv1.Endpoint{PodUid: "uid-web"}, Remote: &heronv1.Endpoint{Ip: "8.8.8.8"}},
	}})
	if len(b.Flows) != 1 || b.Flows[0].Remote.Ip != "8.8.8.8" {
		t.Fatalf("heron traffic not hidden: %v", b.Flows)
	}
	svcs, _ := c.List()
	if len(svcs) != 1 || svcs[0].Name != "web" {
		t.Fatalf("heron service not hidden from catalog: %v", svcs)
	}
}
