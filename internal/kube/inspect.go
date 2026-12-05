package kube

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
	"k8s.io/kubectl/pkg/describe"
	"sigs.k8s.io/yaml"
)

// Ref names a resource the way you'd type it for kubectl:
// Resource is a kind, plural or short name ("pod", "deploy", "svc", "no").
type Ref struct {
	Resource  string
	Namespace string // ignored for cluster-scoped kinds
	Name      string
}

func (r Ref) String() string {
	if r.Namespace == "" {
		return r.Resource + "/" + r.Name
	}
	return r.Resource + "/" + r.Namespace + "/" + r.Name
}

type resolved struct {
	mapping   *meta.RESTMapping
	namespace string
	name      string
}

func (c *Client) mapper() (meta.RESTMapper, error) {
	c.mapperOnce.Do(func() {
		dc, err := discovery.NewDiscoveryClientForConfig(c.Config)
		if err != nil {
			c.mapperErr = err
			return
		}
		cached := memory.NewMemCacheClient(dc)
		c.restMapper = restmapper.NewShortcutExpander(restmapper.NewDeferredDiscoveryRESTMapper(cached), cached, nil)
	})
	return c.restMapper, c.mapperErr
}

func (c *Client) resolve(ref Ref) (resolved, error) {
	m, err := c.mapper()
	if err != nil {
		return resolved{}, err
	}
	return resolveWith(m, ref)
}

func resolveWith(m meta.RESTMapper, ref Ref) (resolved, error) {
	gvr, err := m.ResourceFor(schema.ParseGroupResource(strings.ToLower(ref.Resource)).WithVersion(""))
	if err != nil {
		return resolved{}, fmt.Errorf("unknown resource type %q", ref.Resource)
	}
	gvk, err := m.KindFor(gvr)
	if err != nil {
		return resolved{}, err
	}
	mapping, err := m.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return resolved{}, err
	}
	r := resolved{mapping: mapping, name: ref.Name}
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		r.namespace = ref.Namespace
		if r.namespace == "" {
			r.namespace = "default"
		}
	}
	return r, nil
}

// Describe returns exactly what `kubectl describe` prints.
func (c *Client) Describe(_ context.Context, ref Ref) (string, error) {
	r, err := c.resolve(ref)
	if err != nil {
		return "", err
	}
	d, ok := describe.DescriberFor(r.mapping.GroupVersionKind.GroupKind(), c.Config)
	if !ok {
		if d, ok = describe.GenericDescriberFor(r.mapping, c.Config); !ok {
			return "", fmt.Errorf("no describer for %s", r.mapping.GroupVersionKind.Kind)
		}
	}
	return d.Describe(r.namespace, r.name, describe.DescriberSettings{ShowEvents: true, ChunkSize: 500})
}

// YAML returns the object like `kubectl get -o yaml`, minus managedFields.
func (c *Client) YAML(ctx context.Context, ref Ref) (string, error) {
	r, err := c.resolve(ref)
	if err != nil {
		return "", err
	}
	c.dynOnce.Do(func() { c.dyn, c.dynErr = dynamic.NewForConfig(c.Config) })
	if c.dynErr != nil {
		return "", c.dynErr
	}
	ri := c.dyn.Resource(r.mapping.Resource)
	var get dynamic.ResourceInterface = ri
	if r.namespace != "" {
		get = ri.Namespace(r.namespace)
	}
	obj, err := get.Get(ctx, r.name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	obj.SetManagedFields(nil)
	out, err := yaml.Marshal(obj.Object)
	return string(out), err
}

// Logs returns the last tail lines of every container of a pod, prefixed
// with the container name when there is more than one.
func (c *Client) Logs(ctx context.Context, namespace, pod string, tail int64) (string, error) {
	p, err := c.Clientset.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	containers := append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...)
	var b strings.Builder
	for _, ctr := range containers {
		raw, err := c.Clientset.CoreV1().Pods(namespace).
			GetLogs(pod, &corev1.PodLogOptions{Container: ctr.Name, TailLines: &tail, Timestamps: false}).
			DoRaw(ctx)
		if err != nil {
			if len(containers) == 1 {
				return "", err
			}
			fmt.Fprintf(&b, "[%s] (no logs: %v)\n", ctr.Name, err)
			continue
		}
		sc := bufio.NewScanner(strings.NewReader(string(raw)))
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			if len(containers) > 1 {
				fmt.Fprintf(&b, "[%s] ", ctr.Name)
			}
			b.WriteString(sc.Text())
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

// lazily created helpers, kept on the Client
type inspectState struct {
	mapperOnce sync.Once
	restMapper meta.RESTMapper
	mapperErr  error

	dynOnce sync.Once
	dyn     dynamic.Interface
	dynErr  error
}
