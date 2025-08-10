# Pod-Based Egress Gateway API Reference

This document provides a comprehensive API reference for pod-based egress gateway functionality in Cilium.

## CiliumEgressGatewayPolicy API

The `CiliumEgressGatewayPolicy` CRD has been extended to support pod-based gateways alongside the existing node-based functionality.

### API Version

```yaml
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
```

### Schema Reference

#### EgressGatewayPolicy

| Field | Type | Description | Required |
|-------|------|-------------|----------|
| `metadata` | `metav1.ObjectMeta` | Standard Kubernetes metadata | ✓ |
| `spec` | `EgressGatewayPolicySpec` | Policy specification | ✓ |

#### EgressGatewayPolicySpec

| Field | Type | Description | Required |
|-------|------|-------------|----------|
| `selectors` | `[]EndpointSelector` | Select pods that should use this egress gateway | ✓ |
| `destinationCIDRs` | `[]string` | CIDR blocks that should be routed through the gateway | ✓ |
| `excludedCIDRs` | `[]string` | CIDR blocks that should NOT be routed through the gateway | |
| `egressGateway` | `EgressGateway` | Gateway configuration (node or pod based) | ✓ |

#### EgressGateway

The `EgressGateway` object supports both node-based and pod-based configurations. For pod-based gateways, the following fields are available:

| Field | Type | Description | Required | Default |
|-------|------|-------------|----------|---------|
| `nodeSelector` | `EndpointSelector` | Select nodes as gateways (mutually exclusive with pod fields) | | |
| `podSelector` | `EndpointSelector` | Select pods as gateways (mutually exclusive with nodeSelector) | ✓* | |
| `podNamespace` | `string` | Namespace to search for gateway pods | | `""` (all namespaces) |
| `networkNamespace` | `string` | Network namespace mode: `auto`, `host`, or `pod` | | `auto` |
| `interface` | `string` | Specific network interface to use for egress | | Auto-detected |
| `egressIP` | `string` | Specific egress IP address to use | | Auto-detected |

*Required for pod-based gateways

#### EndpointSelector

Standard Cilium endpoint selector supporting label-based pod selection.

| Field | Type | Description |
|-------|------|-------------|
| `matchLabels` | `map[string]string` | Key-value pairs that must match pod labels |
| `matchExpressions` | `[]LabelSelectorRequirement` | More complex label selection expressions |

#### LabelSelectorRequirement

| Field | Type | Description |
|-------|------|-------------|
| `key` | `string` | Label key |
| `operator` | `string` | Selection operator: `In`, `NotIn`, `Exists`, `DoesNotExist` |
| `values` | `[]string` | Array of values for the operator |

### Pod Annotations

Pod gateway behavior can be customized using pod annotations:

#### Health Check Configuration

| Annotation | Type | Description | Default |
|------------|------|-------------|---------|
| `cilium.io/pod-gateway-health-interval` | `duration` | Health check interval | `30s` |
| `cilium.io/pod-gateway-health-timeout` | `duration` | Health check timeout | `5s` |
| `cilium.io/pod-gateway-ping-target` | `string` | IP address to ping for connectivity check | Gateway IP or `8.8.8.8` |
| `cilium.io/pod-gateway-http-endpoint` | `string` | HTTP endpoint path for health check | |
| `cilium.io/pod-gateway-http-port` | `int` | HTTP port for health check | `80` |

#### Network Configuration

| Annotation | Type | Description |
|------------|------|-------------|
| `cilium.io/pod-gateway-interface` | `string` | Override interface detection |
| `cilium.io/pod-gateway-egress-ip` | `string` | Override egress IP detection |
| `cilium.io/pod-gateway-network-mode` | `string` | Override network namespace mode |

## Configuration Examples

### Basic Pod Gateway

```yaml
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: basic-pod-gateway
spec:
  selectors:
  - podSelector:
      matchLabels:
        app: my-application
  
  destinationCIDRs:
  - "0.0.0.0/0"
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
```

### Advanced Pod Gateway with Interface Selection

```yaml
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: advanced-pod-gateway
spec:
  selectors:
  - podSelector:
      matchLabels:
        tier: backend
      matchExpressions:
      - key: environment
        operator: In
        values: ["production", "staging"]
  
  destinationCIDRs:
  - "203.0.113.0/24"
  - "198.51.100.0/24"
  
  excludedCIDRs:
  - "10.0.0.0/8"
  - "172.16.0.0/12"
  - "192.168.0.0/16"
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
        location: europe
    podNamespace: vpn-system
    networkNamespace: auto
    interface: tun0
```

### Multiple Gateway Policies

```yaml
# Policy 1: Route US traffic through US VPN
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: us-traffic-via-us-vpn
spec:
  selectors:
  - podSelector:
      matchLabels:
        geo.target: us
  
  destinationCIDRs:
  - "208.0.0.0/8"
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
        server.country: us
    podNamespace: vpn-us

---
# Policy 2: Route EU traffic through EU VPN
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: eu-traffic-via-eu-vpn
spec:
  selectors:
  - podSelector:
      matchLabels:
        geo.target: eu
  
  destinationCIDRs:
  - "185.0.0.0/8"
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
        server.country: switzerland
    podNamespace: vpn-eu
```

## Network Namespace Modes

### Auto Mode (`auto`)

Cilium automatically determines the appropriate network namespace:

- If pod uses host networking → host namespace
- If pod uses pod networking → pod namespace
- Automatically detects VPN interfaces

```yaml
egressGateway:
  networkNamespace: auto  # Default
```

### Host Mode (`host`)

Forces use of the host network namespace:

```yaml
egressGateway:
  networkNamespace: host
```

### Pod Mode (`pod`)

Forces use of the pod's network namespace:

```yaml
egressGateway:
  networkNamespace: pod
```

## Interface Selection

### Automatic Detection

Cilium automatically detects VPN interfaces using these patterns:
- `tun*` (OpenVPN, gluetun)
- `wg*` (WireGuard) 
- `tap*` (TAP interfaces)
- `utun*` (macOS/iOS VPN)

```yaml
egressGateway:
  # No interface specified - auto-detection
  podSelector:
    matchLabels:
      app.kubernetes.io/name: gluetun
```

### Explicit Interface

```yaml
egressGateway:
  interface: tun0  # Specific interface
```

### By Egress IP

```yaml
egressGateway:
  egressIP: 203.0.113.100  # Find interface with this IP
```

## Health Check Configuration

### HTTP Health Checks

```yaml
metadata:
  annotations:
    cilium.io/pod-gateway-http-endpoint: "/health"
    cilium.io/pod-gateway-http-port: "8080"
```

### Ping Health Checks

```yaml
metadata:
  annotations:
    cilium.io/pod-gateway-ping-target: "1.1.1.1"
```

### Custom Health Check Intervals

```yaml
metadata:
  annotations:
    cilium.io/pod-gateway-health-interval: "60s"
    cilium.io/pod-gateway-health-timeout: "10s"
```

## Prometheus Metrics

### Available Metrics

| Metric Name | Type | Description | Labels |
|-------------|------|-------------|--------|
| `cilium_pod_gateway_total` | Counter | Total pod gateways by status | `gateway_type`, `status` |
| `cilium_pod_gateway_policy_total` | Counter | Total pod gateway policies | `policy_name`, `status` |
| `cilium_pod_gateway_traffic_bytes_total` | Counter | Traffic bytes through pod gateways | `pod_gateway_name`, `pod_gateway_namespace`, `interface` |
| `cilium_pod_gateway_traffic_packets_total` | Counter | Traffic packets through pod gateways | `pod_gateway_name`, `pod_gateway_namespace`, `interface` |
| `cilium_pod_gateway_setup_duration_seconds` | Histogram | Pod gateway setup duration | `pod_gateway_name`, `pod_gateway_namespace` |
| `cilium_pod_gateway_network_introspection_duration_seconds` | Histogram | Network introspection duration | `pod_gateway_name`, `pod_gateway_namespace`, `network_namespace` |
| `cilium_pod_gateway_errors_total` | Counter | Pod gateway errors by type | `error_type`, `pod_gateway_name`, `pod_gateway_namespace` |
| `cilium_pod_gateway_health_status` | Gauge | Health status of pod gateways (1=healthy) | `pod_gateway_name`, `pod_gateway_namespace`, `interface` |
| `cilium_pod_gateway_last_seen_timestamp` | Gauge | Timestamp when pod gateway was last seen healthy | `pod_gateway_name`, `pod_gateway_namespace` |

### Metric Labels

#### Standard Labels

| Label | Description | Example Values |
|-------|-------------|----------------|
| `pod_gateway_name` | Name of the gateway pod | `gluetun-vpn-abc123` |
| `pod_gateway_namespace` | Namespace of the gateway pod | `vpn-system` |
| `policy_name` | Name of the egress gateway policy | `apps-via-vpn` |
| `interface` | Network interface name | `tun0`, `wg0` |
| `gateway_type` | Type of gateway | `pod`, `node` |
| `network_namespace` | Network namespace mode | `auto`, `host`, `pod` |
| `status` | Status of operation or resource | `active`, `pending`, `failed`, `success`, `error` |

#### Error Type Labels

| Error Type | Description |
|------------|-------------|
| `network_introspection` | Failed to introspect pod network namespace |
| `pod_selection` | Failed to select appropriate gateway pod |
| `bpf_map_update` | Failed to update BPF maps |
| `endpoint_resolution` | Failed to resolve Cilium endpoint |
| `interface_not_found` | Specified interface not found in pod |
| `vpn_interface_not_found` | No VPN interface found in pod |
| `network_validation` | Network connectivity validation failed |
| `policy_configuration` | Invalid policy configuration |

### Example Prometheus Queries

```prometheus
# Active pod gateways
sum(cilium_pod_gateway_total{status="active"})

# Pod gateway health status
avg_over_time(cilium_pod_gateway_health_status[5m])

# Traffic rate through pod gateways
rate(cilium_pod_gateway_traffic_bytes_total[5m])

# Pod gateway setup latency (95th percentile)
histogram_quantile(0.95, cilium_pod_gateway_setup_duration_seconds_bucket)

# Error rate by type
rate(cilium_pod_gateway_errors_total[5m])

# Network introspection performance
histogram_quantile(0.50, cilium_pod_gateway_network_introspection_duration_seconds_bucket)
```

## Validation Rules

### Policy Validation

1. **Mutual Exclusivity**: Cannot specify both `nodeSelector` and `podSelector`
2. **Required Fields**: Must specify either `nodeSelector` or `podSelector`
3. **CIDR Validation**: All CIDR blocks must be valid IPv4/IPv6 networks
4. **Interface Names**: Interface names must follow Linux interface naming conventions

### Pod Selection Validation

1. **Label Selector**: Must be valid Kubernetes label selector
2. **Namespace**: If specified, namespace must exist
3. **Pod Existence**: At least one matching pod must exist and be running

### Network Configuration Validation

1. **Interface Existence**: Specified interface must exist in target namespace
2. **IP Address**: Specified egress IP must be assigned to an interface
3. **Network Mode**: Must be one of `auto`, `host`, or `pod`

## Status and Conditions

### Policy Status

The `CiliumEgressGatewayPolicy` includes status information about pod gateway state:

```yaml
status:
  conditions:
  - type: Ready
    status: "True"
    reason: PodGatewayConfigured
    message: "Pod gateway successfully configured"
  - type: PodGatewayAvailable
    status: "True" 
    reason: PodFound
    message: "Gateway pod found and configured"
```

### Condition Types

| Type | Description |
|------|-------------|
| `Ready` | Policy is ready and active |
| `PodGatewayAvailable` | Gateway pod is available and healthy |
| `BPFMapsUpdated` | BPF maps successfully updated |
| `NetworkConfigured` | Network configuration resolved |

## Error Handling

### Common Error Conditions

#### No Matching Pods

```yaml
status:
  conditions:
  - type: PodGatewayAvailable
    status: "False"
    reason: NoMatchingPods
    message: "No pods match the specified selector"
```

#### Interface Not Found

```yaml
status:
  conditions:
  - type: NetworkConfigured
    status: "False"
    reason: InterfaceNotFound
    message: "Specified interface 'tun0' not found in pod namespace"
```

#### BPF Map Update Failed

```yaml
status:
  conditions:
  - type: BPFMapsUpdated
    status: "False"
    reason: BPFMapUpdateFailed
    message: "Failed to update BPF maps: permission denied"
```

## Migration Guide

### From Node-Based to Pod-Based Gateways

1. **Identify Current Policies**:
```bash
kubectl get ciliumegressgatewaypolicies -o yaml
```

2. **Create Pod-Based Equivalent**:
```yaml
# Old node-based policy
egressGateway:
  nodeSelector:
    matchLabels:
      node.kubernetes.io/instance-type: vpn-node

# New pod-based policy  
egressGateway:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: gluetun
  podNamespace: vpn-system
```

3. **Validate Traffic Flow**:
```bash
# Test connectivity from application pod
kubectl exec app-pod -- curl -s https://ipinfo.io/json
```

4. **Remove Old Policies**:
```bash
kubectl delete ciliumegressgatewaypolicy old-node-policy
```

## Troubleshooting

### Debug Commands

```bash
# List all egress gateway policies
kubectl get ciliumegressgatewaypolicies -o wide

# Check policy status
kubectl describe ciliumegressgatewaypolicy my-policy

# View Cilium agent logs
kubectl logs -n kube-system ds/cilium -f | grep pod-gateway

# Check BPF maps
kubectl exec -n kube-system ds/cilium -- cilium bpf egress list

# View metrics
curl -s http://cilium-agent:9962/metrics | grep cilium_pod_gateway
```

### Common Issues and Solutions

1. **Pod not selected as gateway** → Verify label selectors and pod status
2. **Interface not found** → Check network namespace mode and interface name
3. **Health checks failing** → Verify health check configuration and connectivity
4. **BPF map errors** → Check Cilium permissions and kernel compatibility

For more detailed troubleshooting, see the [Troubleshooting Guide](../troubleshooting/pod-gateways.md).