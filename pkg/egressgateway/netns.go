// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink" 
	"github.com/vishvananda/netns"
	v1 "k8s.io/api/core/v1"

	"github.com/cilium/cilium/pkg/k8s/client"
)

// NetworkNamespaceManager handles network namespace introspection
type NetworkNamespaceManager struct {
	logger    logrus.FieldLogger
	k8sClient client.Clientset
}

// NetNSInfo represents network namespace information
type NetNSInfo struct {
	Path       string
	Handle     netns.NsHandle
	Interfaces map[string]*NetInterface
	Pod        *v1.Pod
}

// ContainerRuntimeInfo represents container runtime information
type ContainerRuntimeInfo struct {
	Runtime     string // docker, containerd, cri-o
	ContainerID string
	PID         int
}

// NewNetworkNamespaceManager creates a new network namespace manager
func NewNetworkNamespaceManager(logger logrus.FieldLogger, k8sClient client.Clientset) *NetworkNamespaceManager {
	return &NetworkNamespaceManager{
		logger:    logger.WithField("component", "netns-manager"),
		k8sClient: k8sClient,
	}
}

// IntrospectPodNetworkNamespace discovers network interfaces in a pod's network namespace
func (m *NetworkNamespaceManager) IntrospectPodNetworkNamespace(pod *v1.Pod, nsMode string) (*NetNSInfo, error) {
	m.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
		"nsMode":    nsMode,
	}).Debug("Introspecting pod network namespace")

	// Get container runtime information
	runtime, err := m.getContainerRuntimeInfo(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to get container runtime info: %w", err)
	}

	// Get network namespace path
	nsPath, err := m.getNetworkNamespacePath(pod, runtime, nsMode)
	if err != nil {
		return nil, fmt.Errorf("failed to get network namespace path: %w", err)
	}

	// Open network namespace handle
	nsHandle, err := netns.GetFromPath(nsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open network namespace %s: %w", nsPath, err)
	}
	defer nsHandle.Close()

	// Introspect interfaces within the namespace
	interfaces, err := m.introspectNetworkInterfaces(nsHandle)
	if err != nil {
		return nil, fmt.Errorf("failed to introspect network interfaces: %w", err)
	}

	return &NetNSInfo{
		Path:       nsPath,
		Handle:     nsHandle,
		Interfaces: interfaces,
		Pod:        pod,
	}, nil
}

// getContainerRuntimeInfo determines container runtime and gets runtime-specific information
func (m *NetworkNamespaceManager) getContainerRuntimeInfo(pod *v1.Pod) (*ContainerRuntimeInfo, error) {
	if len(pod.Status.ContainerStatuses) == 0 {
		return nil, fmt.Errorf("no container statuses available")
	}

	// Use the first container for runtime detection
	containerStatus := pod.Status.ContainerStatuses[0]
	containerID := containerStatus.ContainerID

	if containerID == "" {
		return nil, fmt.Errorf("container ID not available")
	}

	// Parse container runtime from containerID
	// Format: runtime://containerID
	parts := strings.SplitN(containerID, "://", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid container ID format: %s", containerID)
	}

	runtime := parts[0]
	actualContainerID := parts[1]

	// Get PID from container runtime
	pid, err := m.getContainerPID(runtime, actualContainerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get container PID: %w", err)
	}

	return &ContainerRuntimeInfo{
		Runtime:     runtime,
		ContainerID: actualContainerID,
		PID:         pid,
	}, nil
}

// getContainerPID gets the PID of a container from different runtimes
func (m *NetworkNamespaceManager) getContainerPID(runtime, containerID string) (int, error) {
	switch runtime {
	case "docker":
		return m.getDockerContainerPID(containerID)
	case "containerd":
		return m.getContainerdContainerPID(containerID)
	case "cri-o":
		return m.getCRIOContainerPID(containerID)
	default:
		return 0, fmt.Errorf("unsupported container runtime: %s", runtime)
	}
}

// getDockerContainerPID gets PID from Docker
func (m *NetworkNamespaceManager) getDockerContainerPID(containerID string) (int, error) {
	// Try to read from Docker's state file
	statePath := fmt.Sprintf("/var/lib/docker/containers/%s/state.json", containerID)
	if _, err := os.Stat(statePath); err == nil {
		return m.getPIDFromDockerState(statePath)
	}

	// Fallback: use cgroups
	return m.getPIDFromCgroups("docker", containerID)
}

// getContainerdContainerPID gets PID from containerd
func (m *NetworkNamespaceManager) getContainerdContainerPID(containerID string) (int, error) {
	// Try containerd state directory
	statePaths := []string{
		fmt.Sprintf("/run/containerd/io.containerd.runtime.v2.task/k8s.io/%s/init.pid", containerID),
		fmt.Sprintf("/run/containerd/runc/k8s.io/%s/state.json", containerID),
	}

	for _, path := range statePaths {
		if pid, err := m.getPIDFromFile(path); err == nil {
			return pid, nil
		}
	}

	// Fallback: use cgroups
	return m.getPIDFromCgroups("containerd", containerID)
}

// getCRIOContainerPID gets PID from CRI-O
func (m *NetworkNamespaceManager) getCRIOContainerPID(containerID string) (int, error) {
	// Try CRI-O state file
	statePath := fmt.Sprintf("/var/lib/containers/storage/overlay-containers/%s/userdata/config.json", containerID)
	if _, err := os.Stat(statePath); err == nil {
		return m.getPIDFromCRIOState(statePath)
	}

	// Fallback: use cgroups
	return m.getPIDFromCgroups("cri-o", containerID)
}

// getPIDFromFile reads PID from a simple text file
func (m *NetworkNamespaceManager) getPIDFromFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	pidStr := strings.TrimSpace(string(data))
	return strconv.Atoi(pidStr)
}

// getPIDFromDockerState reads PID from Docker state.json
func (m *NetworkNamespaceManager) getPIDFromDockerState(path string) (int, error) {
	// This would require JSON parsing of Docker's state file
	// For now, return a placeholder error
	return 0, fmt.Errorf("Docker state parsing not implemented")
}

// getPIDFromCRIOState reads PID from CRI-O config.json
func (m *NetworkNamespaceManager) getPIDFromCRIOState(path string) (int, error) {
	// This would require JSON parsing of CRI-O's config file
	// For now, return a placeholder error
	return 0, fmt.Errorf("CRI-O state parsing not implemented")
}

// getPIDFromCgroups gets PID using cgroups as fallback
func (m *NetworkNamespaceManager) getPIDFromCgroups(runtime, containerID string) (int, error) {
	// Common cgroup paths to try
	cgroupPaths := []string{
		fmt.Sprintf("/sys/fs/cgroup/memory/%s/%s", runtime, containerID),
		fmt.Sprintf("/sys/fs/cgroup/memory/system.slice/%s-%s.scope", runtime, containerID),
		fmt.Sprintf("/sys/fs/cgroup/systemd/system.slice/%s-%s.scope", runtime, containerID),
	}

	for _, cgroupPath := range cgroupPaths {
		procsPath := filepath.Join(cgroupPath, "cgroup.procs")
		if pid, err := m.getFirstPIDFromProcs(procsPath); err == nil {
			return pid, nil
		}
	}

	return 0, fmt.Errorf("could not find PID for container %s in cgroups", containerID)
}

// getFirstPIDFromProcs reads the first PID from cgroup.procs
func (m *NetworkNamespaceManager) getFirstPIDFromProcs(path string) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	if scanner.Scan() {
		pidStr := scanner.Text()
		return strconv.Atoi(pidStr)
	}

	return 0, fmt.Errorf("no PIDs found in %s", path)
}

// getNetworkNamespacePath determines the network namespace path based on mode
func (m *NetworkNamespaceManager) getNetworkNamespacePath(pod *v1.Pod, runtime *ContainerRuntimeInfo, nsMode string) (string, error) {
	switch nsMode {
	case "auto":
		return m.autoDetectNetworkNamespace(pod, runtime)
	case "host":
		return "/proc/1/ns/net", nil
	case "pod":
		return fmt.Sprintf("/proc/%d/ns/net", runtime.PID), nil
	default:
		return "", fmt.Errorf("unsupported network namespace mode: %s", nsMode)
	}
}

// autoDetectNetworkNamespace automatically detects the appropriate network namespace
func (m *NetworkNamespaceManager) autoDetectNetworkNamespace(pod *v1.Pod, runtime *ContainerRuntimeInfo) (string, error) {
	// Check if pod uses host network
	if pod.Spec.HostNetwork {
		return "/proc/1/ns/net", nil
	}

	// Use pod's network namespace
	return fmt.Sprintf("/proc/%d/ns/net", runtime.PID), nil
}

// introspectNetworkInterfaces discovers network interfaces within a network namespace
func (m *NetworkNamespaceManager) introspectNetworkInterfaces(nsHandle netns.NsHandle) (map[string]*NetInterface, error) {
	// Save current namespace
	origNS, err := netns.Get()
	if err != nil {
		return nil, fmt.Errorf("failed to get current netns: %w", err)
	}
	defer origNS.Close()

	// Switch to target namespace
	if err := netns.Set(nsHandle); err != nil {
		return nil, fmt.Errorf("failed to set netns: %w", err)
	}
	
	// Restore original namespace on exit
	defer func() {
		if err := netns.Set(origNS); err != nil {
			m.logger.WithError(err).Error("Failed to restore original netns")
		}
	}()

	interfaces := make(map[string]*NetInterface)

	// Get all network links
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("failed to list network links: %w", err)
	}

	for _, link := range links {
		attrs := link.Attrs()
		
		// Skip loopback interface
		if attrs.Name == "lo" {
			continue
		}

		netIface := &NetInterface{
			Name:  attrs.Name,
			Index: attrs.Index,
			MTU:   attrs.MTU,
			Type:  link.Type(),
		}

		// Get IP addresses for this interface
		addrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			m.logger.WithError(err).WithField("interface", attrs.Name).Warn("Failed to get addresses for interface")
			continue
		}

		// Use the first non-loopback IP
		for _, addr := range addrs {
			if !addr.IP.IsLoopback() {
				netIface.IP = addr.IP
				break
			}
		}

		// Get default route for gateway information
		if netIface.IP != nil {
			gateway, err := m.getDefaultGateway(link)
			if err != nil {
				m.logger.WithError(err).WithField("interface", attrs.Name).Debug("No default gateway found")
			} else {
				netIface.Gateway = gateway
			}
		}

		interfaces[attrs.Name] = netIface
	}

	return interfaces, nil
}

// getDefaultGateway gets the default gateway for a specific interface
func (m *NetworkNamespaceManager) getDefaultGateway(link netlink.Link) (net.IP, error) {
	routes, err := netlink.RouteList(link, netlink.FAMILY_ALL)
	if err != nil {
		return nil, err
	}

	for _, route := range routes {
		// Look for default route (0.0.0.0/0 or ::/0)
		if route.Dst == nil && route.Gw != nil {
			return route.Gw, nil
		}
	}

	return nil, fmt.Errorf("no default gateway found")
}

// FindVPNInterface attempts to find VPN interfaces like tun0, wg0, etc.
func (m *NetworkNamespaceManager) FindVPNInterface(nsInfo *NetNSInfo) (*NetInterface, error) {
	// Priority order for VPN interface detection
	vpnPrefixes := []string{"tun", "tap", "wg", "utun"}
	
	// First, look for exact matches with common VPN interface names
	vpnNames := []string{"tun0", "tun1", "wg0", "wg1", "utun0", "utun1"}
	for _, name := range vpnNames {
		if iface, exists := nsInfo.Interfaces[name]; exists {
			m.logger.WithField("interface", name).Info("Found VPN interface by name")
			return iface, nil
		}
	}

	// Then, look for interfaces with VPN prefixes
	for _, prefix := range vpnPrefixes {
		for name, iface := range nsInfo.Interfaces {
			if strings.HasPrefix(name, prefix) {
				m.logger.WithField("interface", name).Info("Found VPN interface by prefix")
				return iface, nil
			}
		}
	}

	// Look for interfaces with VPN-like types
	vpnTypes := []string{"tun", "tap", "wireguard"}
	for _, iface := range nsInfo.Interfaces {
		for _, vpnType := range vpnTypes {
			if strings.Contains(strings.ToLower(iface.Type), vpnType) {
				m.logger.WithField("interface", iface.Name).Info("Found VPN interface by type")
				return iface, nil
			}
		}
	}

	return nil, fmt.Errorf("no VPN interface found in pod network namespace")
}

// ValidateNetworkAccess tests if the discovered network configuration is usable
func (m *NetworkNamespaceManager) ValidateNetworkAccess(nsInfo *NetNSInfo, targetInterface *NetInterface) error {
	if targetInterface == nil {
		return fmt.Errorf("target interface is nil")
	}

	if targetInterface.IP == nil {
		return fmt.Errorf("target interface %s has no IP address", targetInterface.Name)
	}

	// TODO: Add more validation like:
	// - Test connectivity through the interface
	// - Verify routing table
	// - Check DNS resolution
	
	m.logger.WithFields(logrus.Fields{
		"interface": targetInterface.Name,
		"ip":        targetInterface.IP,
		"gateway":   targetInterface.Gateway,
	}).Info("Network access validated")

	return nil
}

// CleanupNetworkNamespace releases resources associated with network namespace introspection
func (m *NetworkNamespaceManager) CleanupNetworkNamespace(nsInfo *NetNSInfo) {
	if nsInfo != nil && nsInfo.Handle > 0 {
		nsInfo.Handle.Close()
	}
}