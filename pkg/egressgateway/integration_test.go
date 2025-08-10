// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build integration_tests

package egressgateway

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/cilium/cilium/pkg/k8s/client"
	"github.com/cilium/cilium/pkg/policy/api"
)

// Integration test suite for pod gateway functionality
type PodGatewayIntegrationSuite struct {
	t                *testing.T
	logger           logrus.FieldLogger
	k8sClient        client.Clientset
	podManager       *PodGatewayManager
	healthMonitor    *PodGatewayHealthMonitor
	metrics          *PodGatewayMetrics
	netnsManager     *NetworkNamespaceManager
	
	// Test pods and policies
	testPods         []*v1.Pod
	testPolicies     []*policyGatewayConfig
	
	// Test cleanup
	cleanupFuncs     []func()
}

// NewPodGatewayIntegrationSuite creates a new integration test suite
func NewPodGatewayIntegrationSuite(t *testing.T) *PodGatewayIntegrationSuite {
	logger := logrus.New()
	logger.SetLevel(logrus.DebugLevel)
	
	// Create fake Kubernetes client
	fakeClient := fake.NewSimpleClientset()
	k8sClient := client.Clientset{
		Interface: fakeClient,
	}
	
	// Create test components
	metrics := NewPodGatewayMetrics(logger)
	healthMonitor := NewPodGatewayHealthMonitor(logger, k8sClient, metrics)
	netnsManager := NewNetworkNamespaceManager(logger, k8sClient)
	
	// Create mock endpoint manager
	mockEndpointManager := &MockEndpointManager{}
	
	podManager := NewPodGatewayManager(logger, k8sClient, mockEndpointManager)
	
	return &PodGatewayIntegrationSuite{
		t:             t,
		logger:        logger,
		k8sClient:     k8sClient,
		podManager:    podManager,
		healthMonitor: healthMonitor,
		metrics:       metrics,
		netnsManager:  netnsManager,
		cleanupFuncs:  make([]func(), 0),
	}
}

// MockEndpointManager implements EndpointManager for testing
type MockEndpointManager struct{}

func (m *MockEndpointManager) GetEndpointID(pod *v1.Pod) (uint32, error) {
	// Generate deterministic endpoint ID based on pod name
	hash := fnv.New32a()
	hash.Write([]byte(pod.Name))
	return hash.Sum32() & 0x0FFF, nil
}

// SetUp sets up the test environment
func (suite *PodGatewayIntegrationSuite) SetUp() error {
	ctx := context.Background()
	
	// Start components
	if err := suite.podManager.Start(ctx); err != nil {
		return fmt.Errorf("failed to start pod manager: %w", err)
	}
	
	if err := suite.healthMonitor.Start(ctx); err != nil {
		return fmt.Errorf("failed to start health monitor: %w", err)
	}
	
	// Register metrics
	if err := suite.metrics.RegisterMetrics(); err != nil {
		return fmt.Errorf("failed to register metrics: %w", err)
	}
	
	// Create test pods and policies
	suite.createTestPods()
	suite.createTestPolicies()
	
	// Add cleanup
	suite.cleanupFuncs = append(suite.cleanupFuncs, func() {
		suite.podManager.Stop()
		suite.healthMonitor.Stop()
	})
	
	return nil
}

// TearDown cleans up the test environment
func (suite *PodGatewayIntegrationSuite) TearDown() {
	for _, cleanup := range suite.cleanupFuncs {
		cleanup()
	}
}

// createTestPods creates test pods for integration testing
func (suite *PodGatewayIntegrationSuite) createTestPods() {
	// Create gluetun VPN pod
	gluetunPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gluetun-vpn",
			Namespace: "vpn",
			UID:       types.UID("gluetun-uid-123"),
			Labels: map[string]string{
				"app.kubernetes.io/name": "gluetun",
				"app.kubernetes.io/component": "vpn",
			},
			Annotations: map[string]string{
				"cilium.io/pod-gateway-health-interval": "10s",
				"cilium.io/pod-gateway-ping-target":     "8.8.8.8",
			},
		},
		Spec: v1.PodSpec{
			NodeName: "test-node-1",
			Containers: []v1.Container{
				{
					Name:  "gluetun",
					Image: "qmcgaw/gluetun:latest",
				},
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.244.1.100",
		},
	}
	
	// Create WireGuard VPN pod
	wireguardPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "wireguard-client",
			Namespace: "vpn",
			UID:       types.UID("wireguard-uid-456"),
			Labels: map[string]string{
				"app": "wireguard",
				"component": "vpn-client",
			},
		},
		Spec: v1.PodSpec{
			NodeName: "test-node-2",
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.244.2.200",
		},
	}
	
	// Create regular app pod (should not be selected as gateway)
	appPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-app",
			Namespace: "default",
			UID:       types.UID("app-uid-789"),
			Labels: map[string]string{
				"app": "test-application",
			},
		},
		Spec: v1.PodSpec{
			NodeName: "test-node-1",
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.244.1.50",
		},
	}
	
	suite.testPods = []*v1.Pod{gluetunPod, wireguardPod, appPod}
	
	// Add pods to fake Kubernetes client
	for _, pod := range suite.testPods {
		_, err := suite.k8sClient.CoreV1().Pods(pod.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
		require.NoError(suite.t, err)
	}
}

// createTestPolicies creates test policies for integration testing
func (suite *PodGatewayIntegrationSuite) createTestPolicies() {
	// Policy for gluetun VPN pod
	gluetunPolicy := &policyGatewayConfig{
		gatewayType:      GatewayTypePod,
		podSelector:      api.NewESFromK8sLabelSelector("", &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"app.kubernetes.io/name": "gluetun",
			},
		}),
		podNamespace:     "vpn",
		networkNamespace: "auto",
		iface:            "tun0",
	}
	
	// Policy for WireGuard pod with egress IP
	wireguardPolicy := &policyGatewayConfig{
		gatewayType:      GatewayTypePod,
		podSelector:      api.NewESFromK8sLabelSelector("", &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"app": "wireguard",
			},
		}),
		podNamespace:     "vpn",
		networkNamespace: "pod",
		iface:            "wg0",
	}
	
	suite.testPolicies = []*policyGatewayConfig{gluetunPolicy, wireguardPolicy}
}

// TestPodGatewayLifecycle tests the complete lifecycle of pod gateways
func TestPodGatewayLifecycle(t *testing.T) {
	suite := NewPodGatewayIntegrationSuite(t)
	require.NoError(t, suite.SetUp())
	defer suite.TearDown()
	
	ctx := context.Background()
	
	t.Run("AddPodGatewayPolicy", func(t *testing.T) {
		// Add gluetun policy
		err := suite.podManager.AddPolicy("gluetun-policy", suite.testPolicies[0])
		assert.NoError(t, err)
		
		// Verify policy was added
		suite.podManager.mu.RLock()
		_, exists := suite.podManager.policies["gluetun-policy"]
		suite.podManager.mu.RUnlock()
		assert.True(t, exists, "Policy should be added to manager")
	})
	
	t.Run("PodSelection", func(t *testing.T) {
		// Simulate pod addition
		gluetunPod := suite.testPods[0]
		suite.podManager.OnPodAdded(gluetunPod)
		
		// Wait for async processing
		time.Sleep(100 * time.Millisecond)
		
		// Verify pod was selected as gateway
		suite.podManager.mu.RLock()
		gatewayInfo, exists := suite.podManager.gatewayPods[gluetunPod.UID]
		suite.podManager.mu.RUnlock()
		
		assert.True(t, exists, "Gluetun pod should be selected as gateway")
		assert.Equal(t, gluetunPod.Name, gatewayInfo.Pod.Name)
		assert.Equal(t, PodGatewayStatusPending, gatewayInfo.Status)
	})
	
	t.Run("HealthMonitoring", func(t *testing.T) {
		gluetunPod := suite.testPods[0]
		testInterface := &NetInterface{
			Name:    "tun0",
			IP:      net.ParseIP("192.168.1.1"),
			Index:   10,
			MTU:     1500,
			Type:    "tun",
			Gateway: net.ParseIP("192.168.1.1"),
		}
		
		// Add pod for health monitoring
		err := suite.healthMonitor.AddPodGateway(gluetunPod, testInterface)
		assert.NoError(t, err)
		
		// Verify health monitoring was set up
		healthResult, exists := suite.healthMonitor.GetHealthStatus(gluetunPod)
		assert.True(t, exists, "Health monitoring should be set up")
		assert.Equal(t, HealthStatusUnknown, healthResult.Status)
		assert.Equal(t, "tun0", healthResult.Interface)
	})
	
	t.Run("PodUpdate", func(t *testing.T) {
		gluetunPod := suite.testPods[0]
		
		// Create updated pod with new IP
		updatedPod := gluetunPod.DeepCopy()
		updatedPod.Status.PodIP = "10.244.1.101"
		
		// Simulate pod update
		suite.podManager.OnPodUpdated(gluetunPod, updatedPod)
		
		// Wait for async processing
		time.Sleep(100 * time.Millisecond)
		
		// Verify pod gateway was updated
		suite.podManager.mu.RLock()
		gatewayInfo, exists := suite.podManager.gatewayPods[updatedPod.UID]
		suite.podManager.mu.RUnlock()
		
		assert.True(t, exists, "Updated pod should still be tracked")
		assert.Equal(t, "10.244.1.101", gatewayInfo.PodIP.String())
	})
	
	t.Run("PodDeletion", func(t *testing.T) {
		gluetunPod := suite.testPods[0]
		
		// Simulate pod deletion
		suite.podManager.OnPodDeleted(gluetunPod)
		suite.healthMonitor.RemovePodGateway(gluetunPod)
		
		// Wait for async processing
		time.Sleep(100 * time.Millisecond)
		
		// Verify pod gateway was removed
		suite.podManager.mu.RLock()
		_, exists := suite.podManager.gatewayPods[gluetunPod.UID]
		suite.podManager.mu.RUnlock()
		
		assert.False(t, exists, "Deleted pod should be removed from gateway tracking")
		
		// Verify health monitoring was removed
		_, healthExists := suite.healthMonitor.GetHealthStatus(gluetunPod)
		assert.False(t, healthExists, "Health monitoring should be removed")
	})
	
	t.Run("PolicyRemoval", func(t *testing.T) {
		// Remove policy
		err := suite.podManager.RemovePolicy("gluetun-policy")
		assert.NoError(t, err)
		
		// Verify policy was removed
		suite.podManager.mu.RLock()
		_, exists := suite.podManager.policies["gluetun-policy"]
		suite.podManager.mu.RUnlock()
		assert.False(t, exists, "Policy should be removed from manager")
	})
}

// TestPodSelectionLogic tests pod selection logic
func TestPodSelectionLogic(t *testing.T) {
	suite := NewPodGatewayIntegrationSuite(t)
	require.NoError(t, suite.SetUp())
	defer suite.TearDown()
	
	t.Run("GluetunPodSelection", func(t *testing.T) {
		gluetunPod := suite.testPods[0] // has gluetun labels
		policy := suite.testPolicies[0] // selects gluetun labels
		
		matches := suite.podManager.podMatchesPolicy(gluetunPod, policy)
		assert.True(t, matches, "Gluetun pod should match gluetun policy")
	})
	
	t.Run("WireGuardPodSelection", func(t *testing.T) {
		wireguardPod := suite.testPods[1] // has wireguard labels
		policy := suite.testPolicies[1]   // selects wireguard labels
		
		matches := suite.podManager.podMatchesPolicy(wireguardPod, policy)
		assert.True(t, matches, "WireGuard pod should match WireGuard policy")
	})
	
	t.Run("AppPodNotSelected", func(t *testing.T) {
		appPod := suite.testPods[2]     // regular app pod
		policy := suite.testPolicies[0] // selects gluetun labels
		
		matches := suite.podManager.podMatchesPolicy(appPod, policy)
		assert.False(t, matches, "App pod should not match VPN policy")
	})
	
	t.Run("NamespaceFiltering", func(t *testing.T) {
		// Create pod in wrong namespace
		wrongNamespacePod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "gluetun-wrong-ns",
				Namespace: "wrong-namespace", // Policy expects 'vpn' namespace
				Labels: map[string]string{
					"app.kubernetes.io/name": "gluetun",
				},
			},
		}
		
		policy := suite.testPolicies[0] // expects 'vpn' namespace
		
		matches := suite.podManager.podMatchesPolicy(wrongNamespacePod, policy)
		assert.False(t, matches, "Pod in wrong namespace should not match")
	})
}

// TestHealthMonitoring tests health monitoring functionality
func TestHealthMonitoring(t *testing.T) {
	suite := NewPodGatewayIntegrationSuite(t)
	require.NoError(t, suite.SetUp())
	defer suite.TearDown()
	
	gluetunPod := suite.testPods[0]
	testInterface := &NetInterface{
		Name:    "tun0",
		IP:      net.ParseIP("192.168.1.1"),
		Index:   10,
		MTU:     1500,
		Type:    "tun",
		Gateway: net.ParseIP("192.168.1.1"),
	}
	
	t.Run("HealthCheckConfiguration", func(t *testing.T) {
		err := suite.healthMonitor.AddPodGateway(gluetunPod, testInterface)
		assert.NoError(t, err)
		
		// Verify health check was configured from pod annotations
		suite.healthMonitor.mu.RLock()
		healthCheck, exists := suite.healthMonitor.healthChecks[string(gluetunPod.UID)]
		suite.healthMonitor.mu.RUnlock()
		
		assert.True(t, exists, "Health check should be configured")
		assert.Equal(t, 10*time.Second, healthCheck.CheckInterval, "Check interval should be from annotation")
		assert.Equal(t, "8.8.8.8", healthCheck.PingTarget.String(), "Ping target should be from annotation")
	})
	
	t.Run("HealthStatusTransitions", func(t *testing.T) {
		podKey := string(gluetunPod.UID)
		
		// Initially unknown
		result, _ := suite.healthMonitor.GetHealthStatus(gluetunPod)
		assert.Equal(t, HealthStatusUnknown, result.Status)
		
		// Simulate successful health checks
		suite.healthMonitor.mu.Lock()
		result = suite.healthMonitor.healthResults[podKey]
		result.ConsecutiveSuccess = 2
		result.Status = HealthStatusHealthy
		suite.healthMonitor.mu.Unlock()
		
		result, _ = suite.healthMonitor.GetHealthStatus(gluetunPod)
		assert.Equal(t, HealthStatusHealthy, result.Status)
		
		// Simulate health check failures
		suite.healthMonitor.mu.Lock()
		result = suite.healthMonitor.healthResults[podKey]
		result.ConsecutiveFailure = 3
		result.ConsecutiveSuccess = 0
		result.Status = HealthStatusUnhealthy
		suite.healthMonitor.mu.Unlock()
		
		result, _ = suite.healthMonitor.GetHealthStatus(gluetunPod)
		assert.Equal(t, HealthStatusUnhealthy, result.Status)
	})
	
	t.Run("AllHealthStatuses", func(t *testing.T) {
		// Add second pod for monitoring
		wireguardPod := suite.testPods[1]
		wgInterface := &NetInterface{
			Name: "wg0",
			IP:   net.ParseIP("10.8.0.2"),
			Type: "wireguard",
		}
		
		err := suite.healthMonitor.AddPodGateway(wireguardPod, wgInterface)
		assert.NoError(t, err)
		
		// Get all health statuses
		allStatuses := suite.healthMonitor.GetAllHealthStatuses()
		assert.Len(t, allStatuses, 2, "Should have health status for both pods")
		
		_, hasGluetun := allStatuses[string(gluetunPod.UID)]
		_, hasWireGuard := allStatuses[string(wireguardPod.UID)]
		assert.True(t, hasGluetun, "Should have gluetun health status")
		assert.True(t, hasWireGuard, "Should have WireGuard health status")
	})
}

// TestErrorHandling tests error handling scenarios
func TestErrorHandling(t *testing.T) {
	suite := NewPodGatewayIntegrationSuite(t)
	require.NoError(t, suite.SetUp())
	defer suite.TearDown()
	
	t.Run("InvalidPolicyType", func(t *testing.T) {
		invalidPolicy := &policyGatewayConfig{
			gatewayType: GatewayTypeNode, // Wrong type for pod gateway
		}
		
		err := suite.podManager.AddPolicy("invalid-policy", invalidPolicy)
		assert.Error(t, err, "Should reject non-pod gateway policy")
		assert.Contains(t, err.Error(), "not a pod gateway policy")
	})
	
	t.Run("NonExistentPolicyRemoval", func(t *testing.T) {
		err := suite.podManager.RemovePolicy("non-existent-policy")
		assert.Error(t, err, "Should error when removing non-existent policy")
		assert.Contains(t, err.Error(), "not found")
	})
	
	t.Run("PodWithoutIP", func(t *testing.T) {
		podWithoutIP := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "no-ip-pod",
				Labels: map[string]string{
					"app.kubernetes.io/name": "gluetun",
				},
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				// No PodIP set
			},
		}
		
		// Should not be processed as gateway
		suite.podManager.OnPodAdded(podWithoutIP)
		
		// Wait for processing
		time.Sleep(50 * time.Millisecond)
		
		// Verify pod was not selected
		suite.podManager.mu.RLock()
		_, exists := suite.podManager.gatewayPods[podWithoutIP.UID]
		suite.podManager.mu.RUnlock()
		assert.False(t, exists, "Pod without IP should not be selected as gateway")
	})
}

// BenchmarkPodGatewayOperations benchmarks pod gateway operations
func BenchmarkPodGatewayOperations(b *testing.B) {
	suite := NewPodGatewayIntegrationSuite(&testing.T{})
	require.NoError(&testing.T{}, suite.SetUp())
	defer suite.TearDown()
	
	policy := suite.testPolicies[0]
	pods := make([]*v1.Pod, b.N)
	
	// Create test pods
	for i := 0; i < b.N; i++ {
		pods[i] = &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("bench-pod-%d", i),
				Namespace: "vpn",
				UID:       types.UID(fmt.Sprintf("bench-uid-%d", i)),
				Labels: map[string]string{
					"app.kubernetes.io/name": "gluetun",
				},
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				PodIP: fmt.Sprintf("10.244.1.%d", i%254+1),
			},
		}
	}
	
	b.ResetTimer()
	
	b.Run("PodMatching", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			suite.podManager.podMatchesPolicy(pods[i], policy)
		}
	})
	
	b.Run("PodAddition", func(b *testing.B) {
		err := suite.podManager.AddPolicy("bench-policy", policy)
		require.NoError(b, err)
		
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			suite.podManager.OnPodAdded(pods[i])
		}
	})
}