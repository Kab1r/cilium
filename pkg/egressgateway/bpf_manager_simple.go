// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"fmt"
	"sync"

	"github.com/sirupsen/logrus"
)

// SimpleBPFMapManager provides a compilation-friendly implementation
// that can be extended later with actual BPF map integration
type SimpleBPFMapManager struct {
	logger logrus.FieldLogger
	mu     sync.RWMutex
	
	// In-memory tracking for now (would be actual BPF maps in production)
	policyEntries    map[string]*PolicyEntry
	endpointEntries  map[uint32]*EndpointEntry
	interfaceEntries map[string]*InterfaceEntry
}

// PolicyEntry represents a policy entry in memory
type PolicyEntry struct {
	PolicyName string
	EgressIP   string
	EndpointID uint32
	NodeID     uint32
}

// EndpointEntry represents an endpoint entry in memory
type EndpointEntry struct {
	EndpointID uint32
	NodeID     uint32
	PodIP      string
	Interface  string
}

// InterfaceEntry represents an interface entry in memory
type InterfaceEntry struct {
	EndpointID uint32
	Interface  string
	IP         string
	MTU        int
}

// NewSimpleBPFMapManager creates a simple BPF map manager for compilation compatibility
func NewSimpleBPFMapManager(logger logrus.FieldLogger) *SimpleBPFMapManager {
	return &SimpleBPFMapManager{
		logger:           logger.WithField("component", "simple-bpf-map-manager"),
		policyEntries:    make(map[string]*PolicyEntry),
		endpointEntries:  make(map[uint32]*EndpointEntry),
		interfaceEntries: make(map[string]*InterfaceEntry),
	}
}

// Start initializes the BPF map manager
func (m *SimpleBPFMapManager) Start() error {
	m.logger.Info("Starting simple BPF map manager (compilation-compatible mode)")
	return nil
}

// Stop stops the BPF map manager
func (m *SimpleBPFMapManager) Stop() {
	m.logger.Info("Stopping simple BPF map manager")
}

// UpdatePodGateway updates BPF maps with pod gateway information
func (m *SimpleBPFMapManager) UpdatePodGateway(gatewayInfo *PodGatewayInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.logger.WithFields(logrus.Fields{
		"pod":        gatewayInfo.Pod.Name,
		"namespace":  gatewayInfo.Pod.Namespace,
		"endpointID": gatewayInfo.EndpointID,
		"podIP":      gatewayInfo.PodIP,
	}).Info("Updating pod gateway in BPF maps")

	// Update endpoint entry
	endpointKey := gatewayInfo.EndpointID
	m.endpointEntries[endpointKey] = &EndpointEntry{
		EndpointID: gatewayInfo.EndpointID,
		NodeID:     ipToUint32Simple(gatewayInfo.NodeIP),
		PodIP:      gatewayInfo.PodIP.String(),
	}

	// Update interface entries
	for ifaceName, ifaceInfo := range gatewayInfo.Interfaces {
		interfaceKey := fmt.Sprintf("%d-%s", gatewayInfo.EndpointID, ifaceName)
		m.interfaceEntries[interfaceKey] = &InterfaceEntry{
			EndpointID: gatewayInfo.EndpointID,
			Interface:  ifaceName,
			IP:         ifaceInfo.IP.String(),
			MTU:        ifaceInfo.MTU,
		}
	}

	m.logger.WithField("endpointID", gatewayInfo.EndpointID).Debug("Pod gateway BPF maps updated successfully")
	return nil
}

// RemovePodEntries removes all BPF map entries for a pod
func (m *SimpleBPFMapManager) RemovePodEntries(endpointID uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.logger.WithField("endpointID", endpointID).Info("Removing pod gateway from BPF maps")

	// Remove endpoint entry
	delete(m.endpointEntries, endpointID)

	// Remove interface entries
	for key := range m.interfaceEntries {
		if m.interfaceEntries[key].EndpointID == endpointID {
			delete(m.interfaceEntries, key)
		}
	}

	m.logger.WithField("endpointID", endpointID).Debug("Pod gateway BPF entries removed successfully")
	return nil
}

// RemovePolicyEntries removes BPF map entries for a policy
func (m *SimpleBPFMapManager) RemovePolicyEntries(policyName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.logger.WithField("policy", policyName).Info("Removing policy from BPF maps")

	// Remove policy entries
	delete(m.policyEntries, policyName)

	m.logger.WithField("policy", policyName).Debug("Policy BPF entries removed successfully")
	return nil
}

// GetPolicyEntries returns all policy entries (for debugging/monitoring)
func (m *SimpleBPFMapManager) GetPolicyEntries() map[string]*PolicyEntry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	
	result := make(map[string]*PolicyEntry)
	for k, v := range m.policyEntries {
		result[k] = v
	}
	return result
}

// GetEndpointEntries returns all endpoint entries (for debugging/monitoring)
func (m *SimpleBPFMapManager) GetEndpointEntries() map[uint32]*EndpointEntry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	
	result := make(map[uint32]*EndpointEntry)
	for k, v := range m.endpointEntries {
		result[k] = v
	}
	return result
}

// GetInterfaceEntries returns all interface entries (for debugging/monitoring)
func (m *SimpleBPFMapManager) GetInterfaceEntries() map[string]*InterfaceEntry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	
	result := make(map[string]*InterfaceEntry)
	for k, v := range m.interfaceEntries {
		result[k] = v
	}
	return result
}

// Helper functions

func ipToUint32Simple(ip interface{}) uint32 {
	// Simple placeholder for IP to uint32 conversion
	// In real implementation, this would properly convert IP to uint32
	return 0
}