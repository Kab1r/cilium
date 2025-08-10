// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	v1 "k8s.io/api/core/v1"
	// metav1 "k8s.io/apimachinery/pkg/apis/meta/v1" // Unused in simplified version
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	// "k8s.io/apimachinery/pkg/watch" // Unused in simplified version
	"k8s.io/client-go/tools/cache"

	"github.com/cilium/cilium/pkg/k8s/client"
)

// PodWatcher watches for pod changes and notifies the pod gateway manager
type PodWatcher struct {
	logger         logrus.FieldLogger
	k8sClient      client.Clientset
	podManager     *PodGatewayManager
	
	// Kubernetes informers and controllers
	podInformer    cache.SharedIndexInformer
	stopCh         chan struct{}
	
	// Configuration
	resyncPeriod   time.Duration
	namespace      string // empty string watches all namespaces
}

// NewPodWatcher creates a new pod watcher
func NewPodWatcher(logger logrus.FieldLogger, k8sClient client.Clientset, 
                   podManager *PodGatewayManager) *PodWatcher {
	return &PodWatcher{
		logger:       logger.WithField("component", "pod-watcher"),
		k8sClient:    k8sClient,
		podManager:   podManager,
		resyncPeriod: 30 * time.Second,
		namespace:    "", // Watch all namespaces
	}
}

// Start starts the pod watcher
func (w *PodWatcher) Start(ctx context.Context) error {
	w.logger.Info("Starting pod watcher")
	
	w.stopCh = make(chan struct{})
	
	// Create pod informer
	if err := w.setupPodInformer(); err != nil {
		return fmt.Errorf("failed to setup pod informer: %w", err)
	}
	
	// Start informer
	go w.podInformer.Run(w.stopCh)
	
	// Wait for informer cache to sync
	if !cache.WaitForCacheSync(w.stopCh, w.podInformer.HasSynced) {
		return fmt.Errorf("failed to sync pod informer cache")
	}
	
	w.logger.Info("Pod watcher started and cache synced")
	
	// Monitor context cancellation
	go func() {
		<-ctx.Done()
		w.Stop()
	}()
	
	return nil
}

// Stop stops the pod watcher
func (w *PodWatcher) Stop() {
	w.logger.Info("Stopping pod watcher")
	
	if w.stopCh != nil {
		close(w.stopCh)
	}
}

// setupPodInformer sets up the Kubernetes pod informer
func (w *PodWatcher) setupPodInformer() error {
	// Create list/watch client for pods
	listWatcher := cache.NewListWatchFromClient(
		w.k8sClient.CoreV1().RESTClient(),
		"pods",
		w.namespace,
		fields.Everything(),
	)
	
	// Create shared informer
	w.podInformer = cache.NewSharedIndexInformer(
		listWatcher,
		&v1.Pod{},
		w.resyncPeriod,
		cache.Indexers{},
	)
	
	// Add event handlers
	w.podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    w.onPodAdded,
		UpdateFunc: w.onPodUpdated,
		DeleteFunc: w.onPodDeleted,
	})
	
	return nil
}

// onPodAdded handles pod addition events
func (w *PodWatcher) onPodAdded(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		w.logger.Error("Received non-pod object in pod added event")
		return
	}
	
	w.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
		"phase":     pod.Status.Phase,
		"podIP":     pod.Status.PodIP,
	}).Debug("Pod added event")
	
	// Check if this pod might be relevant for gateway policies
	if w.isPodRelevant(pod) {
		w.podManager.OnPodAdded(pod)
	}
}

// onPodUpdated handles pod update events
func (w *PodWatcher) onPodUpdated(oldObj, newObj interface{}) {
	oldPod, ok := oldObj.(*v1.Pod)
	if !ok {
		w.logger.Error("Received non-pod object in pod updated event (old)")
		return
	}
	
	newPod, ok := newObj.(*v1.Pod)
	if !ok {
		w.logger.Error("Received non-pod object in pod updated event (new)")
		return
	}
	
	w.logger.WithFields(logrus.Fields{
		"pod":        newPod.Name,
		"namespace":  newPod.Namespace,
		"oldPhase":   oldPod.Status.Phase,
		"newPhase":   newPod.Status.Phase,
		"oldPodIP":   oldPod.Status.PodIP,
		"newPodIP":   newPod.Status.PodIP,
	}).Debug("Pod updated event")
	
	// Check if either old or new pod is relevant
	if w.isPodRelevant(oldPod) || w.isPodRelevant(newPod) {
		w.podManager.OnPodUpdated(oldPod, newPod)
	}
}

// onPodDeleted handles pod deletion events
func (w *PodWatcher) onPodDeleted(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		// Handle tombstone objects
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			w.logger.Error("Received non-pod object in pod deleted event")
			return
		}
		pod, ok = tombstone.Obj.(*v1.Pod)
		if !ok {
			w.logger.Error("Tombstone contained non-pod object")
			return
		}
	}
	
	w.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
	}).Debug("Pod deleted event")
	
	// Always notify pod manager of deletions in case it was tracking this pod
	w.podManager.OnPodDeleted(pod)
}

// isPodRelevant checks if a pod might be relevant for gateway policies
func (w *PodWatcher) isPodRelevant(pod *v1.Pod) bool {
	// Skip pods that are not running or don't have an IP
	if pod.Status.Phase != v1.PodRunning || pod.Status.PodIP == "" {
		return false
	}
	
	// Skip system pods unless they have specific labels
	if w.isSystemPod(pod) && !w.hasGatewayLabels(pod) {
		return false
	}
	
	// Check if pod has common VPN/gateway labels
	if w.hasGatewayLabels(pod) {
		return true
	}
	
	// Check if pod name suggests it might be a VPN pod
	if w.hasGatewayName(pod) {
		return true
	}
	
	return true // Be inclusive by default
}

// isSystemPod checks if a pod belongs to system namespaces
func (w *PodWatcher) isSystemPod(pod *v1.Pod) bool {
	systemNamespaces := []string{
		"kube-system",
		"kube-public",
		"kube-node-lease",
		"cilium",
		"cilium-system",
	}
	
	for _, ns := range systemNamespaces {
		if pod.Namespace == ns {
			return true
		}
	}
	
	return false
}

// hasGatewayLabels checks if a pod has labels suggesting it might be a gateway
func (w *PodWatcher) hasGatewayLabels(pod *v1.Pod) bool {
	if pod.Labels == nil {
		return false
	}
	
	// Common gateway/VPN labels
	gatewayLabels := []string{
		"app.kubernetes.io/name",
		"app.kubernetes.io/component", 
		"app",
		"component",
		"role",
	}
	
	gatewayValues := []string{
		"gluetun",
		"vpn",
		"gateway",
		"proxy",
		"tunnel",
		"wireguard",
		"openvpn",
	}
	
	for _, labelKey := range gatewayLabels {
		if labelValue, exists := pod.Labels[labelKey]; exists {
			labelValue = strings.ToLower(labelValue)
			for _, gatewayValue := range gatewayValues {
				if strings.Contains(labelValue, gatewayValue) {
					return true
				}
			}
		}
	}
	
	return false
}

// hasGatewayName checks if a pod name suggests it might be a VPN/gateway pod
func (w *PodWatcher) hasGatewayName(pod *v1.Pod) bool {
	name := strings.ToLower(pod.Name)
	
	gatewayNames := []string{
		"gluetun",
		"vpn",
		"gateway",
		"proxy",
		"tunnel",
		"wireguard",
		"openvpn",
		"nordvpn",
		"surfshark",
		"expressvpn",
	}
	
	for _, gatewayName := range gatewayNames {
		if strings.Contains(name, gatewayName) {
			return true
		}
	}
	
	return false
}

// GetPodsBySelector returns pods matching the given label selector
func (w *PodWatcher) GetPodsBySelector(namespace string, selector labels.Selector) ([]*v1.Pod, error) {
	var pods []*v1.Pod
	
	// Get pods from informer cache
	podList := w.podInformer.GetStore().List()
	
	for _, obj := range podList {
		pod, ok := obj.(*v1.Pod)
		if !ok {
			continue
		}
		
		// Filter by namespace if specified
		if namespace != "" && pod.Namespace != namespace {
			continue
		}
		
		// Filter by selector
		if selector != nil {
			podLabels := labels.Set(pod.Labels)
			if !selector.Matches(podLabels) {
				continue
			}
		}
		
		// Only include running pods with IP
		if pod.Status.Phase == v1.PodRunning && pod.Status.PodIP != "" {
			pods = append(pods, pod)
		}
	}
	
	return pods, nil
}

// GetPodByNamespace returns a specific pod by namespace and name
func (w *PodWatcher) GetPodByNamespace(namespace, name string) (*v1.Pod, error) {
	key := fmt.Sprintf("%s/%s", namespace, name)
	
	obj, exists, err := w.podInformer.GetStore().GetByKey(key)
	if err != nil {
		return nil, fmt.Errorf("error getting pod %s: %w", key, err)
	}
	
	if !exists {
		return nil, fmt.Errorf("pod %s not found", key)
	}
	
	pod, ok := obj.(*v1.Pod)
	if !ok {
		return nil, fmt.Errorf("object %s is not a pod", key)
	}
	
	return pod, nil
}

// ListPods returns all pods currently in the cache
func (w *PodWatcher) ListPods() []*v1.Pod {
	var pods []*v1.Pod
	
	podList := w.podInformer.GetStore().List()
	for _, obj := range podList {
		if pod, ok := obj.(*v1.Pod); ok {
			pods = append(pods, pod)
		}
	}
	
	return pods
}

// GetPodCount returns the number of pods in the cache
func (w *PodWatcher) GetPodCount() int {
	return len(w.podInformer.GetStore().List())
}

// IsSynced returns whether the pod informer has synced
func (w *PodWatcher) IsSynced() bool {
	return w.podInformer.HasSynced()
}