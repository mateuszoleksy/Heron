// Package kube loads the user's kubeconfig and port-forwards to the hub, so
// the TUI works with whatever context kubectl would use.
package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

type Options struct {
	Kubeconfig string // explicit path; empty = $KUBECONFIG or ~/.kube/config
	Context    string // empty = current-context
}

type Client struct {
	Config    *rest.Config
	Clientset kubernetes.Interface
	Context   string
	Server    string

	inspectState
}

func Load(o Options) (*Client, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if o.Kubeconfig != "" {
		rules.ExplicitPath = o.Kubeconfig
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: o.Context})
	raw, err := cc.RawConfig()
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %w", err)
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctxName := o.Context
	if ctxName == "" {
		ctxName = raw.CurrentContext
	}
	return &Client{Config: cfg, Clientset: cs, Context: ctxName, Server: cfg.Host}, nil
}

// PortForward forwards a random local port to remotePort on the first running
// pod matching selector in namespace. The tunnel lives until ctx is cancelled;
// done receives the forwarder's exit error.
func (c *Client) PortForward(ctx context.Context, namespace, selector string, remotePort int) (localPort int, pod string, done <-chan error, err error) {
	pods, err := c.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return 0, "", nil, fmt.Errorf("find hub pod: %w", err)
	}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			pod = p.Name
			break
		}
	}
	if pod == "" {
		if trouble := podTrouble(pods.Items); len(trouble) > 0 {
			return 0, "", nil, fmt.Errorf("hub pod %s/%s — :describe pod/%s/%s", namespace, trouble[0], namespace, strings.SplitN(trouble[0], ":", 2)[0])
		}
		return 0, "", nil, fmt.Errorf("no running pod matches %q in namespace %q (is Heron deployed?)", selector, namespace)
	}

	url := c.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(namespace).Name(pod).SubResource("portforward").URL()

	transport, upgrader, err := spdy.RoundTripperFor(c.Config)
	if err != nil {
		return 0, "", nil, err
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	// Prefer the websocket tunnel (newer API servers), fall back to SPDY, like kubectl.
	if ws, err := portforward.NewSPDYOverWebsocketDialer(url, c.Config); err == nil {
		dialer = portforward.NewFallbackDialer(ws, dialer, func(err error) bool {
			return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
		})
	}

	ready := make(chan struct{})
	fw, err := portforward.NewOnAddressesWithContext(ctx, dialer, []string{"127.0.0.1"},
		[]string{fmt.Sprintf("0:%d", remotePort)}, ready, io.Discard, io.Discard)
	if err != nil {
		return 0, "", nil, err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- fw.ForwardPorts() }()

	select {
	case <-ready:
	case err := <-errCh:
		if err == nil {
			err = errors.New("port-forward closed")
		}
		return 0, "", nil, err
	case <-ctx.Done():
		return 0, "", nil, ctx.Err()
	}
	ports, err := fw.GetPorts()
	if err != nil || len(ports) == 0 {
		return 0, "", nil, fmt.Errorf("port-forward ports: %v", err)
	}
	return int(ports[0].Local), pod, errCh, nil
}
