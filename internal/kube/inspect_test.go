package kube

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func testMapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	m.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, meta.RESTScopeRoot)
	m.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	return m
}

func TestResolve(t *testing.T) {
	m := testMapper()
	r, err := resolveWith(m, Ref{Resource: "deployments", Namespace: "shop", Name: "web"})
	if err != nil || r.mapping.GroupVersionKind.Kind != "Deployment" || r.namespace != "shop" {
		t.Fatalf("deployments: %+v %v", r, err)
	}
	r, err = resolveWith(m, Ref{Resource: "Pod", Name: "x"})
	if err != nil || r.namespace != "default" {
		t.Fatalf("pod without namespace should default: %+v %v", r, err)
	}
	r, err = resolveWith(m, Ref{Resource: "node", Namespace: "shop", Name: "w1"})
	if err != nil || r.namespace != "" {
		t.Fatalf("nodes are cluster-scoped: %+v %v", r, err)
	}
	if _, err := resolveWith(m, Ref{Resource: "nope", Name: "x"}); err == nil {
		t.Fatal("unknown kinds should fail")
	}
}
