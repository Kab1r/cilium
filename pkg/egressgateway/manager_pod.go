// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"context"
	"fmt"
	"hash/fnv"
	"net"
	// "net/netip"  // Unused in simplified version
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	// "k8s.io/apimachinery/pkg/labels"  // Unused in simplified version
	"k8s.io/apimachinery/pkg/types"

	"github.com/cilium/cilium/pkg/k8s/client"
	k8sLabels "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/labels"
	// "github.com/cilium/cilium/pkg/policy/api"  // Unused in simplified version
)

// Common types are now defined in types.go

// EndpointManager interface for Cilium endpoint management integration
type EndpointManager interface {
	GetEndpointID(pod *v1.Pod) (uint32, error)
}

// PodGatewayManager manages pod-based egress gateways
type PodGatewayManager struct {
	logger          logrus.FieldLogger
	k8sClient       client.Clientset
	endpointManager EndpointManager
	
	// Pod gateway cache and state
	mu              sync.RWMutex
	gatewayPods     map[types.UID]*PodGatewayInfo  // keyed by pod UID
	policies        map[string]*policyGatewayConfig // keyed by policy name
	
	// BPF map management  
	bpfMapManager   *SimpleBPFMapManager
	
	// Network namespace management
	netnsManager    *NetworkNamespaceManager
}

// PodGatewayInfo represents information about a pod acting as gateway
type PodGatewayInfo struct {
	Pod           *v1.Pod
	Config        *policyGatewayConfig
	EndpointID    uint32
	NodeIP        net.IP
	PodIP         net.IP
	Interfaces    map[string]*NetInterface // keyed by interface name
	LastUpdated   time.Time
	Status        PodGatewayStatus
}

type PodGatewayStatus int

const (
	PodGatewayStatusPending PodGatewayStatus = iota
	PodGatewayStatusActive
	PodGatewayStatusFailed
)



// NewPodGatewayManager creates a new pod gateway manager
func NewPodGatewayManager(logger logrus.FieldLogger, k8sClient client.Clientset, 
                          endpointManager EndpointManager) *PodGatewayManager {
	return &PodGatewayManager{
		logger:          logger.WithField("component", "pod-gateway-manager"),
		k8sClient:       k8sClient,
		endpointManager: endpointManager,
		gatewayPods:     make(map[types.UID]*PodGatewayInfo),
		policies:        make(map[string]*policyGatewayConfig),
		bpfMapManager:   NewSimpleBPFMapManager(logger),
		netnsManager:    NewNetworkNamespaceManager(logger, k8sClient),
	}
}

// Start starts the pod gateway manager
func (m *PodGatewayManager) Start(ctx context.Context) error {
	m.logger.Info("Starting pod gateway manager")
	
	// Start BPF map manager
	if err := m.bpfMapManager.Start(); err != nil {
		return fmt.Errorf("failed to start BPF map manager: %w", err)
	}
	
	m.logger.Info("Pod gateway manager started successfully")
	return nil
}

// Stop stops the pod gateway manager
func (m *PodGatewayManager) Stop() {
	m.logger.Info("Stopping pod gateway manager")
	m.bpfMapManager.Stop()
}

// AddPolicy adds or updates a pod gateway policy
func (m *PodGatewayManager) AddPolicy(policyName string, config *policyGatewayConfig) error {
	if config.gatewayType != GatewayTypePod {
		return fmt.Errorf("policy %s is not a pod gateway policy", policyName)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Store policy configuration
	m.policies[policyName] = config

	// Resolve pod gateway for this policy
	if err := m.resolvePodGateway(config); err != nil {
		m.logger.WithError(err).WithField("policy", policyName).Error("Failed to resolve pod gateway")
		return fmt.Errorf("failed to resolve pod gateway for policy %s: %w", policyName, err)
	}

	m.logger.WithField("policy", policyName).Info("Added pod gateway policy")
	return nil
}

// RemovePolicy removes a pod gateway policy
func (m *PodGatewayManager) RemovePolicy(policyName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, exists := m.policies[policyName]
	if !exists {
		return fmt.Errorf("policy %s not found", policyName)
	}

	// Clean up BPF maps
	if err := m.bpfMapManager.RemovePolicyEntries(policyName); err != nil {
		m.logger.WithError(err).WithField("policy", policyName).Error("Failed to clean up BPF map entries")
	}

	delete(m.policies, policyName)
	m.logger.WithField("policy", policyName).Info("Removed pod gateway policy")
	return nil
}

// OnPodAdded handles pod addition events
func (m *PodGatewayManager) OnPodAdded(pod *v1.Pod) {
	m.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
		"phase":     pod.Status.Phase,
	}).Debug("Pod added")

	if pod.Status.Phase != v1.PodRunning || pod.Status.PodIP == "" {
		return
	}

	m.checkPodForPolicies(pod)
}

// OnPodUpdated handles pod update events
func (m *PodGatewayManager) OnPodUpdated(oldPod, newPod *v1.Pod) {
	// Handle significant pod changes
	if oldPod.Status.PodIP != newPod.Status.PodIP ||
	   oldPod.Status.Phase != newPod.Status.Phase ||
	   !labelsEqual(oldPod.Labels, newPod.Labels) {
		
		m.logger.WithFields(logrus.Fields{
			"pod":       newPod.Name,
			"namespace": newPod.Namespace,
			"oldPhase":  oldPod.Status.Phase,
			"newPhase":  newPod.Status.Phase,
			"oldIP":     oldPod.Status.PodIP,
			"newIP":     newPod.Status.PodIP,
		}).Debug("Pod updated with significant changes")

		// Remove old pod information if it exists
		if oldPod.Status.PodIP != "" {
			m.OnPodDeleted(oldPod)
		}

		// Add new pod information if ready
		if newPod.Status.Phase == v1.PodRunning && newPod.Status.PodIP != "" {
			m.OnPodAdded(newPod)
		}
	}
}

// OnPodDeleted handles pod deletion events
func (m *PodGatewayManager) OnPodDeleted(pod *v1.Pod) {
	m.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
	}).Debug("Pod deleted")

	m.mu.Lock()
	defer m.mu.Unlock()

	gatewayInfo, exists := m.gatewayPods[pod.UID]
	if !exists {
		return
	}

	// Clean up BPF maps
	if err := m.bpfMapManager.RemovePodEntries(gatewayInfo.EndpointID); err != nil {
		m.logger.WithError(err).WithField("pod", pod.Name).Error("Failed to clean up pod BPF entries")
	}

	delete(m.gatewayPods, pod.UID)

	m.logger.WithField("pod", pod.Name).Info("Cleaned up pod gateway")

	// Try to find replacement pod for affected policies
	m.refreshPoliciesAfterPodDeletion(gatewayInfo)
}

// checkPodForPolicies checks if a pod matches any gateway policies
func (m *PodGatewayManager) checkPodForPolicies(pod *v1.Pod) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for policyName, config := range m.policies {
		if m.podMatchesPolicy(pod, config) {
			if err := m.setupPodGateway(pod, config); err != nil {
				m.logger.WithError(err).WithFields(logrus.Fields{
					"pod":    pod.Name,
					"policy": policyName,
				}).Error("Failed to set up pod gateway")
			} else {
				m.logger.WithFields(logrus.Fields{
					"pod":    pod.Name,
					"policy": policyName,
				}).Info("Set up pod gateway")
			}
		}
	}
}

// podMatchesPolicy checks if a pod matches a gateway policy
func (m *PodGatewayManager) podMatchesPolicy(pod *v1.Pod, config *policyGatewayConfig) bool {
	// Check namespace constraint
	if config.podNamespace != "" && config.podNamespace != pod.Namespace {
		return false
	}

	// Check label selector using Cilium's endpoint selector
	podLabels := k8sLabels.Set(pod.Labels)
	return config.podSelector.Matches(podLabels)
}

// setupPodGateway sets up a pod as a gateway
func (m *PodGatewayManager) setupPodGateway(pod *v1.Pod, config *policyGatewayConfig) error {
	// Get Cilium endpoint ID
	endpointID, err := m.getCiliumEndpointID(pod)
	if err != nil {
		return fmt.Errorf("failed to get Cilium endpoint ID: %w", err)
	}

	// Get node IP
	nodeIP, err := m.getNodeIPForPod(pod)
	if err != nil {
		return fmt.Errorf("failed to get node IP: %w", err)
	}

	// Parse pod IP
	podIP := net.ParseIP(pod.Status.PodIP)
	if podIP == nil {
		return fmt.Errorf("invalid pod IP: %s", pod.Status.PodIP)
	}

	// Create pod gateway info
	gatewayInfo := &PodGatewayInfo{
		Pod:         pod,
		Config:      config,
		EndpointID:  endpointID,
		NodeIP:      nodeIP,
		PodIP:       podIP,
		Interfaces:  make(map[string]*NetInterface),
		LastUpdated: time.Now(),
		Status:      PodGatewayStatusPending,
	}

	// Resolve networking configuration
	if err := m.resolveNetworkConfiguration(gatewayInfo); err != nil {
		return fmt.Errorf("failed to resolve network configuration: %w", err)
	}

	// Update BPF maps
	if err := m.bpfMapManager.UpdatePodGateway(gatewayInfo); err != nil {
		return fmt.Errorf("failed to update BPF maps: %w", err)
	}

	gatewayInfo.Status = PodGatewayStatusActive
	m.gatewayPods[pod.UID] = gatewayInfo

	return nil
}

// Helper methods

func (m *PodGatewayManager) resolvePodGateway(config *policyGatewayConfig) error {
	pods, err := m.selectMatchingPods(config)
	if err != nil {
		return err
	}

	if len(pods) == 0 {
		return fmt.Errorf("no pods match the selector")
	}

	// Sort pods by name for consistent selection
	sort.Slice(pods, func(i, j int) bool {
		return pods[i].Name < pods[j].Name
	})

	selectedPod := pods[0]
	return m.setupPodGateway(selectedPod, config)
}

func (m *PodGatewayManager) selectMatchingPods(config *policyGatewayConfig) ([]*v1.Pod, error) {
	listOptions := metav1.ListOptions{
		LabelSelector: config.podSelector.String(),
	}

	var pods []*v1.Pod

	if config.podNamespace != "" {
		// Search in specific namespace
		podList, err := m.k8sClient.CoreV1().Pods(config.podNamespace).List(context.TODO(), listOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to list pods in namespace %s: %w", config.podNamespace, err)
		}

		for i := range podList.Items {
			pod := &podList.Items[i]
			if pod.Status.Phase == v1.PodRunning && pod.Status.PodIP != "" {
				pods = append(pods, pod)
			}
		}
	} else {
		// Search in all namespaces
		podList, err := m.k8sClient.CoreV1().Pods("").List(context.TODO(), listOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to list pods in all namespaces: %w", err)
		}

		for i := range podList.Items {
			pod := &podList.Items[i]
			if pod.Status.Phase == v1.PodRunning && pod.Status.PodIP != "" {
				pods = append(pods, pod)
			}
		}
	}

	return pods, nil
}

func (m *PodGatewayManager) getCiliumEndpointID(pod *v1.Pod) (uint32, error) {
	// Try to get endpoint ID from Cilium endpoint manager
	if m.endpointManager != nil {
		// This would use the actual endpoint manager interface
		// For now, generate a placeholder ID based on pod UID
		hash := fnv.New32a()
		hash.Write([]byte(string(pod.UID)))
		return hash.Sum32() & 0x0FFF, nil // Limit to 12 bits
	}
	
	// Fallback: use pod IP to generate endpoint ID
	if pod.Status.PodIP != "" {
		ipParts := strings.Split(pod.Status.PodIP, ".")
		if len(ipParts) == 4 {
			if lastOctet, err := strconv.Atoi(ipParts[3]); err == nil {
				return uint32(lastOctet), nil
			}
		}
	}
	
	return 0, fmt.Errorf("could not determine endpoint ID for pod %s/%s", pod.Namespace, pod.Name)
}

func (m *PodGatewayManager) getNodeIPForPod(pod *v1.Pod) (net.IP, error) {
	if pod.Spec.NodeName == "" {
		return nil, fmt.Errorf("pod has no assigned node")
	}

	node, err := m.k8sClient.CoreV1().Nodes().Get(context.TODO(), pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get node %s: %w", pod.Spec.NodeName, err)
	}

	// Get internal IP
	for _, addr := range node.Status.Addresses {
		if addr.Type == v1.NodeInternalIP {
			return net.ParseIP(addr.Address), nil
		}
	}

	return nil, fmt.Errorf("no internal IP found for node %s", pod.Spec.NodeName)
}

func (m *PodGatewayManager) resolveNetworkConfiguration(info *PodGatewayInfo) error {
	m.logger.WithField("pod", info.Pod.Name).Debug("Resolving network configuration")
	
	// Introspect the pod's network namespace (simplified)
	nsInfo, err := m.netnsManager.IntrospectPodNetworkNamespace(info.Pod, info.Config.networkNamespace)
	if err != nil {
		return fmt.Errorf("failed to introspect pod network namespace: %w", err)
	}
	defer m.netnsManager.CleanupNetworkNamespace(nsInfo)
	
	// Determine target interface and IP
	var targetInterface *NetInterface
	var egressIP net.IP
	
	if info.Config.iface != "" {
		// Use specified interface
		if netIface, exists := nsInfo.Interfaces[info.Config.iface]; exists {
			targetInterface = netIface
			egressIP = netIface.IP
		} else {
			return fmt.Errorf("specified interface %s not found in pod namespace", info.Config.iface)
		}
	} else if info.Config.egressIP.IsValid() {
		// Use specified egress IP, find matching interface
		egressIP = info.Config.egressIP.AsSlice()
		for _, netIface := range nsInfo.Interfaces {
			if netIface.IP != nil && netIface.IP.Equal(egressIP) {
				targetInterface = netIface
				break
			}
		}
		if targetInterface == nil {
			return fmt.Errorf("no interface found with egress IP %s", egressIP)
		}
	} else {
		// Auto-detect VPN interface
		vpnInterface, err := m.netnsManager.FindVPNInterface(nsInfo)
		if err != nil {
			// Fall back to first non-loopback interface
			for _, netIface := range nsInfo.Interfaces {
				if netIface.IP != nil {
					targetInterface = netIface
					egressIP = netIface.IP
					break
				}
			}
			if targetInterface == nil {
				return fmt.Errorf("no usable interface found in pod namespace")
			}
			m.logger.WithField("interface", targetInterface.Name).Warn("No VPN interface found, using first available interface")
		} else {
			targetInterface = vpnInterface
			egressIP = vpnInterface.IP
			m.logger.WithField("interface", targetInterface.Name).Info("Auto-detected VPN interface")
		}
	}
	
	// Validate network access
	if err := m.netnsManager.ValidateNetworkAccess(nsInfo, targetInterface); err != nil {
		return fmt.Errorf("network access validation failed: %w", err)
	}
	
	// Store the target interface
	info.Interfaces[targetInterface.Name] = &NetInterface{
		Name:    targetInterface.Name,
		IP:      egressIP,
		Index:   targetInterface.Index,
		MTU:     targetInterface.MTU,
		Type:    targetInterface.Type,
		Gateway: targetInterface.Gateway,
	}
	
	m.logger.WithFields(logrus.Fields{
		"interface": targetInterface.Name,
		"ip":        egressIP,
		"mtu":       targetInterface.MTU,
	}).Info("Resolved network configuration for pod gateway")
	
	return nil
}

func (m *PodGatewayManager) refreshPoliciesAfterPodDeletion(deletedInfo *PodGatewayInfo) {
	// Find policies that were using the deleted pod and try to find replacements
	for policyName, config := range m.policies {
		if config.gatewayType == GatewayTypePod {
			// Check if we need to find a new pod for this policy
			if err := m.resolvePodGateway(config); err != nil {
				m.logger.WithError(err).WithField("policy", policyName).Warn("Failed to find replacement pod gateway")
			}
		}
	}
}

// Helper functions

func labelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}