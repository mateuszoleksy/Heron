package kube

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PodDescription is a compact summary of a pod's state, used to explain
// why Heron's own pods aren't running.
type PodDescription struct {
	Namespace, Name string
	Node, IP        string
	Status          string // like kubectl's STATUS column: Running, ImagePullBackOff, ...
	Problem         bool   // Status is a failure state
	Started         time.Time
	Conditions      []Condition
	Containers      []ContainerInfo
	Events          []Event // newest first
}

type Condition struct {
	Type string
	OK   bool
}

type ContainerInfo struct {
	Name, Image string
	Init        bool
	Ready       bool
	Restarts    int32
	State       string // Running / Waiting / Terminated
	Reason      string
	Message     string
	Since       time.Time
}

type Event struct {
	Type, Reason, Message string
	Count                 int32
	Last                  time.Time
}

// Waiting/terminated reasons that mean the pod is broken, not just starting.
var problemReasons = map[string]bool{
	"ImagePullBackOff": true, "ErrImagePull": true, "InvalidImageName": true,
	"CrashLoopBackOff": true, "CreateContainerConfigError": true, "CreateContainerError": true,
	"RunContainerError": true, "Error": true, "OOMKilled": true, "ContainerCannotRun": true,
	"Unschedulable": true, "Evicted": true,
}

func describePod(p *corev1.Pod, events []corev1.Event) *PodDescription {
	d := &PodDescription{
		Namespace: p.Namespace, Name: p.Name,
		Node: p.Spec.NodeName, IP: p.Status.PodIP,
		Status: string(p.Status.Phase),
	}
	if p.Status.StartTime != nil {
		d.Started = p.Status.StartTime.Time
	}
	if p.Status.Reason != "" {
		d.Status = p.Status.Reason
	}
	for _, c := range p.Status.Conditions {
		d.Conditions = append(d.Conditions, Condition{Type: string(c.Type), OK: c.Status == corev1.ConditionTrue})
		if c.Type == corev1.PodScheduled && c.Status != corev1.ConditionTrue && c.Reason != "" {
			d.Status = c.Reason
		}
	}

	images := map[string]string{}
	for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
		images[c.Name] = c.Image
	}
	add := func(statuses []corev1.ContainerStatus, init bool) {
		for _, s := range statuses {
			ci := ContainerInfo{Name: s.Name, Image: images[s.Name], Init: init, Ready: s.Ready, Restarts: s.RestartCount}
			switch {
			case s.State.Waiting != nil:
				ci.State, ci.Reason, ci.Message = "Waiting", s.State.Waiting.Reason, s.State.Waiting.Message
			case s.State.Running != nil:
				ci.State, ci.Since = "Running", s.State.Running.StartedAt.Time
			case s.State.Terminated != nil:
				t := s.State.Terminated
				ci.State, ci.Reason, ci.Since = "Terminated", t.Reason, t.FinishedAt.Time
				ci.Message = strings.TrimSpace(fmt.Sprintf("exit code %d %s", t.ExitCode, t.Message))
			}
			// A waiting/failed container explains the pod better than its phase.
			if ci.Reason != "" && ci.Reason != "Completed" && (problemReasons[ci.Reason] || d.Status == string(corev1.PodPending)) {
				d.Status = ci.Reason
			}
			d.Containers = append(d.Containers, ci)
		}
	}
	add(p.Status.InitContainerStatuses, true)
	add(p.Status.ContainerStatuses, false)
	// Containers without a status yet (not scheduled): still list their images.
	if len(d.Containers) == 0 {
		for _, c := range p.Spec.Containers {
			d.Containers = append(d.Containers, ContainerInfo{Name: c.Name, Image: c.Image, State: "Waiting"})
		}
	}
	d.Problem = problemReasons[d.Status] || p.Status.Phase == corev1.PodFailed

	for _, e := range events {
		last := e.LastTimestamp.Time
		if last.IsZero() {
			last = e.EventTime.Time
		}
		if last.IsZero() {
			last = e.CreationTimestamp.Time
		}
		count := e.Count
		if count == 0 && e.Series != nil {
			count = e.Series.Count
		}
		d.Events = append(d.Events, Event{Type: e.Type, Reason: e.Reason, Message: strings.TrimSpace(e.Message), Count: count, Last: last})
	}
	sort.Slice(d.Events, func(i, j int) bool { return d.Events[i].Last.After(d.Events[j].Last) })
	if len(d.Events) > 15 {
		d.Events = d.Events[:15]
	}
	return d
}

// PodTrouble summarises why pods matching selector aren't running, e.g.
// "heron-hub-x: ImagePullBackOff (Back-off pulling image ...)". Empty if none
// are in trouble.
func (c *Client) PodTrouble(ctx context.Context, namespace, selector string) ([]string, error) {
	pods, err := c.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return podTrouble(pods.Items), nil
}

func podTrouble(pods []corev1.Pod) []string {
	var out []string
	for i := range pods {
		d := describePod(&pods[i], nil)
		if d.Status == string(corev1.PodRunning) || d.Status == string(corev1.PodSucceeded) {
			continue
		}
		msg := d.Name + ": " + d.Status
		for _, c := range d.Containers {
			if c.Reason == d.Status && c.Message != "" {
				msg += " (" + c.Message + ")"
				break
			}
		}
		out = append(out, msg)
	}
	return out
}
