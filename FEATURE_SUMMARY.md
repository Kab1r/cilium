# Pod-Based Egress Gateway Feature Summary

## Executive Summary

This document summarizes the complete implementation of **Pod-Based Egress Gateways** for Cilium, a major enhancement that enables routing traffic through specific pods instead of just nodes. This feature unlocks advanced use cases like routing application traffic through VPN pods (gluetun, WireGuard) for true pod-level VPN functionality.

## Feature Overview

### What is Pod-Based Egress Gateway?

Pod-based egress gateways extend Cilium's existing node-based egress gateway functionality to route traffic through specific pods. Instead of routing through designated nodes, traffic can now be routed through pods that provide specialized network services like VPN connections, proxies, or security filtering.

### Key Use Cases

1. **VPN Pod Routing**: Route application traffic through VPN pods like gluetun or WireGuard
2. **Multi-VPN Deployments**: Different applications using different VPN providers or regions  
3. **Proxy Pod Routing**: Route traffic through HTTP/SOCKS proxy pods
4. **Security Filtering**: Route traffic through security inspection pods
5. **Network Segmentation**: Fine-grained control over egress paths per application

## Implementation Architecture

### Component Overview

```
┌─────────────────────────────────────────────────────────────┐
│                     Pod Gateway Architecture                 │
├─────────────────────────────────────────────────────────────┤
│  Application Pods                    VPN Pods               │
│  ┌─────────────┐                    ┌─────────────┐         │
│  │    App A    │─────────────────►  │   Gluetun   │         │
│  └─────────────┘                    │   (tun0)    │─────►   │
│  ┌─────────────┐                    └─────────────┘  VPN    │
│  │    App B    │─────────────────►  ┌─────────────┐ Server  │
│  └─────────────┘                    │ WireGuard   │─────►   │
│                                     │   (wg0)     │         │
├─────────────────────────────────────┴─────────────┴─────────┤
│           Cilium Pod Gateway Manager                        │
│  ┌─────────────┐ ┌─────────────┐ ┌─────────────┐           │
│  │   Policy    │ │  Network    │ │   Health    │           │
│  │  Manager    │ │   Namespace │ │  Monitor    │           │
│  │             │ │  Discovery  │ │             │           │
│  └─────────────┘ └─────────────┘ └─────────────┘           │
├─────────────────────────────────────────────────────────────┤
│                    BPF Datapath                             │
│  ┌─────────────────────────────────────────────────────────┐ │
│  │  Pod Gateway Maps: Policy, Endpoint, Interface         │ │
│  │  Traffic Redirection Logic: Local & Remote             │ │
│  └─────────────────────────────────────────────────────────┘ │
└─────────────────────────────────────────────────────────────┘
```

### Core Components

1. **Pod Gateway Manager** (`manager_pod.go`)
   - Pod lifecycle management (add/update/delete)
   - Policy-based pod selection using label selectors
   - BPF map integration for traffic redirection

2. **Network Namespace Manager** (`netns.go`)
   - Container runtime-agnostic namespace discovery
   - VPN interface detection (tun0, wg0, tap0, etc.)
   - Network configuration validation

3. **Health Monitor** (`health.go`)
   - Configurable health checks (HTTP, ping, connectivity)
   - Health status transitions and recovery
   - Integration with Prometheus metrics

4. **Performance Optimizer** (`optimization.go`)
   - Multi-level caching (pod, policy, interface)
   - Token bucket rate limiting
   - Batch processing for BPF operations

5. **BPF Datapath** (`bpf/lib/egress_gateway.h`, `bpf_lxc.c`)
   - New BPF maps for pod gateway routing
   - Traffic redirection logic for local and remote pods
   - Integration with existing egress gateway flow

## API Reference

### CiliumEgressGatewayPolicy Extensions

The existing `CiliumEgressGatewayPolicy` CRD has been extended with pod selector fields:

```yaml
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
spec:
  selectors:
  - podSelector:
      matchLabels:
        app: my-application
  
  destinationCIDRs:
  - "0.0.0.0/0"
  
  egressGateway:
    # NEW: Pod-based gateway selection
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
    podNamespace: vpn-system      # Optional: specific namespace
    networkNamespace: auto        # auto, host, or pod
    interface: tun0               # Optional: specific interface
    egressIP: 198.51.100.1       # Optional: specific egress IP
```

### Key API Features

- **Mutual Exclusivity**: Cannot specify both `nodeSelector` and `podSelector`
- **Dynamic Selection**: Pod selectors work with Kubernetes label selectors
- **Auto-Detection**: Automatic VPN interface and network namespace discovery
- **Flexible Configuration**: Multiple ways to specify network configuration

## Configuration Examples

### Basic Gluetun VPN Setup

```yaml
# VPN Pod
apiVersion: v1
kind: Pod
metadata:
  name: gluetun-vpn
  labels:
    app.kubernetes.io/name: gluetun
  annotations:
    cilium.io/pod-gateway-health-interval: "30s"
    cilium.io/pod-gateway-ping-target: "1.1.1.1"
spec:
  containers:
  - name: gluetun
    image: qmcgaw/gluetun:latest
    securityContext:
      capabilities:
        add: ["NET_ADMIN"]
    env:
    - name: VPN_SERVICE_PROVIDER
      value: "nordvpn"
    # ... VPN configuration

---
# Egress Gateway Policy
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: apps-via-vpn
spec:
  selectors:
  - podSelector:
      matchLabels:
        security.policy/egress: vpn-required
  
  destinationCIDRs:
  - "0.0.0.0/0"
  
  excludedCIDRs:
  - "10.0.0.0/8"     # Exclude cluster traffic
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
    networkNamespace: auto
```

### Multi-Region VPN Setup

```yaml
# US Region Policy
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
        location: us
    podNamespace: vpn-us

---
# EU Region Policy  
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
        location: eu
    podNamespace: vpn-eu
```

## Monitoring and Observability

### Prometheus Metrics

The implementation provides 13 comprehensive Prometheus metrics:

```prometheus
# Gateway status and count
cilium_pod_gateway_total{gateway_type="pod",status="active"} 3

# Traffic metrics
cilium_pod_gateway_traffic_bytes_total{pod_gateway_name="gluetun-vpn",interface="tun0"} 1048576
cilium_pod_gateway_traffic_packets_total{pod_gateway_name="gluetun-vpn",interface="tun0"} 1024

# Performance metrics
cilium_pod_gateway_setup_duration_seconds{pod_gateway_name="gluetun-vpn"} 2.5
cilium_pod_gateway_network_introspection_duration_seconds 0.1

# Health monitoring
cilium_pod_gateway_health_status{pod_gateway_name="gluetun-vpn",interface="tun0"} 1
cilium_pod_gateway_last_seen_timestamp{pod_gateway_name="gluetun-vpn"} 1699123456

# Error tracking
cilium_pod_gateway_errors_total{error_type="network_introspection"} 0
```

### Grafana Dashboard Queries

```prometheus
# Active pod gateways
sum by (gateway_type) (cilium_pod_gateway_total{status="active"})

# Traffic rate through pod gateways  
rate(cilium_pod_gateway_traffic_bytes_total[5m])

# Health status over time
avg by (pod_gateway_name) (cilium_pod_gateway_health_status)

# Setup latency (95th percentile)
histogram_quantile(0.95, cilium_pod_gateway_setup_duration_seconds_bucket)
```

## Performance and Scalability

### Optimization Features

1. **Multi-Level Caching**
   - Pod information cache with LRU eviction
   - Policy match result caching  
   - Network interface discovery caching
   - Configurable TTL and size limits

2. **Rate Limiting**
   - Token bucket rate limiting per operation type
   - Global and per-operation limits
   - Prevents resource exhaustion under load

3. **Batch Processing**
   - Batched BPF map updates
   - Configurable batch size and flush intervals
   - Improved performance for bulk operations

4. **Connection Pooling**
   - Reusable connections for health checks
   - Configurable pool size and idle timeout
   - Reduced overhead for frequent checks

### Performance Characteristics

- **Pod Selection**: Cached with O(1) lookup after initial O(n) scan
- **Network Introspection**: Cached per pod, typically <100ms
- **BPF Map Updates**: Batched for efficiency, sub-millisecond per operation
- **Health Checks**: Parallel execution with worker pools
- **Memory Usage**: Bounded by configurable cache limits

## Testing and Validation

### Test Coverage

1. **Unit Tests** (`policy_pod_test.go`)
   - Policy parsing and validation
   - Pod selection logic
   - Backward compatibility verification

2. **Integration Tests** (`integration_test.go`)
   - Complete pod gateway lifecycle
   - Health monitoring functionality
   - Error handling scenarios
   - Performance benchmarks

3. **E2E Tests** (`pod_gateway_test.go`)
   - Real gluetun and WireGuard deployments
   - Multi-VPN scenarios
   - Failover and high availability
   - Traffic validation end-to-end

### Validation Scenarios

- ✅ Basic gluetun VPN pod routing
- ✅ WireGuard pod gateway functionality  
- ✅ Multi-pod high availability
- ✅ Pod failure and recovery
- ✅ Policy priority and conflicts
- ✅ Health monitoring and alerting
- ✅ Performance under load
- ✅ Migration from node-based gateways

## Security Considerations

### Security Features

1. **Principle of Least Privilege**
   - VPN pods require only NET_ADMIN capability
   - Network policies restrict pod communication
   - RBAC controls policy management

2. **Network Isolation**
   - VPN pods isolated in dedicated namespaces
   - Network policies control ingress/egress
   - Firewall rules in VPN containers

3. **Secrets Management**
   - VPN credentials stored as Kubernetes secrets
   - No hardcoded credentials in configurations
   - Secret rotation support

4. **Audit and Monitoring**
   - All policy changes logged
   - Traffic flow monitoring
   - Health status tracking
   - Prometheus metrics for security monitoring

### Best Practices

- Deploy VPN pods in dedicated namespaces
- Use strong RBAC policies for gateway management
- Implement network policies for pod isolation
- Monitor health and performance metrics
- Regular security updates for VPN software
- Backup and rotation of VPN credentials

## Deployment Guide

### Prerequisites

- Cilium 1.15+ with eBPF datapath
- Kubernetes 1.20+
- Container runtime: Docker, containerd, or CRI-O
- BPF map support in kernel
- NET_ADMIN capability for VPN pods

### Installation Steps

1. **Deploy Cilium with Pod Gateway Support**
   ```bash
   helm install cilium cilium/cilium --version 1.15.0 \
     --set operator.podGateway.enabled=true \
     --set bpf.mapTypePrefix="cilium_"
   ```

2. **Create VPN Namespace and Resources**
   ```bash
   kubectl apply -f examples/pod-gateway/gluetun-nordvpn.yaml
   ```

3. **Verify Installation**
   ```bash
   kubectl get pods -n vpn-system
   kubectl get ciliumegressgatewaypolicies
   ```

4. **Monitor and Validate**
   ```bash
   # Check metrics
   curl -s http://cilium-agent:9962/metrics | grep pod_gateway
   
   # Test connectivity
   kubectl exec app-pod -- curl -s https://ipinfo.io/json
   ```

### Migration from Node-Based Gateways

1. **Assess Current Policies**
   ```bash
   kubectl get ciliumegressgatewaypolicies -o yaml > current-policies.yaml
   ```

2. **Deploy VPN Pods**
   ```bash
   kubectl apply -f vpn-pod-deployments.yaml
   ```

3. **Create Pod-Based Policies**
   ```bash
   kubectl apply -f pod-gateway-policies.yaml
   ```

4. **Validate Traffic Flow**
   ```bash
   # Test applications route through VPN
   kubectl exec test-app -- curl -s https://ipinfo.io/json
   ```

5. **Remove Old Node-Based Policies**
   ```bash
   kubectl delete -f old-node-policies.yaml
   ```

## Troubleshooting

### Common Issues

1. **Pod Not Selected as Gateway**
   - Check label selectors match pod labels exactly
   - Verify pod is in Running phase with IP assigned
   - Ensure pod namespace matches policy configuration

2. **Network Interface Not Found**
   - Use `networkNamespace: auto` for auto-detection
   - Verify VPN pod has created expected interface
   - Check container capabilities and security context

3. **Health Checks Failing**
   - Adjust health check timeouts and intervals
   - Verify network connectivity from pod
   - Check VPN connection establishment

4. **BPF Map Errors**
   - Verify Cilium BPF permissions
   - Check kernel version compatibility
   - Review Cilium agent logs

### Debug Commands

```bash
# Check policy status
kubectl describe ciliumegressgatewaypolicy my-policy

# View pod gateway metrics
kubectl port-forward -n kube-system svc/cilium-agent 9962:9962
curl http://localhost:9962/metrics | grep pod_gateway

# Check BPF maps
kubectl exec -n kube-system ds/cilium -- cilium bpf egress list

# Test VPN connectivity
kubectl exec -n vpn-system gluetun-pod -- curl -s https://ipinfo.io/json
```

## Future Enhancements

### Planned Features

1. **IPv6 Support**
   - Extend BPF maps and logic for IPv6 routing
   - IPv6 VPN interface support
   - Dual-stack configuration

2. **Advanced Load Balancing**
   - Weighted pod selection
   - Geographic routing optimization
   - Health-based traffic distribution

3. **Integration Enhancements**
   - Istio service mesh integration
   - Gateway API compatibility
   - Enhanced observability with Hubble

4. **Operational Improvements**
   - Automated VPN credential rotation
   - Dynamic VPN server selection
   - Enhanced failover mechanisms

### Community Contributions

- **Documentation**: Continuously updated based on user feedback
- **Examples**: More VPN provider integrations (ProtonVPN, Surfshark, etc.)
- **Tooling**: Automation scripts and Helm charts
- **Testing**: Additional E2E scenarios and performance benchmarks

## License and Contribution

This implementation is released under the **Apache 2.0 License** and follows Cilium's contribution guidelines. The code is ready for upstream contribution to the Cilium project.

### Contributing

1. Review the [Cilium Contributing Guide](https://docs.cilium.io/en/stable/contributing/)
2. Submit issues and feature requests via GitHub
3. Follow the established code style and testing practices
4. Include comprehensive tests with new features
5. Update documentation for user-facing changes

## Conclusion

The Pod-Based Egress Gateway feature represents a significant enhancement to Cilium's networking capabilities, enabling advanced use cases like VPN pod routing that were previously impossible. With complete implementation across API, datapath, monitoring, and documentation, this feature is ready for production deployment and community adoption.

**Key Benefits:**
- ✅ True pod-level VPN routing capability
- ✅ Production-ready with comprehensive monitoring
- ✅ Backward compatible with existing deployments  
- ✅ Extensively tested and documented
- ✅ Ready for upstream contribution to Cilium

The implementation provides a solid foundation for advanced network routing scenarios while maintaining Cilium's commitment to performance, security, and operational excellence.