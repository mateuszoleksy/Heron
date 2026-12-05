package kube

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func pod(name string, phase corev1.PodPhase, state corev1.ContainerState, ready bool) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "heron"},
		Spec:       corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{Name: "hub", Image: "ghcr.io/x/heron-hub:dev"}}},
		Status: corev1.PodStatus{
			Phase:             phase,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "hub", State: state, Ready: ready, RestartCount: 3}},
		},
	}
}

func TestDescribeImagePullBackOff(t *testing.T) {
	p := pod("heron-hub-x", corev1.PodPending, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
		Reason: "ImagePullBackOff", Message: `Back-off pulling image "ghcr.io/x/heron-hub:dev"`,
	}}, false)
	t0 := time.Unix(1000, 0)
	events := []corev1.Event{
		{Type: "Normal", Reason: "Scheduled", Message: "assigned", LastTimestamp: metav1.NewTime(t0)},
		{Type: "Warning", Reason: "Failed", Message: "not found", Count: 4, LastTimestamp: metav1.NewTime(t0.Add(time.Minute))},
	}
	d := describePod(&p, events)
	if d.Status != "ImagePullBackOff" || !d.Problem {
		t.Fatalf("status = %q problem=%v", d.Status, d.Problem)
	}
	c := d.Containers[0]
	if c.Image != "ghcr.io/x/heron-hub:dev" || c.State != "Waiting" || !strings.Contains(c.Message, "Back-off") {
		t.Fatalf("container = %+v", c)
	}
	if d.Events[0].Reason != "Failed" || d.Events[0].Count != 4 {
		t.Fatalf("events not newest first: %+v", d.Events)
	}

	trouble := podTrouble([]corev1.Pod{p})
	if len(trouble) != 1 || !strings.HasPrefix(trouble[0], "heron-hub-x: ImagePullBackOff (Back-off") {
		t.Fatalf("trouble = %v", trouble)
	}
}

func TestDescribeCrashLoopWhileRunning(t *testing.T) {
	p := pod("agent", corev1.PodRunning, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}, false)
	if d := describePod(&p, nil); d.Status != "CrashLoopBackOff" || !d.Problem {
		t.Fatalf("a running pod with a crash-looping container should say so: %q", d.Status)
	}
	ok := pod("agent", corev1.PodRunning, corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, true)
	if d := describePod(&ok, nil); d.Status != "Running" || d.Problem {
		t.Fatalf("healthy pod: %q", d.Status)
	}
	if trouble := podTrouble([]corev1.Pod{ok}); len(trouble) != 0 {
		t.Fatalf("healthy pod reported as trouble: %v", trouble)
	}
}
