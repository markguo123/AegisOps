package scanner

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/k8s-ai/k8s-ai/internal/model"
)

func (c *collector) collectDiagnosticTarget(ctx context.Context, opts model.ScanOptions) (*model.ClusterSnapshot, error) {
	target := *opts.DiagnosticTarget
	snap := &model.ClusterSnapshot{EventsIndex: map[string][]model.EventInfo{}}
	collect := &snapCollector{snap: snap}
	snap.DiagnosticReads++
	if target.Kind == "Pod" {
		return c.collectDiagnosticPod(ctx, opts, snap, collect, target)
	}
	if target.Kind == "Node" {
		node, err := c.reader.GetNode(ctx, target.Name)
		if err != nil {
			return nil, err
		}
		collect.addNodes([]corev1.Node{*node})
		return snap, nil
	}
	if target.Namespace == "" {
		return nil, fmt.Errorf("workload diagnosis requires a namespace")
	}
	uid, err := c.collectWorkload(ctx, collect, target)
	if err != nil {
		return nil, err
	}
	gap := func(kind, op string, err error) {
		collect.addError(model.CollectionError{
			Resource:  model.ResourceRef{Kind: kind, Namespace: target.Namespace},
			Operation: op, Message: err.Error(), Time: time.Now().UTC().Format(time.RFC3339),
		})
	}
	owners := map[types.UID]string{}
	eventUIDs := map[types.UID]bool{}
	if uid != "" {
		eventUIDs[uid] = true
	}
	if uid == "" {
		snap.DiagnosticReads++
		gap("Pod", "resolve_owner_uid", fmt.Errorf("workload UID unavailable"))
	} else if target.Kind == "Deployment" {
		snap.DiagnosticReads++
		replicas, err := c.reader.ListReplicaSets(ctx, target.Namespace)
		if err != nil {
			gap("ReplicaSet", "list_replica_sets", err)
		} else {
			for _, replica := range replicas {
				owner := metav1.GetControllerOf(&replica)
				if replica.UID != "" && owner != nil && owner.Kind == "Deployment" && owner.UID == uid {
					owners[replica.UID] = "ReplicaSet"
					eventUIDs[replica.UID] = true
					collect.addReplicaSets([]appsv1.ReplicaSet{replica})
				}
			}
		}
	} else {
		owners[uid] = target.Kind
	}
	if len(owners) != 0 {
		snap.DiagnosticReads++
		pods, err := c.reader.ListPods(ctx, target.Namespace)
		if err != nil {
			gap("Pod", "list_pods", err)
		} else {
			for _, pod := range pods {
				owner := metav1.GetControllerOf(&pod)
				if owner == nil {
					continue
				}
				kind, owned := owners[owner.UID]
				if owned && kind == owner.Kind {
					collect.addPods([]corev1.Pod{pod})
					if pod.UID != "" {
						eventUIDs[pod.UID] = true
					}
				}
			}
		}
	}
	if opts.CollectEvents && len(eventUIDs) != 0 {
		snap.DiagnosticReads++
		events, err := c.reader.ListEvents(ctx, target.Namespace)
		if err != nil {
			gap("Event", "list_events", err)
		} else {
			for _, event := range events {
				if eventUIDs[event.InvolvedObject.UID] {
					collect.addEvents([]corev1.Event{event})
				}
			}
		}
	}
	return snap, ctx.Err()
}

func (c *collector) collectDiagnosticPod(ctx context.Context, opts model.ScanOptions, snap *model.ClusterSnapshot, collect *snapCollector, target model.ResourceRef) (*model.ClusterSnapshot, error) {
	pod, err := c.reader.GetPod(ctx, target.Namespace, target.Name)
	if err != nil {
		return nil, err
	}
	collect.addPods([]corev1.Pod{*pod})
	gap := func(kind, op string, err error) {
		collect.addError(model.CollectionError{Resource: model.ResourceRef{Kind: kind, Namespace: target.Namespace}, Operation: op, Message: err.Error(), Time: time.Now().UTC().Format(time.RFC3339)})
	}
	if pod.Spec.NodeName != "" {
		snap.DiagnosticReads++
		node, err := c.reader.GetNode(ctx, pod.Spec.NodeName)
		if err != nil {
			gap("Node", "get_node", err)
		} else {
			collect.addNodes([]corev1.Node{*node})
		}
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim == nil {
			continue
		}
		snap.DiagnosticReads++
		pvc, err := c.reader.GetPersistentVolumeClaim(ctx, pod.Namespace, volume.PersistentVolumeClaim.ClaimName)
		if err != nil {
			gap("PersistentVolumeClaim", "get_pvc", err)
			continue
		}
		collect.addPVCs([]corev1.PersistentVolumeClaim{*pvc})
		if pvc.Spec.VolumeName != "" {
			snap.DiagnosticReads++
			pv, err := c.reader.GetPersistentVolume(ctx, pvc.Spec.VolumeName)
			if err != nil {
				gap("PersistentVolume", "get_pv", err)
			} else if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != pvc.UID || pv.Spec.ClaimRef.Name != pvc.Name || pv.Spec.ClaimRef.Namespace != pvc.Namespace {
				gap("PersistentVolume", "bind_pv", fmt.Errorf("PV/PVC identity mismatch"))
			} else {
				collect.addPVs([]corev1.PersistentVolume{*pv})
			}
		}
	}
	owner := metav1.GetControllerOf(pod)
	if owner != nil && owner.Kind == "ReplicaSet" {
		snap.DiagnosticReads++
		rs, err := c.reader.GetReplicaSet(ctx, pod.Namespace, owner.Name)
		if err != nil {
			gap("ReplicaSet", "get_owner", err)
		} else if rs.UID != owner.UID {
			gap("ReplicaSet", "bind_owner", fmt.Errorf("owner UID mismatch"))
		} else {
			collect.addReplicaSets([]appsv1.ReplicaSet{*rs})
			owner = metav1.GetControllerOf(rs)
		}
	}
	if owner != nil && (owner.Kind == "Deployment" || owner.Kind == "StatefulSet" || owner.Kind == "DaemonSet") {
		snap.DiagnosticReads++
		uid, err := c.collectWorkload(ctx, collect, model.ResourceRef{Kind: owner.Kind, Namespace: pod.Namespace, Name: owner.Name, UID: string(owner.UID)})
		if err != nil {
			gap(owner.Kind, "get_owner", err)
		} else if uid != owner.UID {
			gap(owner.Kind, "bind_owner", fmt.Errorf("owner UID mismatch"))
		}
	}
	snap.DiagnosticReads++
	services, err := c.reader.ListServices(ctx, pod.Namespace)
	wanted := map[string]bool{}
	if err != nil {
		gap("Service", "list_services", err)
	} else {
		for _, service := range services {
			if len(service.Spec.Selector) > 0 && labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(pod.Labels)) {
				wanted[service.Name] = true
				collect.addServices([]corev1.Service{service})
			}
		}
	}
	if len(wanted) > 0 {
		snap.DiagnosticReads++
		items, err := c.reader.ListEndpointSlices(ctx, pod.Namespace)
		if err != nil {
			gap("EndpointSlice", "list_endpoint_slices", err)
		} else {
			for _, item := range items {
				if wanted[item.Labels[discoveryv1.LabelServiceName]] {
					collect.addEndpointSlices([]discoveryv1.EndpointSlice{item})
				}
			}
		}
	}
	if opts.CollectEvents {
		snap.DiagnosticReads++
		events, err := c.reader.ListEvents(ctx, pod.Namespace)
		if err != nil {
			gap("Event", "list_events", err)
		} else if pod.UID == "" {
			gap("Event", "bind_event_uid", fmt.Errorf("Pod UID unavailable"))
		} else {
			for _, event := range events {
				if event.InvolvedObject.UID == pod.UID {
					collect.addEvents([]corev1.Event{event})
				}
			}
		}
	}
	return snap, ctx.Err()
}

func (c *collector) collectWorkload(ctx context.Context, collect *snapCollector, target model.ResourceRef) (types.UID, error) {
	switch target.Kind {
	case "Deployment":
		object, err := c.reader.GetDeployment(ctx, target.Namespace, target.Name)
		if err != nil {
			return "", err
		}
		if target.UID != "" && string(object.UID) != target.UID {
			return "", fmt.Errorf("owner UID mismatch")
		}
		collect.addDeployments([]appsv1.Deployment{*object})
		return object.UID, nil
	case "StatefulSet":
		object, err := c.reader.GetStatefulSet(ctx, target.Namespace, target.Name)
		if err != nil {
			return "", err
		}
		if target.UID != "" && string(object.UID) != target.UID {
			return "", fmt.Errorf("owner UID mismatch")
		}
		collect.addStatefulSets([]appsv1.StatefulSet{*object})
		return object.UID, nil
	case "DaemonSet":
		object, err := c.reader.GetDaemonSet(ctx, target.Namespace, target.Name)
		if err != nil {
			return "", err
		}
		if target.UID != "" && string(object.UID) != target.UID {
			return "", fmt.Errorf("owner UID mismatch")
		}
		collect.addDaemonSets([]appsv1.DaemonSet{*object})
		return object.UID, nil
	default:
		return "", fmt.Errorf("unsupported diagnostic kind %q", target.Kind)
	}
}
