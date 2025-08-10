// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	// "context"  // Unused in simplified version
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"

	"github.com/cilium/cilium/pkg/metrics"
	"github.com/cilium/cilium/pkg/metrics/metric"
)

const (
	// Pod gateway metric labels
	LabelPodGatewayName      = "pod_gateway_name"
	LabelPodGatewayNamespace = "pod_gateway_namespace"
	LabelPolicyName          = "policy_name"
	LabelInterface           = "interface"
	LabelGatewayType         = "gateway_type"
	LabelNetworkNamespace    = "network_namespace"
	LabelErrorType           = "error_type"
	LabelStatus              = "status"
)

// Pod gateway metric subsystem
const subsystemPodGateway = "pod_gateway"

var (
	// Pod gateway metrics
	podGatewayTotal = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "total",
		Help:      "Total number of pod gateways by type and status",
	}, []string{LabelGatewayType, LabelStatus})

	podGatewayPolicyTotal = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "policy_total",
		Help:      "Total number of pod gateway policies",
	}, []string{LabelPolicyName, LabelStatus})

	podGatewayTrafficBytes = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "traffic_bytes_total",
		Help:      "Total bytes of traffic routed through pod gateways",
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace, LabelInterface})

	podGatewayTrafficPackets = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "traffic_packets_total", 
		Help:      "Total packets routed through pod gateways",
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace, LabelInterface})

	podGatewaySetupDuration = metric.NewHistogramVec(metric.HistogramOpts{
		Subsystem: subsystemPodGateway,
		Name:      "setup_duration_seconds",
		Help:      "Time taken to set up pod gateways",
		Buckets:   prometheus.DefBuckets,
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace})

	podGatewayNetworkIntrospectionDuration = metric.NewHistogramVec(metric.HistogramOpts{
		Subsystem: subsystemPodGateway,
		Name:      "network_introspection_duration_seconds",
		Help:      "Time taken for network namespace introspection",
		Buckets:   []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1.0, 2.0, 5.0},
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace, LabelNetworkNamespace})

	podGatewayErrors = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "errors_total",
		Help:      "Total number of pod gateway errors",
	}, []string{LabelErrorType, LabelPodGatewayName, LabelPodGatewayNamespace})

	podGatewayInterfacesDiscovered = metric.NewGaugeVec(metric.GaugeOpts{
		Subsystem: subsystemPodGateway,
		Name:      "interfaces_discovered",
		Help:      "Number of network interfaces discovered in pod",
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace})

	podGatewayVPNInterfacesFound = metric.NewGaugeVec(metric.GaugeOpts{
		Subsystem: subsystemPodGateway,
		Name:      "vpn_interfaces_found",
		Help:      "Number of VPN interfaces found in pod",
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace})

	podGatewayHealth = metric.NewGaugeVec(metric.GaugeOpts{
		Subsystem: subsystemPodGateway,
		Name:      "health_status",
		Help:      "Health status of pod gateways (1=healthy, 0=unhealthy)",
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace, LabelInterface})

	podGatewayLastSeen = metric.NewGaugeVec(metric.GaugeOpts{
		Subsystem: subsystemPodGateway,
		Name:      "last_seen_timestamp",
		Help:      "Timestamp of when pod gateway was last seen healthy",
	}, []string{LabelPodGatewayName, LabelPodGatewayNamespace})

	podGatewayBPFMapOperations = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "bpf_map_operations_total",
		Help:      "Total BPF map operations for pod gateways",
	}, []string{"operation", "map_name", LabelStatus})

	podGatewayPodEvents = metric.NewCounterVec(metric.CounterOpts{
		Subsystem: subsystemPodGateway,
		Name:      "pod_events_total",
		Help:      "Total pod lifecycle events processed",
	}, []string{"event_type", LabelPodGatewayName, LabelPodGatewayNamespace})
)

// PodGatewayMetrics handles metrics collection for pod gateways
type PodGatewayMetrics struct {
	logger logrus.FieldLogger
}

// NewPodGatewayMetrics creates a new pod gateway metrics collector
func NewPodGatewayMetrics(logger logrus.FieldLogger) *PodGatewayMetrics {
	return &PodGatewayMetrics{
		logger: logger.WithField("component", "pod-gateway-metrics"),
	}
}

// RegisterMetrics registers all pod gateway metrics with Prometheus
func (m *PodGatewayMetrics) RegisterMetrics() error {
	metricsToRegister := []prometheus.Collector{
		podGatewayTotal,
		podGatewayPolicyTotal,
		podGatewayTrafficBytes,
		podGatewayTrafficPackets,
		podGatewaySetupDuration,
		podGatewayNetworkIntrospectionDuration,
		podGatewayErrors,
		podGatewayInterfacesDiscovered,
		podGatewayVPNInterfacesFound,
		podGatewayHealth,
		podGatewayLastSeen,
		podGatewayBPFMapOperations,
		podGatewayPodEvents,
	}

	for _, collector := range metricsToRegister {
		if err := metrics.Register(collector); err != nil {
			m.logger.WithError(err).Error("Failed to register pod gateway metric")
			return err
		}
	}

	m.logger.Info("Pod gateway metrics registered successfully")
	return nil
}

// Metric recording methods

// RecordPodGatewayCreated records when a pod gateway is created
func (m *PodGatewayMetrics) RecordPodGatewayCreated(gatewayType string, status string) {
	podGatewayTotal.WithLabelValues(gatewayType, status).Inc()
}

// RecordPodGatewayDeleted records when a pod gateway is deleted  
func (m *PodGatewayMetrics) RecordPodGatewayDeleted(gatewayType string) {
	// Note: Counter metrics don't have Dec() method, would need to use a Gauge for this
	// or track deletions as separate counter
	podGatewayTotal.WithLabelValues(gatewayType, "deleted").Inc()
}

// RecordPolicyOperation records policy add/remove operations
func (m *PodGatewayMetrics) RecordPolicyOperation(policyName string, status string) {
	podGatewayPolicyTotal.WithLabelValues(policyName, status).Inc()
}

// RecordTrafficBytes records bytes of traffic routed through pod gateway
func (m *PodGatewayMetrics) RecordTrafficBytes(podName, podNamespace, iface string, bytes uint64) {
	podGatewayTrafficBytes.WithLabelValues(podName, podNamespace, iface).Add(float64(bytes))
}

// RecordTrafficPackets records packets routed through pod gateway
func (m *PodGatewayMetrics) RecordTrafficPackets(podName, podNamespace, iface string, packets uint64) {
	podGatewayTrafficPackets.WithLabelValues(podName, podNamespace, iface).Add(float64(packets))
}

// RecordSetupDuration records time taken to set up a pod gateway
func (m *PodGatewayMetrics) RecordSetupDuration(podName, podNamespace string, duration time.Duration) {
	podGatewaySetupDuration.WithLabelValues(podName, podNamespace).Observe(duration.Seconds())
}

// RecordNetworkIntrospectionDuration records network namespace introspection time
func (m *PodGatewayMetrics) RecordNetworkIntrospectionDuration(podName, podNamespace, netnsMode string, duration time.Duration) {
	podGatewayNetworkIntrospectionDuration.WithLabelValues(podName, podNamespace, netnsMode).Observe(duration.Seconds())
}

// RecordError records different types of pod gateway errors
func (m *PodGatewayMetrics) RecordError(errorType, podName, podNamespace string) {
	podGatewayErrors.WithLabelValues(errorType, podName, podNamespace).Inc()
}

// SetInterfacesDiscovered sets the number of interfaces discovered
func (m *PodGatewayMetrics) SetInterfacesDiscovered(podName, podNamespace string, count int) {
	podGatewayInterfacesDiscovered.WithLabelValues(podName, podNamespace).Set(float64(count))
}

// SetVPNInterfacesFound sets the number of VPN interfaces found
func (m *PodGatewayMetrics) SetVPNInterfacesFound(podName, podNamespace string, count int) {
	podGatewayVPNInterfacesFound.WithLabelValues(podName, podNamespace).Set(float64(count))
}

// SetHealthStatus sets the health status of a pod gateway
func (m *PodGatewayMetrics) SetHealthStatus(podName, podNamespace, iface string, healthy bool) {
	value := float64(0)
	if healthy {
		value = 1
	}
	podGatewayHealth.WithLabelValues(podName, podNamespace, iface).Set(value)
	
	// Update last seen timestamp if healthy
	if healthy {
		podGatewayLastSeen.WithLabelValues(podName, podNamespace).SetToCurrentTime()
	}
}

// RecordBPFMapOperation records BPF map operations
func (m *PodGatewayMetrics) RecordBPFMapOperation(operation, mapName, status string) {
	podGatewayBPFMapOperations.WithLabelValues(operation, mapName, status).Inc()
}

// RecordPodEvent records pod lifecycle events
func (m *PodGatewayMetrics) RecordPodEvent(eventType, podName, podNamespace string) {
	podGatewayPodEvents.WithLabelValues(eventType, podName, podNamespace).Inc()
}

// Error types for metrics
const (
	ErrorTypeNetworkIntrospection = "network_introspection"
	ErrorTypePodSelection         = "pod_selection"
	ErrorTypeBPFMapUpdate         = "bpf_map_update"
	ErrorTypeEndpointResolution   = "endpoint_resolution"
	ErrorTypeInterfaceNotFound    = "interface_not_found"
	ErrorTypeVPNInterfaceNotFound = "vpn_interface_not_found"
	ErrorTypeNetworkValidation    = "network_validation"
	ErrorTypePolicyConfiguration  = "policy_configuration"
	ErrorTypeContainerRuntime     = "container_runtime"
	ErrorTypeNetworkNamespace     = "network_namespace"
)

// Pod gateway statuses for metrics
const (
	StatusActive  = "active"
	StatusPending = "pending" 
	StatusFailed  = "failed"
	StatusSuccess = "success"
	StatusError   = "error"
)

// BPF map operation types for metrics
const (
	BPFMapOperationAdd    = "add"
	BPFMapOperationUpdate = "update"
	BPFMapOperationDelete = "delete"
	BPFMapOperationLookup = "lookup"
)

// Pod event types for metrics
const (
	PodEventTypeAdd    = "add"
	PodEventTypeUpdate = "update" 
	PodEventTypeDelete = "delete"
)