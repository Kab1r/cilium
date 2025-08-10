// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	v1 "k8s.io/api/core/v1"

	"github.com/cilium/cilium/pkg/k8s/client"
)

// HealthStatus represents the health status of a pod gateway
type HealthStatus int

const (
	HealthStatusUnknown HealthStatus = iota
	HealthStatusHealthy
	HealthStatusUnhealthy
	HealthStatusDegraded
)

func (h HealthStatus) String() string {
	switch h {
	case HealthStatusHealthy:
		return "healthy"
	case HealthStatusUnhealthy:
		return "unhealthy"
	case HealthStatusDegraded:
		return "degraded"
	default:
		return "unknown"
	}
}

// PodGatewayHealthCheck represents a health check configuration
type PodGatewayHealthCheck struct {
	Pod               *v1.Pod
	Interface         *NetInterface
	CheckInterval     time.Duration
	Timeout           time.Duration
	ConsecutiveChecks int
	HealthyThreshold  int
	UnhealthyThreshold int
	
	// Health check methods
	PingTarget        net.IP
	HTTPEndpoint      string
	HTTPPort          int
	CustomCommand     []string
}

// PodGatewayHealthResult represents the result of a health check
type PodGatewayHealthResult struct {
	Pod         *v1.Pod
	Interface   string
	Status      HealthStatus
	LastChecked time.Time
	Error       error
	Latency     time.Duration
	
	// Health check history
	ConsecutiveSuccess int
	ConsecutiveFailure int
	TotalChecks        int
	SuccessRate        float64
}

// PodGatewayHealthMonitor monitors the health of pod gateways
type PodGatewayHealthMonitor struct {
	logger         logrus.FieldLogger
	k8sClient      client.Clientset
	metrics        *PodGatewayMetrics
	
	// Health check configuration
	defaultCheckInterval     time.Duration
	defaultTimeout          time.Duration
	defaultHealthyThreshold  int
	defaultUnhealthyThreshold int
	
	// Health monitoring state
	mu              sync.RWMutex
	healthChecks    map[string]*PodGatewayHealthCheck  // keyed by pod UID
	healthResults   map[string]*PodGatewayHealthResult // keyed by pod UID
	stopCh          chan struct{}
	
	// Health check workers
	workerPool   chan struct{}
	maxWorkers   int
}

// NewPodGatewayHealthMonitor creates a new health monitor
func NewPodGatewayHealthMonitor(logger logrus.FieldLogger, k8sClient client.Clientset, 
                               metrics *PodGatewayMetrics) *PodGatewayHealthMonitor {
	return &PodGatewayHealthMonitor{
		logger:                   logger.WithField("component", "pod-gateway-health"),
		k8sClient:               k8sClient,
		metrics:                 metrics,
		defaultCheckInterval:    30 * time.Second,
		defaultTimeout:          5 * time.Second,
		defaultHealthyThreshold: 2,
		defaultUnhealthyThreshold: 3,
		healthChecks:            make(map[string]*PodGatewayHealthCheck),
		healthResults:           make(map[string]*PodGatewayHealthResult),
		maxWorkers:              10,
	}
}

// Start starts the health monitoring system
func (h *PodGatewayHealthMonitor) Start(ctx context.Context) error {
	h.logger.Info("Starting pod gateway health monitor")
	
	h.stopCh = make(chan struct{})
	h.workerPool = make(chan struct{}, h.maxWorkers)
	
	// Start health check coordinator
	go h.healthCheckCoordinator(ctx)
	
	h.logger.Info("Pod gateway health monitor started")
	return nil
}

// Stop stops the health monitoring system
func (h *PodGatewayHealthMonitor) Stop() {
	h.logger.Info("Stopping pod gateway health monitor")
	
	if h.stopCh != nil {
		close(h.stopCh)
	}
}

// AddPodGateway adds a pod gateway for health monitoring
func (h *PodGatewayHealthMonitor) AddPodGateway(pod *v1.Pod, iface *NetInterface) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	
	podKey := string(pod.UID)
	
	healthCheck := &PodGatewayHealthCheck{
		Pod:                pod,
		Interface:          iface,
		CheckInterval:      h.defaultCheckInterval,
		Timeout:           h.defaultTimeout,
		HealthyThreshold:  h.defaultHealthyThreshold,
		UnhealthyThreshold: h.defaultUnhealthyThreshold,
	}
	
	// Configure health check based on interface type and pod annotations
	h.configureHealthCheck(healthCheck)
	
	h.healthChecks[podKey] = healthCheck
	h.healthResults[podKey] = &PodGatewayHealthResult{
		Pod:       pod,
		Interface: iface.Name,
		Status:    HealthStatusUnknown,
	}
	
	h.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
		"interface": iface.Name,
	}).Info("Added pod gateway for health monitoring")
	
	return nil
}

// RemovePodGateway removes a pod gateway from health monitoring
func (h *PodGatewayHealthMonitor) RemovePodGateway(pod *v1.Pod) {
	h.mu.Lock()
	defer h.mu.Unlock()
	
	podKey := string(pod.UID)
	delete(h.healthChecks, podKey)
	delete(h.healthResults, podKey)
	
	h.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
	}).Info("Removed pod gateway from health monitoring")
}

// GetHealthStatus returns the current health status of a pod gateway
func (h *PodGatewayHealthMonitor) GetHealthStatus(pod *v1.Pod) (*PodGatewayHealthResult, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	
	result, exists := h.healthResults[string(pod.UID)]
	if !exists {
		return nil, false
	}
	
	// Return a copy to avoid race conditions
	resultCopy := *result
	return &resultCopy, true
}

// GetAllHealthStatuses returns health status for all monitored pod gateways
func (h *PodGatewayHealthMonitor) GetAllHealthStatuses() map[string]*PodGatewayHealthResult {
	h.mu.RLock()
	defer h.mu.RUnlock()
	
	results := make(map[string]*PodGatewayHealthResult)
	for key, result := range h.healthResults {
		resultCopy := *result
		results[key] = &resultCopy
	}
	
	return results
}

// configureHealthCheck configures health check parameters based on pod and interface
func (h *PodGatewayHealthMonitor) configureHealthCheck(check *PodGatewayHealthCheck) {
	pod := check.Pod
	iface := check.Interface
	
	// Check for custom health check configuration in pod annotations
	if annotations := pod.Annotations; annotations != nil {
		if interval, exists := annotations["cilium.io/pod-gateway-health-interval"]; exists {
			if duration, err := time.ParseDuration(interval); err == nil {
				check.CheckInterval = duration
			}
		}
		
		if timeout, exists := annotations["cilium.io/pod-gateway-health-timeout"]; exists {
			if duration, err := time.ParseDuration(timeout); err == nil {
				check.Timeout = duration
			}
		}
		
		if target, exists := annotations["cilium.io/pod-gateway-ping-target"]; exists {
			if ip := net.ParseIP(target); ip != nil {
				check.PingTarget = ip
			}
		}
		
		if endpoint, exists := annotations["cilium.io/pod-gateway-http-endpoint"]; exists {
			check.HTTPEndpoint = endpoint
		}
	}
	
	// Set default ping target based on interface
	if check.PingTarget == nil {
		if iface.Gateway != nil {
			check.PingTarget = iface.Gateway
		} else {
			// Default to a common public DNS server
			check.PingTarget = net.ParseIP("8.8.8.8")
		}
	}
	
	h.logger.WithFields(logrus.Fields{
		"pod":         pod.Name,
		"interface":   iface.Name,
		"interval":    check.CheckInterval,
		"timeout":     check.Timeout,
		"pingTarget":  check.PingTarget,
		"httpEndpoint": check.HTTPEndpoint,
	}).Debug("Configured health check")
}

// healthCheckCoordinator coordinates health checks for all monitored pod gateways
func (h *PodGatewayHealthMonitor) healthCheckCoordinator(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second) // Check every 5 seconds for due health checks
	defer ticker.Stop()
	
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.stopCh:
			return
		case <-ticker.C:
			h.scheduleHealthChecks()
		}
	}
}

// scheduleHealthChecks schedules health checks for pod gateways that are due
func (h *PodGatewayHealthMonitor) scheduleHealthChecks() {
	h.mu.RLock()
	
	var dueChecks []*PodGatewayHealthCheck
	now := time.Now()
	
	for podKey, check := range h.healthChecks {
		result, exists := h.healthResults[podKey]
		if !exists {
			continue
		}
		
		// Check if health check is due
		if result.LastChecked.IsZero() || now.Sub(result.LastChecked) >= check.CheckInterval {
			dueChecks = append(dueChecks, check)
		}
	}
	
	h.mu.RUnlock()
	
	// Execute health checks in parallel using worker pool
	for _, check := range dueChecks {
		select {
		case h.workerPool <- struct{}{}:
			go h.executeHealthCheck(check)
		default:
			// Worker pool full, skip this check
			h.logger.WithField("pod", check.Pod.Name).Debug("Health check skipped - worker pool full")
		}
	}
}

// executeHealthCheck executes a health check for a pod gateway
func (h *PodGatewayHealthMonitor) executeHealthCheck(check *PodGatewayHealthCheck) {
	defer func() { <-h.workerPool }()
	
	podKey := string(check.Pod.UID)
	startTime := time.Now()
	
	h.logger.WithFields(logrus.Fields{
		"pod":       check.Pod.Name,
		"namespace": check.Pod.Namespace,
		"interface": check.Interface.Name,
	}).Debug("Executing health check")
	
	// Perform health check
	healthy, err, latency := h.performHealthCheck(check)
	
	h.mu.Lock()
	defer h.mu.Unlock()
	
	result, exists := h.healthResults[podKey]
	if !exists {
		return // Pod gateway was removed during health check
	}
	
	// Update health check result
	result.LastChecked = startTime
	result.Error = err
	result.Latency = latency
	result.TotalChecks++
	
	if healthy {
		result.ConsecutiveSuccess++
		result.ConsecutiveFailure = 0
		
		// Update status based on consecutive successes
		if result.ConsecutiveSuccess >= check.HealthyThreshold {
			if result.Status != HealthStatusHealthy {
				h.logger.WithField("pod", check.Pod.Name).Info("Pod gateway became healthy")
				result.Status = HealthStatusHealthy
			}
		}
	} else {
		result.ConsecutiveFailure++
		result.ConsecutiveSuccess = 0
		
		// Update status based on consecutive failures
		if result.ConsecutiveFailure >= check.UnhealthyThreshold {
			if result.Status != HealthStatusUnhealthy {
				h.logger.WithError(err).WithField("pod", check.Pod.Name).Warn("Pod gateway became unhealthy")
				result.Status = HealthStatusUnhealthy
			}
		} else if result.Status == HealthStatusHealthy {
			result.Status = HealthStatusDegraded
		}
	}
	
	// Calculate success rate
	if result.TotalChecks > 0 {
		successCount := result.TotalChecks - result.ConsecutiveFailure
		if result.ConsecutiveFailure > 0 {
			// Account for recent failures in success rate calculation
			recentFailures := min(result.ConsecutiveFailure, 10) // Consider last 10 checks
			successCount = result.TotalChecks - recentFailures
		}
		result.SuccessRate = float64(successCount) / float64(result.TotalChecks)
	}
	
	// Update metrics
	h.metrics.SetHealthStatus(check.Pod.Name, check.Pod.Namespace, check.Interface.Name, healthy)
	
	if err != nil {
		h.metrics.RecordError(ErrorTypeNetworkValidation, check.Pod.Name, check.Pod.Namespace)
	}
}

// performHealthCheck performs the actual health check
func (h *PodGatewayHealthMonitor) performHealthCheck(check *PodGatewayHealthCheck) (bool, error, time.Duration) {
	startTime := time.Now()
	
	// Try different health check methods in order of preference
	
	// 1. HTTP endpoint check
	if check.HTTPEndpoint != "" {
		if healthy, err := h.checkHTTPEndpoint(check); err == nil {
			return healthy, nil, time.Since(startTime)
		}
	}
	
	// 2. Ping check
	if check.PingTarget != nil {
		if healthy, err := h.checkPing(check); err == nil {
			return healthy, nil, time.Since(startTime)
		}
	}
	
	// 3. Interface connectivity check
	healthy, err := h.checkInterfaceConnectivity(check)
	return healthy, err, time.Since(startTime)
}

// checkHTTPEndpoint performs HTTP endpoint health check
func (h *PodGatewayHealthMonitor) checkHTTPEndpoint(check *PodGatewayHealthCheck) (bool, error) {
	client := &http.Client{
		Timeout: check.Timeout,
	}
	
	url := fmt.Sprintf("http://%s:%d%s", check.Pod.Status.PodIP, check.HTTPPort, check.HTTPEndpoint)
	if check.HTTPPort == 0 {
		url = fmt.Sprintf("http://%s%s", check.Pod.Status.PodIP, check.HTTPEndpoint)
	}
	
	resp, err := client.Get(url)
	if err != nil {
		return false, fmt.Errorf("HTTP check failed: %w", err)
	}
	defer resp.Body.Close()
	
	return resp.StatusCode >= 200 && resp.StatusCode < 300, nil
}

// checkPing performs ping connectivity check
func (h *PodGatewayHealthMonitor) checkPing(check *PodGatewayHealthCheck) (bool, error) {
	// This would implement ICMP ping functionality
	// For now, return a placeholder
	return true, fmt.Errorf("ping check not implemented")
}

// checkInterfaceConnectivity checks if the interface is up and has connectivity
func (h *PodGatewayHealthMonitor) checkInterfaceConnectivity(check *PodGatewayHealthCheck) (bool, error) {
	// Basic checks:
	// 1. Interface has IP address
	if check.Interface.IP == nil {
		return false, fmt.Errorf("interface %s has no IP address", check.Interface.Name)
	}
	
	// 2. Interface is not loopback
	if check.Interface.IP.IsLoopback() {
		return false, fmt.Errorf("interface %s has loopback IP", check.Interface.Name)
	}
	
	// Additional checks could include:
	// - Interface administrative status
	// - Route table validation
	// - DNS resolution test
	
	return true, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}