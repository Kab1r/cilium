# Pod-Based Egress Gateways

Pod-based egress gateways extend Cilium's egress gateway functionality to route traffic through specific pods instead of just nodes. This enables advanced use cases like routing traffic through VPN pods (e.g., gluetun) to achieve true pod-level VPN routing.

## Overview

Traditional node-based egress gateways route traffic through specific nodes in the cluster. Pod-based egress gateways go one step further by routing traffic through specific pods, enabling scenarios like:

- **VPN Pod Routing**: Route application traffic through VPN pods like gluetun or WireGuard
- **Proxy Pod Routing**: Route traffic through HTTP/SOCKS proxy pods
- **Security Pod Routing**: Route traffic through security inspection or filtering pods
- **Multi-VPN Setup**: Different applications using different VPN pods

## Key Features

- **Pod Selection**: Use label selectors to dynamically select gateway pods
- **Network Namespace Introspection**: Automatically discover VPN interfaces (tun0, wg0, etc.)
- **Container Runtime Agnostic**: Works with Docker, containerd, and CRI-O
- **Health Monitoring**: Built-in health checks for gateway pods
- **Performance Optimized**: Caching, rate limiting, and batch processing
- **Observability**: Comprehensive Prometheus metrics and logging

## Requirements

- Cilium 1.15+ with eBPF datapath
- Kubernetes 1.20+
- Gateway pods must have network interfaces accessible via network namespace introspection
- BPF map support for pod gateway data structures

## Configuration

### Basic Pod Gateway Policy

Create a `CiliumEgressGatewayPolicy` that selects pods instead of nodes:

```yaml
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: vpn-egress-policy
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
    podNamespace: vpn-system
    networkNamespace: auto  # auto, host, or pod
    interface: tun0         # optional: specific interface
```

### Advanced Configuration Options

#### Network Namespace Modes

- **`auto`** (default): Automatically detect the appropriate network namespace
- **`host`**: Use the host network namespace
- **`pod`**: Use the pod's network namespace

#### Interface Selection

- **Automatic**: If no interface is specified, Cilium will auto-detect VPN interfaces
- **Specific**: Specify an interface name like `tun0`, `wg0`, etc.
- **By IP**: Specify an egress IP and Cilium will find the matching interface

```yaml
egressGateway:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: gluetun
  # Option 1: Auto-detect VPN interface
  networkNamespace: auto
  
  # Option 2: Specific interface
  interface: tun0
  
  # Option 3: Specific egress IP
  egressIP: 198.51.100.1
```

### Health Check Configuration

Configure health checks using pod annotations:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: gluetun-vpn
  annotations:
    # Health check interval
    cilium.io/pod-gateway-health-interval: "30s"
    
    # Health check timeout
    cilium.io/pod-gateway-health-timeout: "5s"
    
    # Ping target for connectivity check
    cilium.io/pod-gateway-ping-target: "8.8.8.8"
    
    # HTTP endpoint for health check
    cilium.io/pod-gateway-http-endpoint: "/health"
spec:
  containers:
  - name: gluetun
    image: qmcgaw/gluetun:latest
    # ... container configuration
```

## Use Cases and Examples

### VPN Pod with Gluetun

Deploy gluetun VPN pod and configure traffic routing:

```yaml
# Deploy gluetun VPN pod
apiVersion: apps/v1
kind: Deployment
metadata:
  name: gluetun-vpn
  namespace: vpn-system
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: gluetun
  template:
    metadata:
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
            add:
            - NET_ADMIN
        env:
        - name: VPN_SERVICE_PROVIDER
          value: "nordvpn"
        - name: OPENVPN_USER
          valueFrom:
            secretKeyRef:
              name: vpn-credentials
              key: username
        - name: OPENVPN_PASSWORD
          valueFrom:
            secretKeyRef:
              name: vpn-credentials
              key: password
        - name: SERVER_COUNTRIES
          value: "Switzerland"

---
# Route application traffic through VPN
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: app-via-vpn
spec:
  selectors:
  - podSelector:
      matchLabels:
        app: secure-application
  
  destinationCIDRs:
  - "0.0.0.0/0"
  
  excludedCIDRs:
  - "10.0.0.0/8"      # Exclude cluster internal traffic
  - "172.16.0.0/12"   # Exclude private networks
  - "192.168.0.0/16"
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
    podNamespace: vpn-system
    networkNamespace: auto
```

### WireGuard Pod Gateway

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: wireguard-client
  namespace: vpn-system
spec:
  replicas: 1
  selector:
    matchLabels:
      app: wireguard-client
  template:
    metadata:
      labels:
        app: wireguard-client
    spec:
      containers:
      - name: wireguard
        image: linuxserver/wireguard:latest
        securityContext:
          capabilities:
            add:
            - NET_ADMIN
            - SYS_MODULE
        volumeMounts:
        - name: wireguard-config
          mountPath: /config
      volumes:
      - name: wireguard-config
        configMap:
          name: wireguard-config

---
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: wireguard-egress
spec:
  selectors:
  - podSelector:
      matchLabels:
        app: my-app
  
  destinationCIDRs:
  - "203.0.113.0/24"  # Route specific destinations through WireGuard
  
  egressGateway:
    podSelector:
      matchLabels:
        app: wireguard-client
    podNamespace: vpn-system
    interface: wg0
```

### Multi-VPN Setup

Route different applications through different VPN pods:

```yaml
# Policy for European traffic via Swiss VPN
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: europe-via-swiss-vpn
spec:
  selectors:
  - podSelector:
      matchLabels:
        region: europe
  
  destinationCIDRs:
  - "185.0.0.0/8"     # European IP ranges
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
        location: switzerland
    podNamespace: vpn-europe

---
# Policy for US traffic via US VPN
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: us-via-us-vpn
spec:
  selectors:
  - podSelector:
      matchLabels:
        region: americas
  
  destinationCIDRs:
  - "208.0.0.0/8"     # US IP ranges
  
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
        location: united-states
    podNamespace: vpn-americas
```

## Monitoring and Observability

### Prometheus Metrics

Pod-based egress gateways expose comprehensive metrics:

```prometheus
# Pod gateway status and count
cilium_pod_gateway_total{gateway_type="pod",status="active"} 3
cilium_pod_gateway_health_status{pod_gateway_name="gluetun-vpn",interface="tun0"} 1

# Traffic metrics
cilium_pod_gateway_traffic_bytes_total{pod_gateway_name="gluetun-vpn",interface="tun0"} 1048576
cilium_pod_gateway_traffic_packets_total{pod_gateway_name="gluetun-vpn",interface="tun0"} 1024

# Performance metrics
cilium_pod_gateway_setup_duration_seconds{pod_gateway_name="gluetun-vpn"} 2.5
cilium_pod_gateway_network_introspection_duration_seconds{network_namespace="auto"} 0.1

# Error tracking
cilium_pod_gateway_errors_total{error_type="network_introspection",pod_gateway_name="gluetun-vpn"} 0
```

### Health Status Monitoring

Query health status of pod gateways:

```bash
# Check overall pod gateway health
kubectl get pods -l app.kubernetes.io/name=gluetun -o wide

# View detailed health metrics via Prometheus
curl -s http://cilium-agent:9962/metrics | grep cilium_pod_gateway_health

# Check Cilium agent logs for pod gateway events
kubectl logs -n kube-system ds/cilium | grep "pod-gateway"
```

### Grafana Dashboard Queries

Example Grafana dashboard queries:

```prometheus
# Active pod gateways by type
sum by (gateway_type) (cilium_pod_gateway_total{status="active"})

# Pod gateway health over time
avg by (pod_gateway_name) (cilium_pod_gateway_health_status)

# Traffic through pod gateways
rate(cilium_pod_gateway_traffic_bytes_total[5m])

# Pod gateway setup latency
histogram_quantile(0.95, cilium_pod_gateway_setup_duration_seconds_bucket)
```

## Troubleshooting

### Common Issues

#### Pod Not Selected as Gateway

**Symptoms**: Policy created but no pods match
```bash
# Check pod labels and policy selector
kubectl describe ciliumegressgatewaypolicy my-policy
kubectl get pods -l app.kubernetes.io/name=gluetun --show-labels
```

**Solutions**:
- Verify label selector matches pod labels exactly
- Check pod namespace matches `podNamespace` in policy
- Ensure pod is in `Running` phase with assigned IP

#### Network Interface Not Found

**Symptoms**: Error "interface tun0 not found in pod namespace"
```bash
# Check available interfaces in pod
kubectl exec gluetun-vpn -- ip addr show
```

**Solutions**:
- Use `networkNamespace: auto` for auto-detection
- Verify VPN pod has created the expected interface
- Check container capabilities and security context

#### Health Checks Failing

**Symptoms**: Pod gateway marked as unhealthy
```bash
# Check health check configuration
kubectl describe pod gluetun-vpn | grep -A 10 Annotations
```

**Solutions**:
- Adjust health check intervals and timeouts
- Configure appropriate ping targets or HTTP endpoints
- Verify network connectivity from health check perspective

#### BPF Map Update Errors

**Symptoms**: Errors in Cilium agent logs about BPF map operations
```bash
kubectl logs -n kube-system ds/cilium | grep "bpf.*error"
```

**Solutions**:
- Verify Cilium has appropriate BPF permissions
- Check kernel version compatibility
- Restart Cilium agent if map corruption suspected

### Debug Commands

```bash
# List all egress gateway policies
kubectl get ciliumegressgatewaypolicies

# Check specific policy details
kubectl describe ciliumegressgatewaypolicy my-policy

# View Cilium agent status
kubectl exec -n kube-system ds/cilium -- cilium status --verbose

# Check BPF map contents
kubectl exec -n kube-system ds/cilium -- cilium bpf egress list

# Monitor pod gateway metrics
kubectl port-forward -n kube-system svc/cilium-agent 9962:9962
curl http://localhost:9962/metrics | grep pod_gateway
```

## Migration from Node-Based Gateways

### Gradual Migration Strategy

1. **Deploy Pod Gateways**: Set up VPN pods alongside existing node gateways
2. **Create Test Policies**: Create pod gateway policies for test applications
3. **Validate Traffic**: Confirm traffic routes through pod gateways correctly
4. **Migrate Applications**: Gradually update policies to use pod selectors
5. **Remove Node Gateways**: Clean up old node-based gateway configurations

### Example Migration

```yaml
# Before: Node-based gateway
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: old-node-gateway
spec:
  selectors:
  - podSelector:
      matchLabels:
        app: my-app
  destinationCIDRs:
  - "0.0.0.0/0"
  egressGateway:
    nodeSelector:
      matchLabels:
        node.kubernetes.io/instance-type: vpn-node

---
# After: Pod-based gateway
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: new-pod-gateway
spec:
  selectors:
  - podSelector:
      matchLabels:
        app: my-app
  destinationCIDRs:
  - "0.0.0.0/0"
  egressGateway:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: gluetun
    podNamespace: vpn-system
```

## Best Practices

### Security

- **Network Policies**: Implement network policies to secure VPN pods
- **Least Privilege**: Grant minimal required capabilities to VPN containers
- **Secrets Management**: Use Kubernetes secrets for VPN credentials
- **Resource Limits**: Set appropriate CPU/memory limits on VPN pods

### Reliability

- **Health Checks**: Configure appropriate health check intervals and thresholds
- **Pod Redundancy**: Deploy multiple VPN pods for high availability
- **Resource Monitoring**: Monitor VPN pod resource usage
- **Graceful Degradation**: Configure fallback behaviors for failed gateways

### Performance

- **Resource Allocation**: Size VPN pods appropriately for expected traffic
- **Affinity Rules**: Use pod affinity to co-locate applications with gateways
- **Connection Limits**: Configure appropriate connection limits in VPN clients
- **Monitoring**: Set up alerts for performance metrics

### Operational

- **Naming Conventions**: Use consistent naming for policies and pods
- **Documentation**: Document VPN configurations and access patterns
- **Backup Configs**: Backup VPN configurations and credentials
- **Regular Updates**: Keep VPN software and configurations updated

## Limitations

- **Kernel Requirements**: Requires modern kernel with eBPF support
- **Container Runtime**: Network namespace introspection requires supported runtime
- **VPN Pod Design**: VPN pods must expose network interfaces appropriately
- **Scalability**: Limited by BPF map sizes and Kubernetes API scalability

## Next Steps

- Explore [Advanced Egress Gateway Configurations](./advanced-egress.md)
- Review [Network Policy Integration](../policy/network-policies.md)
- Check [Monitoring and Observability Guide](../../operations/monitoring.md)