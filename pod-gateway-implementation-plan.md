# Complete Implementation Plan: Pod-Based Egress Gateway for VPN Routing

## Overview

This document provides a complete and detailed implementation plan for extending Cilium's `CiliumEgressGatewayPolicy` to support routing traffic through VPN pods (like gluetun) using their tunnel interfaces. This implements the "full pod routing" approach where traffic actually flows through the pod's network interfaces.

## Table of Contents

1. [API Changes](#api-changes)
2. [BPF Datapath Changes](#bpf-datapath-changes)
3. [Control Plane Implementation](#control-plane-implementation)
4. [Pod Discovery and Management](#pod-discovery-and-management)
5. [Network Namespace Handling](#network-namespace-handling)
6. [Testing Strategy](#testing-strategy)
7. [Migration and Compatibility](#migration-and-compatibility)
8. [Implementation Phases](#implementation-phases)

---

## API Changes

### 1. Go Types (`pkg/k8s/apis/cilium.io/v2/cegp_types.go`)

```go
// EgressGateway identifies the node or pod that should act as egress gateway for a
// given egress Gateway policy. In addition to that it also specifies the
// configuration of said node/pod (which egress IP or network interface should be
// used to SNAT traffic).
type EgressGateway struct {
	// This is a label selector which selects the node that should act as
	// egress gateway for the given policy.
	// In case multiple nodes are selected, only the first one in the
	// lexical ordering over the node names will be used.
	// This field follows standard label selector semantics.
	// Exactly one of NodeSelector or PodSelector must be specified.
	//
	// +kubebuilder:validation:Optional
	NodeSelector *slimv1.LabelSelector `json:"nodeSelector,omitempty"`

	// This is a label selector which selects pods that should act as
	// egress gateway for the given policy. The selected pods will be used
	// to route and SNAT egress traffic through their network interfaces.
	// In case multiple pods are selected, only the first one in the
	// lexical ordering over the pod names will be used.
	// This field follows standard label selector semantics.
	// Exactly one of NodeSelector or PodSelector must be specified.
	//
	// +kubebuilder:validation:Optional
	PodSelector *slimv1.LabelSelector `json:"podSelector,omitempty"`

	// Namespace constraint for pod selection. Only pods in this namespace
	// will be considered when PodSelector is used. If not specified,
	// pods from all namespaces matching PodSelector will be considered.
	// This field is only valid when PodSelector is specified.
	//
	// +kubebuilder:validation:Optional
	PodNamespace string `json:"podNamespace,omitempty"`

	// Interface is the network interface to which the egress IP address
	// that the traffic is SNATed with is assigned.
	//
	// For NodeSelector: refers to node interface (existing behavior)
	// For PodSelector: refers to interface within the selected pod
	//
	// Example (NodeSelector):
	// When set to "eth1", matching egress traffic will be redirected to the
	// node matching the NodeSelector field and SNATed with the first IPv4
	// address assigned to the eth1 interface.
	//
	// Example (PodSelector):
	// When set to "tun0", matching egress traffic will be redirected to the
	// pod matching the PodSelector field and SNATed using the tun0 interface
	// within that pod's network namespace.
	//
	// When none of the Interface or EgressIP fields is specified, the
	// policy will use the first IPv4 assigned to the interface with the
	// default route (node-level for NodeSelector, pod-level for PodSelector).
	Interface string `json:"interface,omitempty"`

	// EgressIP is the source IP address that the egress traffic is SNATed
	// with.
	//
	// For NodeSelector: uses node-accessible IP (existing behavior)
	// For PodSelector: uses IP accessible via pod's network namespace
	//
	// Example (NodeSelector):
	// When set to "192.168.1.100", matching egress traffic will be
	// redirected to the node matching the NodeSelector field and SNATed
	// with IP address 192.168.1.100.
	//
	// Example (PodSelector):
	// When set to "10.8.0.5", matching egress traffic will be redirected
	// to the pod matching the PodSelector field and SNATed with IP address
	// 10.8.0.5 (typically the VPN exit IP).
	//
	// When none of the Interface or EgressIP fields is specified, the
	// policy will use the first IPv4 assigned to the interface with the
	// default route (node-level for NodeSelector, pod-level for PodSelector).
	//
	// +kubebuilder:validation:Format=ipv4
	EgressIP string `json:"egressIP,omitempty"`

	// NetworkNamespace specifies which network namespace context to use
	// for interface and IP resolution when PodSelector is used.
	// This field is ignored when NodeSelector is used.
	//
	// - "auto": Automatically detect the appropriate namespace (default)
	// - "host": Use the host network namespace (simpler routing)
	// - "pod": Use the pod's network namespace (true pod-level routing)
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:default="auto"
	// +kubebuilder:validation:Enum=auto;host;pod
	NetworkNamespace string `json:"networkNamespace,omitempty"`
}
```

### 2. CRD Schema Updates (`pkg/k8s/apis/cilium.io/client/crds/v2/ciliumegressgatewaypolicies.yaml`)

Add validation and schema updates:

```yaml
# Remove the existing required: [nodeSelector] constraint
# Add custom validation using OpenAPIv3 schema oneOf

# Add podSelector field after nodeSelector:
podSelector:
  description: |-
    This is a label selector which selects pods that should act as
    egress gateway for the given policy. The selected pods will be used
    to route and SNAT egress traffic through their network interfaces.
    In case multiple pods are selected, only the first one in the
    lexical ordering over the pod names will be used.
    This field follows standard label selector semantics.
    Exactly one of NodeSelector or PodSelector must be specified.
  properties:
    matchExpressions:
      # ... same structure as nodeSelector
    matchLabels:
      # ... same structure as nodeSelector  
  type: object
  x-kubernetes-map-type: atomic

# Add new fields:
podNamespace:
  description: |-
    Namespace constraint for pod selection. Only pods in this namespace
    will be considered when PodSelector is used. If not specified,
    pods from all namespaces matching PodSelector will be considered.
    This field is only valid when PodSelector is specified.
  type: string

networkNamespace:
  description: |-
    NetworkNamespace specifies which network namespace context to use
    for interface and IP resolution when PodSelector is used.
    This field is ignored when NodeSelector is used.
  type: string
  enum: ["auto", "host", "pod"]
  default: "auto"

# Add validation constraint using oneOf:
oneOf:
- required: ["nodeSelector"]
  properties:
    podSelector:
      not: {}
    podNamespace:
      not: {}
    networkNamespace:
      not: {}
- required: ["podSelector"]
  properties:
    nodeSelector:
      not: {}
```

---

## BPF Datapath Changes

### 1. New BPF Map Structures (`bpf/lib/maps.h`)

```c
/* Pod-based egress gateway policy maps */
struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__type(key, struct egress_gw_policy_key);
	__type(value, struct egress_pod_gw_policy_entry);
	__uint(pinning, LIBBPF_PIN_BY_NAME);
	__uint(max_entries, EGRESS_POLICY_MAP_MAX_ENTRIES);
	__uint(map_flags, BPF_F_NO_PREALLOC);
} EGRESS_POD_GW_POLICY_MAP __section_maps_btf;

/* Pod gateway endpoint resolution map */
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__type(key, __u32); /* endpoint_id */
	__type(value, struct pod_gw_endpoint_info);
	__uint(pinning, LIBBPF_PIN_BY_NAME);
	__uint(max_entries, ENDPOINTS_MAP_SIZE);
} POD_GW_ENDPOINT_MAP __section_maps_btf;

/* Pod gateway interface resolution map */
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__type(key, struct pod_gw_iface_key);
	__type(value, struct pod_gw_iface_info);
	__uint(pinning, LIBBPF_PIN_BY_NAME);
	__uint(max_entries, POD_GW_INTERFACES_MAX);
} POD_GW_INTERFACE_MAP __section_maps_btf;
```

### 2. New BPF Data Structures (`bpf/lib/egress_gateway.h`)

```c
/* Pod gateway policy entry */
struct egress_pod_gw_policy_entry {
	__u32 egress_ip;           /* IP to SNAT to */
	__u32 gateway_pod_ip;      /* Gateway pod IP */
	__u32 gateway_node_ip;     /* Node hosting the gateway pod */
	__u32 gateway_endpoint_id; /* Cilium endpoint ID of gateway pod */
	__u16 pad1;
	__u8  network_namespace;   /* Network namespace mode */
	__u8  pad2;
} __packed;

/* Pod gateway endpoint information */
struct pod_gw_endpoint_info {
	__u32 pod_ip;              /* Pod IP address */
	__u32 node_ip;             /* Host node IP */
	__u32 ifindex;             /* Pod's veth interface index */
	__u32 netns_ino;           /* Network namespace inode */
	__u16 lxc_id;              /* Cilium LXC ID */
	__u8  flags;               /* Pod gateway flags */
	__u8  pad;
	mac_t pod_mac;             /* Pod MAC address */
	mac_t node_mac;            /* Node MAC address */
} __packed;

/* Pod gateway interface key */
struct pod_gw_iface_key {
	__u32 endpoint_id;         /* Cilium endpoint ID */
	char  interface[IFNAMSIZ]; /* Interface name within pod */
} __packed;

/* Pod gateway interface information */
struct pod_gw_iface_info {
	__u32 ip;                  /* Interface IP address */
	__u32 ifindex;             /* Interface index */
	__u16 mtu;                 /* Interface MTU */
	__u8  netns_mode;          /* Network namespace mode */
	__u8  pad;
} __packed;

/* Network namespace modes */
#define NETNS_MODE_AUTO  0
#define NETNS_MODE_HOST  1  
#define NETNS_MODE_POD   2

/* Pod gateway flags */
#define POD_GW_FLAG_ACTIVE    (1 << 0)
#define POD_GW_FLAG_VPN       (1 << 1)
#define POD_GW_FLAG_HOST_NET  (1 << 2)
```

### 3. Core BPF Functions (`bpf/lib/egress_gateway.h`)

```c
/**
 * Lookup pod-based egress gateway policy
 */
static __always_inline struct egress_pod_gw_policy_entry *
lookup_pod_egress_gw_policy(__u32 saddr, __u32 daddr)
{
	struct egress_gw_policy_key key = {
		.lpm_key = { EGRESS_PREFIX_LEN(daddr), {} },
		.saddr = saddr,
		.daddr = daddr & EGRESS_MASK(daddr),
	};

	return map_lookup_elem(&EGRESS_POD_GW_POLICY_MAP, &key);
}

/**
 * Lookup pod gateway endpoint information
 */
static __always_inline struct pod_gw_endpoint_info *
lookup_pod_gw_endpoint(__u32 endpoint_id)
{
	return map_lookup_elem(&POD_GW_ENDPOINT_MAP, &endpoint_id);
}

/**
 * Lookup pod gateway interface information
 */
static __always_inline struct pod_gw_iface_info *
lookup_pod_gw_interface(__u32 endpoint_id, const char *interface)
{
	struct pod_gw_iface_key key = {
		.endpoint_id = endpoint_id,
	};
	
	__builtin_memcpy(key.interface, interface, IFNAMSIZ);
	return map_lookup_elem(&POD_GW_INTERFACE_MAP, &key);
}

/**
 * Check if packet needs pod-based egress gateway processing
 */
static __always_inline bool
egress_gw_needs_pod_redirect(__u32 saddr, __u32 daddr, 
                             struct egress_pod_gw_policy_entry **policy)
{
	*policy = lookup_pod_egress_gw_policy(saddr, daddr);
	return *policy != NULL;
}

/**
 * Redirect traffic to pod-based egress gateway
 */
static __always_inline int
egress_gw_redirect_to_pod(struct __ctx_buff *ctx,
                          struct egress_pod_gw_policy_entry *policy,
                          struct trace_ctx *trace)
{
	struct pod_gw_endpoint_info *ep_info;
	struct remote_endpoint_info *remote_ep = NULL;
	int ret;

	/* Look up pod gateway endpoint info */
	ep_info = lookup_pod_gw_endpoint(policy->gateway_endpoint_id);
	if (!ep_info) {
		trace->reason = TRACE_REASON_POLICY_DENIED;
		return CTX_ACT_DROP;
	}

	/* Handle local vs remote pod gateway */
	if (ep_info->node_ip == get_identity()) {
		/* Local pod gateway - direct redirect */
		ret = egress_gw_local_pod_redirect(ctx, policy, ep_info, trace);
	} else {
		/* Remote pod gateway - tunnel to remote node first */
		remote_ep = lookup_ip4_remote_endpoint(ep_info->node_ip);
		if (!remote_ep) {
			trace->reason = TRACE_REASON_EGRESS_GATEWAY_NO_TUNNEL;
			return CTX_ACT_DROP;
		}
		ret = egress_gw_remote_pod_redirect(ctx, policy, ep_info, remote_ep, trace);
	}

	return ret;
}

/**
 * Handle local pod gateway redirect
 */
static __always_inline int
egress_gw_local_pod_redirect(struct __ctx_buff *ctx,
                             struct egress_pod_gw_policy_entry *policy,
                             struct pod_gw_endpoint_info *ep_info,
                             struct trace_ctx *trace)
{
	void *data, *data_end;
	struct iphdr *ip4;
	int ret;

	if (!validate_ethertype(ctx, &ip4)) {
		trace->reason = TRACE_REASON_INVALID_PACKET;
		return CTX_ACT_DROP;
	}

	data = (void *)(long)ctx->data;
	data_end = (void *)(long)ctx->data_end;

	/* Update trace information */
	trace->reason = TRACE_REASON_EGRESS_GATEWAY_POD_REDIRECT;
	trace->monitor_reason = CILIUM_REASON_EGRESS_GATEWAY;

	/* Handle network namespace mode */
	switch (policy->network_namespace) {
	case NETNS_MODE_POD:
		ret = egress_gw_pod_netns_redirect(ctx, policy, ep_info);
		break;
	case NETNS_MODE_HOST:
		ret = egress_gw_host_netns_redirect(ctx, policy, ep_info);
		break;
	case NETNS_MODE_AUTO:
	default:
		ret = egress_gw_auto_netns_redirect(ctx, policy, ep_info);
		break;
	}

	return ret;
}

/**
 * Handle remote pod gateway redirect  
 */
static __always_inline int
egress_gw_remote_pod_redirect(struct __ctx_buff *ctx,
                              struct egress_pod_gw_policy_entry *policy,
                              struct pod_gw_endpoint_info *ep_info,
                              struct remote_endpoint_info *remote_ep,
                              struct trace_ctx *trace)
{
	struct tunnel_info *tunnel;
	struct endpoint_info fake_ep_info;
	int ret;

	/* Create fake endpoint info for tunneling */
	__builtin_memset(&fake_ep_info, 0, sizeof(fake_ep_info));
	fake_ep_info.tunnel_endpoint = remote_ep->tunnel_endpoint;
	fake_ep_info.key = policy->gateway_endpoint_id;

	/* Set up tunnel metadata */
	tunnel = &fake_ep_info.tunnel_endpoint;
	tunnel->ip4 = ep_info->node_ip;
	tunnel->key = POD_GATEWAY_TUNNEL_KEY;

	trace->reason = TRACE_REASON_EGRESS_GATEWAY_POD_TUNNEL;
	trace->monitor_reason = CILIUM_REASON_EGRESS_GATEWAY;

	/* Encapsulate and redirect to remote node */
	ret = __encap_and_redirect_with_nodeid(ctx, tunnel->ip4, 
	                                       policy->gateway_endpoint_id,
	                                       remote_ep->sec_label,
	                                       trace);
	
	return ret;
}

/**
 * Handle pod network namespace redirect
 */
static __always_inline int
egress_gw_pod_netns_redirect(struct __ctx_buff *ctx,
                             struct egress_pod_gw_policy_entry *policy,
                             struct pod_gw_endpoint_info *ep_info)
{
	struct bpf_tunnel_key tunnel_key = {};
	int ret;

	/* Set up pod network namespace tunnel */
	tunnel_key.remote_ipv4 = ep_info->pod_ip;
	tunnel_key.tunnel_id = ep_info->lxc_id;
	tunnel_key.tunnel_tos = 0;
	tunnel_key.tunnel_ttl = 64;

	ret = ctx_set_tunnel_key(ctx, &tunnel_key, sizeof(tunnel_key), 0);
	if (ret < 0)
		return CTX_ACT_DROP;

	/* Redirect to pod's veth interface */
	return ctx_redirect(ctx, ep_info->ifindex, 0);
}

/**
 * SNAT hook for pod-based egress gateways
 */
static __always_inline bool
egress_pod_gw_snat_needed(__u32 saddr, __u32 daddr, __u32 *egress_ip)
{
	struct egress_pod_gw_policy_entry *policy;

	policy = lookup_pod_egress_gw_policy(saddr, daddr);
	if (!policy)
		return false;

	*egress_ip = policy->egress_ip;
	return true;
}
```

### 4. Integration with Existing BPF Programs

#### `bpf_lxc.c` Changes:

```c
/* Add to cil_from_container() function */
static __always_inline int
handle_egress_gateway_pod_redirect(struct __ctx_buff *ctx, struct trace_ctx *trace)
{
	void *data, *data_end;
	struct iphdr *ip4;
	struct egress_pod_gw_policy_entry *pod_policy;
	__u32 saddr, daddr;

	if (!validate_ethertype(ctx, &ip4))
		return CTX_ACT_OK;

	data = (void *)(long)ctx->data;
	data_end = (void *)(long)ctx->data_end;

	if (data + sizeof(*ip4) > data_end)
		return CTX_ACT_OK;

	saddr = ip4->saddr;
	daddr = ip4->daddr;

	/* Check for pod-based egress gateway policy */
	if (egress_gw_needs_pod_redirect(saddr, daddr, &pod_policy)) {
		return egress_gw_redirect_to_pod(ctx, pod_policy, trace);
	}

	return CTX_ACT_OK;
}

/* Modify existing cil_from_container() to call pod redirect handler */
__section("from-container")
int cil_from_container(struct __ctx_buff *ctx)
{
	struct trace_ctx trace = {
		.reason = TRACE_REASON_UNKNOWN,
		.monitor_reason = 0,
	};
	int ret;

	/* ... existing code ... */

	/* Check pod-based egress gateway first */
	ret = handle_egress_gateway_pod_redirect(ctx, &trace);
	if (ret != CTX_ACT_OK)
		goto out;

	/* ... rest of existing logic ... */

out:
	if (trace.monitor_reason)
		send_trace_notify(ctx, trace.obs_point, src_sec_identity,
		                 dst_sec_identity, dst_endpoint_id,
		                 trace.ifindex, trace.reason, trace.monitor_reason);
	return ret;
}
```

#### `bpf_host.c` Changes:

```c
/* Add pod gateway SNAT handling to existing egress functions */
static __always_inline int
handle_pod_egress_gateway_snat(struct __ctx_buff *ctx, struct iphdr *ip4)
{
	__u32 egress_ip;
	
	if (egress_pod_gw_snat_needed(ip4->saddr, ip4->daddr, &egress_ip)) {
		/* Apply SNAT with pod gateway egress IP */
		return snat_v4_rewrite_egress(ctx, ip4, egress_ip);
	}
	
	return CTX_ACT_OK;
}

/* Modify existing host egress functions to handle pod gateways */
__section("to-host")  
int cil_to_host(struct __ctx_buff *ctx)
{
	/* ... existing code ... */
	
	/* Handle pod gateway SNAT if needed */
	ret = handle_pod_egress_gateway_snat(ctx, ip4);
	if (ret != CTX_ACT_OK)
		return ret;
		
	/* ... rest of existing logic ... */
}
```

---

## Control Plane Implementation

### 1. Enhanced Policy Parser (`pkg/egressgateway/policy.go`)

```go
package egressgateway

import (
	"context"
	"fmt"
	"net"
	"sort"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	"github.com/cilium/cilium/pkg/k8s/client"
)

// PolicyGatewayConfig represents either node-based or pod-based gateway configuration
type PolicyGatewayConfig struct {
	// Common fields
	egressIP  net.IP
	iface     string
	
	// Node-based gateway (existing)
	nodeSelector *metav1.LabelSelector
	
	// Pod-based gateway (new)
	podSelector      *metav1.LabelSelector
	podNamespace     string
	networkNamespace string
	
	// Resolved configuration
	gatewayType    GatewayType
	nodeIP         net.IP
	podIP          net.IP
	endpointID     uint32
	podName        string
}

type GatewayType int

const (
	GatewayTypeNode GatewayType = iota
	GatewayTypePod
)

// parseEgressGateway parses the EgressGateway configuration from the policy
func parseEgressGateway(gw *ciliumv2.EgressGateway) (*PolicyGatewayConfig, error) {
	if gw == nil {
		return nil, fmt.Errorf("egress gateway configuration is required")
	}

	config := &PolicyGatewayConfig{
		iface:            gw.Interface,
		networkNamespace: gw.NetworkNamespace,
	}

	// Parse egress IP if specified
	if gw.EgressIP != "" {
		ip := net.ParseIP(gw.EgressIP)
		if ip == nil {
			return nil, fmt.Errorf("invalid egress IP: %s", gw.EgressIP)
		}
		config.egressIP = ip
	}

	// Validate selector mutual exclusivity
	hasNodeSelector := gw.NodeSelector != nil
	hasPodSelector := gw.PodSelector != nil

	if hasNodeSelector && hasPodSelector {
		return nil, fmt.Errorf("cannot specify both nodeSelector and podSelector")
	}

	if !hasNodeSelector && !hasPodSelector {
		return nil, fmt.Errorf("must specify either nodeSelector or podSelector")
	}

	// Configure based on selector type
	if hasNodeSelector {
		config.gatewayType = GatewayTypeNode
		config.nodeSelector = gw.NodeSelector
		
		// Validate pod-specific fields are not used
		if gw.PodNamespace != "" {
			return nil, fmt.Errorf("podNamespace can only be used with podSelector")
		}
		if gw.NetworkNamespace != "" && gw.NetworkNamespace != "auto" {
			return nil, fmt.Errorf("networkNamespace can only be used with podSelector")
		}
	} else {
		config.gatewayType = GatewayTypePod
		config.podSelector = gw.PodSelector
		config.podNamespace = gw.PodNamespace
		
		// Set default network namespace mode
		if config.networkNamespace == "" {
			config.networkNamespace = "auto"
		}
	}

	return config, nil
}

// resolveGatewayConfiguration resolves the gateway configuration to actual nodes/pods
func (m *Manager) resolveGatewayConfiguration(config *PolicyGatewayConfig) error {
	switch config.gatewayType {
	case GatewayTypeNode:
		return m.resolveNodeGateway(config)
	case GatewayTypePod:
		return m.resolvePodGateway(config)
	default:
		return fmt.Errorf("unknown gateway type: %d", config.gatewayType)
	}
}

// resolveNodeGateway resolves node-based gateway configuration (existing logic)
func (m *Manager) resolveNodeGateway(config *PolicyGatewayConfig) error {
	// Use existing node selection logic
	nodes, err := m.selectMatchingNodes(config.nodeSelector)
	if err != nil {
		return fmt.Errorf("failed to select nodes: %w", err)
	}

	if len(nodes) == 0 {
		return fmt.Errorf("no nodes match the nodeSelector")
	}

	// Sort nodes by name for consistent selection
	sort.Strings(nodes)
	selectedNode := nodes[0]

	// Resolve node IP
	node, err := m.k8sClient.CoreV1().Nodes().Get(context.TODO(), selectedNode, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get node %s: %w", selectedNode, err)
	}

	nodeIP := getNodeInternalIP(node)
	if nodeIP == nil {
		return fmt.Errorf("no internal IP found for node %s", selectedNode)
	}

	config.nodeIP = nodeIP
	return nil
}

// resolvePodGateway resolves pod-based gateway configuration (new)  
func (m *Manager) resolvePodGateway(config *PolicyGatewayConfig) error {
	pods, err := m.selectMatchingPods(config.podSelector, config.podNamespace)
	if err != nil {
		return fmt.Errorf("failed to select pods: %w", err)
	}

	if len(pods) == 0 {
		return fmt.Errorf("no pods match the podSelector")
	}

	// Sort pods by name for consistent selection
	sort.Slice(pods, func(i, j int) bool {
		return pods[i].Name < pods[j].Name
	})

	selectedPod := pods[0]
	config.podName = selectedPod.Name

	// Resolve pod IP
	if selectedPod.Status.PodIP == "" {
		return fmt.Errorf("pod %s/%s has no IP address", selectedPod.Namespace, selectedPod.Name)
	}

	podIP := net.ParseIP(selectedPod.Status.PodIP)
	if podIP == nil {
		return fmt.Errorf("invalid pod IP %s for pod %s/%s", 
			selectedPod.Status.PodIP, selectedPod.Namespace, selectedPod.Name)
	}
	config.podIP = podIP

	// Resolve host node IP
	nodeIP, err := m.getNodeIPForPod(&selectedPod)
	if err != nil {
		return fmt.Errorf("failed to get node IP for pod %s/%s: %w", 
			selectedPod.Namespace, selectedPod.Name, err)
	}
	config.nodeIP = nodeIP

	// Resolve Cilium endpoint ID
	endpointID, err := m.getCiliumEndpointID(&selectedPod)
	if err != nil {
		return fmt.Errorf("failed to get endpoint ID for pod %s/%s: %w",
			selectedPod.Namespace, selectedPod.Name, err)
	}
	config.endpointID = endpointID

	// Resolve egress IP and interface within pod if needed
	if err := m.resolvePodNetworking(config, &selectedPod); err != nil {
		return fmt.Errorf("failed to resolve pod networking: %w", err)
	}

	return nil
}

// selectMatchingPods selects pods matching the given selector and namespace
func (m *Manager) selectMatchingPods(podSelector *metav1.LabelSelector, namespace string) ([]*v1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(podSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid pod selector: %w", err)
	}

	listOptions := metav1.ListOptions{
		LabelSelector: selector.String(),
	}

	var pods []*v1.Pod

	if namespace != "" {
		// Search in specific namespace
		podList, err := m.k8sClient.CoreV1().Pods(namespace).List(context.TODO(), listOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to list pods in namespace %s: %w", namespace, err)
		}

		for i := range podList.Items {
			pod := &podList.Items[i]
			if pod.Status.Phase == v1.PodRunning {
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
			if pod.Status.Phase == v1.PodRunning {
				pods = append(pods, pod)
			}
		}
	}

	return pods, nil
}

// getNodeIPForPod gets the internal IP of the node hosting the pod
func (m *Manager) getNodeIPForPod(pod *v1.Pod) (net.IP, error) {
	if pod.Spec.NodeName == "" {
		return nil, fmt.Errorf("pod has no assigned node")
	}

	node, err := m.k8sClient.CoreV1().Nodes().Get(context.TODO(), pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get node %s: %w", pod.Spec.NodeName, err)
	}

	return getNodeInternalIP(node), nil
}

// getCiliumEndpointID gets the Cilium endpoint ID for a pod
func (m *Manager) getCiliumEndpointID(pod *v1.Pod) (uint32, error) {
	// Look up Cilium endpoint by pod IP
	endpoint, err := m.endpointManager.GetEndpointByPodIP(pod.Status.PodIP)
	if err != nil {
		return 0, fmt.Errorf("failed to find Cilium endpoint for pod IP %s: %w", pod.Status.PodIP, err)
	}

	return endpoint.GetID(), nil
}

// resolvePodNetworking resolves networking configuration within the pod
func (m *Manager) resolvePodNetworking(config *PolicyGatewayConfig, pod *v1.Pod) error {
	// If specific egress IP is provided, validate it's accessible from pod
	if config.egressIP != nil {
		if err := m.validatePodEgressIP(pod, config.egressIP, config.iface); err != nil {
			return fmt.Errorf("egress IP validation failed: %w", err)
		}
		return nil
	}

	// Auto-resolve egress IP and interface
	switch config.networkNamespace {
	case "auto":
		return m.autoResolvePodNetworking(config, pod)
	case "host":
		return m.resolveHostNetworking(config, pod)
	case "pod":
		return m.resolvePodNetworking(config, pod)
	default:
		return fmt.Errorf("unknown network namespace mode: %s", config.networkNamespace)
	}
}

// autoResolvePodNetworking automatically determines the best networking configuration
func (m *Manager) autoResolvePodNetworking(config *PolicyGatewayConfig, pod *v1.Pod) error {
	// Check if pod has host networking
	if pod.Spec.HostNetwork {
		config.networkNamespace = "host"
		return m.resolveHostNetworking(config, pod)
	}

	// For VPN pods, prefer pod networking
	if m.isPotentialVPNPod(pod) {
		config.networkNamespace = "pod"
		return m.resolvePodNetworkingInternal(config, pod)
	}

	// Default to host networking for simplicity
	config.networkNamespace = "host"
	return m.resolveHostNetworking(config, pod)
}

// isPotentialVPNPod heuristically determines if a pod might be a VPN pod
func (m *Manager) isPotentialVPNPod(pod *v1.Pod) bool {
	// Check for common VPN pod indicators
	vpnIndicators := []string{
		"vpn", "gluetun", "openvpn", "wireguard", "tunnel", "proxy",
	}

	podName := strings.ToLower(pod.Name)
	
	for label, value := range pod.Labels {
		labelStr := strings.ToLower(fmt.Sprintf("%s=%s", label, value))
		for _, indicator := range vpnIndicators {
			if strings.Contains(labelStr, indicator) || strings.Contains(podName, indicator) {
				return true
			}
		}
	}

	return false
}
```

### 2. Enhanced Manager (`pkg/egressgateway/manager.go`)

```go
// Manager manages egress gateway policies and pod gateway functionality
type Manager struct {
	// Existing fields
	logger           logrus.FieldLogger
	policyMap        *policymap.PolicyMap
	epLookup         LookupFunc

	// Enhanced for pod support
	k8sClient        client.Clientset
	endpointManager  EndpointManager
	podGatewayCache  *PodGatewayCache
	
	// BPF map access
	podPolicyMap     *podPolicyMap
	podEndpointMap   *podEndpointMap 
	podInterfaceMap  *podInterfaceMap
}

// PodGatewayCache caches pod gateway information for performance
type PodGatewayCache struct {
	mu       sync.RWMutex
	policies map[string]*PolicyGatewayConfig  // keyed by policy name
	pods     map[string]*PodGatewayInfo       // keyed by pod UID
}

type PodGatewayInfo struct {
	Pod            *v1.Pod
	Config         *PolicyGatewayConfig
	EndpointID     uint32
	NodeIP         net.IP
	InterfaceInfo  map[string]*InterfaceInfo  // keyed by interface name
	LastUpdated    time.Time
}

type InterfaceInfo struct {
	IP         net.IP
	Index      int
	MTU        int
	NetNSMode  string
}

// NewManager creates a new egress gateway manager with pod support
func NewManager(logger logrus.FieldLogger, k8sClient client.Clientset, 
                endpointManager EndpointManager) *Manager {
	return &Manager{
		logger:          logger,
		k8sClient:       k8sClient,
		endpointManager: endpointManager,
		podGatewayCache: &PodGatewayCache{
			policies: make(map[string]*PolicyGatewayConfig),
			pods:     make(map[string]*PodGatewayInfo),
		},
		// Initialize BPF maps
		podPolicyMap:    newPodPolicyMap(),
		podEndpointMap:  newPodEndpointMap(),
		podInterfaceMap: newPodInterfaceMap(),
	}
}

// regenerateGatewayConfig handles both node and pod gateway configuration
func (m *Manager) regenerateGatewayConfig(config *PolicyGatewayConfig) error {
	switch config.gatewayType {
	case GatewayTypeNode:
		return m.regenerateNodeGatewayConfig(config)
	case GatewayTypePod:
		return m.regeneratePodGatewayConfig(config)
	default:
		return fmt.Errorf("unknown gateway type: %d", config.gatewayType)
	}
}

// regeneratePodGatewayConfig handles pod gateway configuration
func (m *Manager) regeneratePodGatewayConfig(config *PolicyGatewayConfig) error {
	// Resolve pod gateway configuration
	if err := m.resolvePodGateway(config); err != nil {
		return fmt.Errorf("failed to resolve pod gateway: %w", err)
	}

	// Update pod gateway cache
	m.updatePodGatewayCache(config)

	// Update BPF maps
	if err := m.updatePodGatewayMaps(config); err != nil {
		return fmt.Errorf("failed to update BPF maps: %w", err)
	}

	// Update monitoring and metrics
	m.updatePodGatewayMetrics(config)

	return nil
}

// updatePodGatewayMaps updates the BPF maps with pod gateway information
func (m *Manager) updatePodGatewayMaps(config *PolicyGatewayConfig) error {
	// Update pod policy map
	policyEntry := &PodGatewayPolicyEntry{
		EgressIP:          config.egressIP.To4(),
		GatewayPodIP:      config.podIP.To4(),
		GatewayNodeIP:     config.nodeIP.To4(),
		GatewayEndpointID: config.endpointID,
		NetworkNamespace:  convertNetworkNamespaceMode(config.networkNamespace),
	}

	if err := m.podPolicyMap.Update(config, policyEntry); err != nil {
		return fmt.Errorf("failed to update pod policy map: %w", err)
	}

	// Update pod endpoint map
	endpointInfo := &PodGatewayEndpointInfo{
		PodIP:    config.podIP.To4(),
		NodeIP:   config.nodeIP.To4(),
		// ... fill in other fields
	}

	if err := m.podEndpointMap.Update(config.endpointID, endpointInfo); err != nil {
		return fmt.Errorf("failed to update pod endpoint map: %w", err)
	}

	// Update pod interface map if specific interface is configured
	if config.iface != "" {
		interfaceInfo := &PodGatewayInterfaceInfo{
			IP:        config.egressIP.To4(),
			NetNSMode: convertNetworkNamespaceMode(config.networkNamespace),
			// ... fill in other fields
		}

		if err := m.podInterfaceMap.Update(config.endpointID, config.iface, interfaceInfo); err != nil {
			return fmt.Errorf("failed to update pod interface map: %w", err)
		}
	}

	return nil
}

// Pod lifecycle management
func (m *Manager) onPodCreate(pod *v1.Pod) {
	m.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
	}).Debug("Pod created, checking for gateway policies")

	// Check if this pod matches any gateway policies
	m.checkPodForGatewayPolicies(pod)
}

func (m *Manager) onPodUpdate(oldPod, newPod *v1.Pod) {
	// Handle pod IP changes, status changes, etc.
	if oldPod.Status.PodIP != newPod.Status.PodIP {
		m.logger.WithFields(logrus.Fields{
			"pod":    newPod.Name,
			"oldIP":  oldPod.Status.PodIP,
			"newIP":  newPod.Status.PodIP,
		}).Info("Pod IP changed, updating gateway configuration")

		m.handlePodIPChange(newPod)
	}
}

func (m *Manager) onPodDelete(pod *v1.Pod) {
	m.logger.WithFields(logrus.Fields{
		"pod":       pod.Name,
		"namespace": pod.Namespace,
	}).Debug("Pod deleted, cleaning up gateway configuration")

	m.cleanupPodGatewayConfiguration(pod)
}
```

---

## Pod Discovery and Management

### 1. Pod Watcher (`pkg/egressgateway/pod_watcher.go`)

```go
package egressgateway

import (
	"context"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	"github.com/cilium/cilium/pkg/k8s/client"
	"github.com/cilium/cilium/pkg/k8s/informers"
)

// PodWatcher watches for pod changes relevant to egress gateway policies
type PodWatcher struct {
	manager   *Manager
	k8sClient client.Clientset
	informer  cache.SharedIndexInformer
	stopCh    chan struct{}
}

// NewPodWatcher creates a new pod watcher
func NewPodWatcher(manager *Manager, k8sClient client.Clientset) *PodWatcher {
	return &PodWatcher{
		manager:   manager,
		k8sClient: k8sClient,
		stopCh:    make(chan struct{}),
	}
}

// Start starts the pod watcher
func (pw *PodWatcher) Start() error {
	// Create pod informer
	podListWatcher := cache.NewListWatchFromClient(
		pw.k8sClient.CoreV1().RESTClient(),
		"pods",
		v1.NamespaceAll,
		fields.Everything(),
	)

	pw.informer = cache.NewSharedIndexInformer(
		podListWatcher,
		&v1.Pod{},
		5*time.Minute, // Resync period
		cache.Indexers{},
	)

	// Set up event handlers
	pw.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    pw.handlePodAdd,
		UpdateFunc: pw.handlePodUpdate,
		DeleteFunc: pw.handlePodDelete,
	})

	// Start the informer
	go pw.informer.Run(pw.stopCh)

	// Wait for cache to sync
	if !cache.WaitForCacheSync(pw.stopCh, pw.informer.HasSynced) {
		return fmt.Errorf("timeout waiting for pod cache to sync")
	}

	return nil
}

// Stop stops the pod watcher
func (pw *PodWatcher) Stop() {
	close(pw.stopCh)
}

func (pw *PodWatcher) handlePodAdd(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		runtime.HandleError(fmt.Errorf("unexpected object type: %T", obj))
		return
	}

	pw.manager.onPodCreate(pod)
}

func (pw *PodWatcher) handlePodUpdate(oldObj, newObj interface{}) {
	oldPod, ok := oldObj.(*v1.Pod)
	if !ok {
		runtime.HandleError(fmt.Errorf("unexpected object type: %T", oldObj))
		return
	}

	newPod, ok := newObj.(*v1.Pod)
	if !ok {
		runtime.HandleError(fmt.Errorf("unexpected object type: %T", newObj))
		return
	}

	pw.manager.onPodUpdate(oldPod, newPod)
}

func (pw *PodWatcher) handlePodDelete(obj interface{}) {
	pod, ok := obj.(*v1.Pod)
	if !ok {
		// Handle deletion state
		deletedState, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			runtime.HandleError(fmt.Errorf("unexpected object type: %T", obj))
			return
		}
		pod, ok = deletedState.Obj.(*v1.Pod)
		if !ok {
			runtime.HandleError(fmt.Errorf("unexpected object type: %T", deletedState.Obj))
			return
		}
	}

	pw.manager.onPodDelete(pod)
}
```

### 2. Pod Network Introspection (`pkg/egressgateway/pod_networking.go`)

```go
package egressgateway

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/vishvananda/netns"
	"github.com/vishvananda/netlink"
	v1 "k8s.io/api/core/v1"
)

// PodNetworkIntrospector provides methods to introspect pod networking
type PodNetworkIntrospector struct {
	logger logrus.FieldLogger
}

// NewPodNetworkIntrospector creates a new pod network introspector
func NewPodNetworkIntrospector(logger logrus.FieldLogger) *PodNetworkIntrospector {
	return &PodNetworkIntrospector{
		logger: logger,
	}
}

// GetPodNetworkNamespace gets the network namespace for a pod
func (pni *PodNetworkIntrospector) GetPodNetworkNamespace(pod *v1.Pod) (string, error) {
	if pod.Spec.HostNetwork {
		return "host", nil
	}

	// Find pod's container ID
	containerID, err := pni.getPodMainContainerID(pod)
	if err != nil {
		return "", fmt.Errorf("failed to get container ID: %w", err)
	}

	// Get network namespace path
	netnsPath, err := pni.getContainerNetworkNamespace(containerID)
	if err != nil {
		return "", fmt.Errorf("failed to get network namespace: %w", err)
	}

	return netnsPath, nil
}

// GetPodInterfaces gets all network interfaces within a pod's network namespace
func (pni *PodNetworkIntrospector) GetPodInterfaces(pod *v1.Pod) (map[string]*InterfaceInfo, error) {
	netnsPath, err := pni.GetPodNetworkNamespace(pod)
	if err != nil {
		return nil, err
	}

	if netnsPath == "host" {
		return pni.getHostInterfaces()
	}

	return pni.getPodNamespaceInterfaces(netnsPath)
}

// GetPodInterfaceInfo gets information about a specific interface in a pod
func (pni *PodNetworkIntrospector) GetPodInterfaceInfo(pod *v1.Pod, interfaceName string) (*InterfaceInfo, error) {
	interfaces, err := pni.GetPodInterfaces(pod)
	if err != nil {
		return nil, err
	}

	info, exists := interfaces[interfaceName]
	if !exists {
		return nil, fmt.Errorf("interface %s not found in pod %s/%s", 
			interfaceName, pod.Namespace, pod.Name)
	}

	return info, nil
}

// ResolveEgressIPForPod resolves the egress IP for a pod based on interface/IP configuration
func (pni *PodNetworkIntrospector) ResolveEgressIPForPod(config *PolicyGatewayConfig, pod *v1.Pod) (net.IP, error) {
	// If explicit egress IP is configured, validate it's accessible
	if config.egressIP != nil {
		if err := pni.validatePodCanReachIP(pod, config.egressIP); err != nil {
			return nil, fmt.Errorf("configured egress IP not accessible from pod: %w", err)
		}
		return config.egressIP, nil
	}

	// If specific interface is configured, use its IP
	if config.iface != "" {
		interfaceInfo, err := pni.GetPodInterfaceInfo(pod, config.iface)
		if err != nil {
			return nil, fmt.Errorf("failed to get interface info: %w", err)
		}
		return interfaceInfo.IP, nil
	}

	// Auto-detect best egress IP
	return pni.autoDetectPodEgressIP(pod, config.networkNamespace)
}

// Helper methods

func (pni *PodNetworkIntrospector) getPodMainContainerID(pod *v1.Pod) (string, error) {
	// Look for the main container (first non-init container)
	for _, container := range pod.Status.ContainerStatuses {
		if container.State.Running != nil && container.ContainerID != "" {
			// Extract container ID from containerID field (format: docker://...)
			parts := strings.SplitN(container.ContainerID, "://", 2)
			if len(parts) == 2 {
				return parts[1], nil
			}
		}
	}

	return "", fmt.Errorf("no running container found")
}

func (pni *PodNetworkIntrospector) getContainerNetworkNamespace(containerID string) (string, error) {
	// Try different container runtime paths
	possiblePaths := []string{
		fmt.Sprintf("/proc/%s/ns/net", containerID),  // If containerID is actually PID
		fmt.Sprintf("/var/run/docker/netns/%s", containerID),  // Docker
		fmt.Sprintf("/var/run/containerd/netns/%s", containerID),  // containerd
	}

	for _, path := range possiblePaths {
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}

	// Fallback: try to find via /proc
	return pni.findNetworkNamespaceByContainer(containerID)
}

func (pni *PodNetworkIntrospector) findNetworkNamespaceByContainer(containerID string) (string, error) {
	// This is a more complex implementation that would need to:
	// 1. Query container runtime for PID
	// 2. Get /proc/PID/ns/net
	// For now, return an error
	return "", fmt.Errorf("container network namespace not found for %s", containerID)
}

func (pni *PodNetworkIntrospector) getPodNamespaceInterfaces(netnsPath string) (map[string]*InterfaceInfo, error) {
	// Open the network namespace
	ns, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open netns %s: %w", netnsPath, err)
	}
	defer ns.Close()

	// Get current namespace to restore later
	currentNS, err := netns.Get()
	if err != nil {
		return nil, fmt.Errorf("failed to get current netns: %w", err)
	}
	defer currentNS.Close()

	// Switch to pod's namespace
	if err := netns.Set(ns); err != nil {
		return nil, fmt.Errorf("failed to switch to netns: %w", err)
	}
	defer netns.Set(currentNS) // Restore original namespace

	// Get interfaces in the pod's namespace
	return pni.getCurrentNamespaceInterfaces()
}

func (pni *PodNetworkIntrospector) getCurrentNamespaceInterfaces() (map[string]*InterfaceInfo, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("failed to list links: %w", err)
	}

	interfaces := make(map[string]*InterfaceInfo)

	for _, link := range links {
		attrs := link.Attrs()
		
		// Get IP addresses for this interface
		addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			pni.logger.WithError(err).Warnf("Failed to get addresses for interface %s", attrs.Name)
			continue
		}

		// Use first IPv4 address if available
		var ip net.IP
		if len(addrs) > 0 {
			ip = addrs[0].IP
		}

		interfaces[attrs.Name] = &InterfaceInfo{
			IP:    ip,
			Index: attrs.Index,
			MTU:   attrs.MTU,
		}
	}

	return interfaces, nil
}

func (pni *PodNetworkIntrospector) getHostInterfaces() (map[string]*InterfaceInfo, error) {
	return pni.getCurrentNamespaceInterfaces()
}

func (pni *PodNetworkIntrospector) validatePodCanReachIP(pod *v1.Pod, ip net.IP) error {
	// This would implement connectivity checking logic
	// For now, assume it's reachable if it's not obviously unreachable
	if ip.IsLoopback() && !pod.Spec.HostNetwork {
		return fmt.Errorf("loopback IP not accessible from pod network")
	}
	
	return nil
}

func (pni *PodNetworkIntrospector) autoDetectPodEgressIP(pod *v1.Pod, netnsMode string) (net.IP, error) {
	interfaces, err := pni.GetPodInterfaces(pod)
	if err != nil {
		return nil, err
	}

	// Prioritize VPN interfaces for auto-detection
	vpnInterfaces := []string{"tun0", "tun1", "wg0", "wg1"}
	for _, iface := range vpnInterfaces {
		if info, exists := interfaces[iface]; exists && info.IP != nil {
			return info.IP, nil
		}
	}

	// Fall back to default interface
	for name, info := range interfaces {
		if name != "lo" && info.IP != nil {
			return info.IP, nil
		}
	}

	return nil, fmt.Errorf("no suitable egress IP found")
}
```

---

## Network Namespace Handling

### 1. Network Namespace Manager (`pkg/egressgateway/netns_manager.go`)

```go
package egressgateway

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/vishvananda/netns"
	v1 "k8s.io/api/core/v1"
)

// NetworkNamespaceManager manages network namespace operations for pod gateways
type NetworkNamespaceManager struct {
	logger logrus.FieldLogger
	cache  map[string]*NetNSInfo  // keyed by pod UID
}

type NetNSInfo struct {
	PodUID    string
	Path      string
	Handle    netns.NsHandle
	CreatedAt time.Time
	LastUsed  time.Time
}

// NewNetworkNamespaceManager creates a new network namespace manager
func NewNetworkNamespaceManager(logger logrus.FieldLogger) *NetworkNamespaceManager {
	return &NetworkNamespaceManager{
		logger: logger,
		cache:  make(map[string]*NetNSInfo),
	}
}

// GetPodNetworkNamespace gets or creates a network namespace handle for a pod
func (nsm *NetworkNamespaceManager) GetPodNetworkNamespace(pod *v1.Pod) (netns.NsHandle, error) {
	// Check cache first
	if info, exists := nsm.cache[string(pod.UID)]; exists {
		info.LastUsed = time.Now()
		return info.Handle, nil
	}

	// Get network namespace path
	netnsPath, err := nsm.resolvePodNetworkNamespacePath(pod)
	if err != nil {
		return 0, fmt.Errorf("failed to resolve network namespace path: %w", err)
	}

	// Open network namespace handle
	handle, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return 0, fmt.Errorf("failed to open network namespace %s: %w", netnsPath, err)
	}

	// Cache the handle
	nsm.cache[string(pod.UID)] = &NetNSInfo{
		PodUID:    string(pod.UID),
		Path:      netnsPath,
		Handle:    handle,
		CreatedAt: time.Now(),
		LastUsed:  time.Now(),
	}

	return handle, nil
}

// ExecuteInPodNetworkNamespace executes a function within a pod's network namespace
func (nsm *NetworkNamespaceManager) ExecuteInPodNetworkNamespace(pod *v1.Pod, fn func() error) error {
	// Get pod network namespace
	podNS, err := nsm.GetPodNetworkNamespace(pod)
	if err != nil {
		return fmt.Errorf("failed to get pod network namespace: %w", err)
	}

	// Get current namespace to restore later
	currentNS, err := netns.Get()
	if err != nil {
		return fmt.Errorf("failed to get current network namespace: %w", err)
	}
	defer currentNS.Close()

	// Switch to pod's namespace
	if err := netns.Set(podNS); err != nil {
		return fmt.Errorf("failed to switch to pod network namespace: %w", err)
	}

	// Ensure we restore the original namespace
	defer func() {
		if err := netns.Set(currentNS); err != nil {
			nsm.logger.WithError(err).Error("Failed to restore original network namespace")
		}
	}()

	// Execute the function in pod's namespace
	return fn()
}

// SetupPodGatewayInterface configures networking within a pod for gateway operation
func (nsm *NetworkNamespaceManager) SetupPodGatewayInterface(pod *v1.Pod, config *PolicyGatewayConfig) error {
	return nsm.ExecuteInPodNetworkNamespace(pod, func() error {
		return nsm.configurePodGatewayNetworking(config)
	})
}

// CleanupPodNetworkNamespace removes cached network namespace info for a pod
func (nsm *NetworkNamespaceManager) CleanupPodNetworkNamespace(pod *v1.Pod) {
	if info, exists := nsm.cache[string(pod.UID)]; exists {
		info.Handle.Close()
		delete(nsm.cache, string(pod.UID))
	}
}

// Helper methods

func (nsm *NetworkNamespaceManager) resolvePodNetworkNamespacePath(pod *v1.Pod) (string, error) {
	if pod.Spec.HostNetwork {
		return "", fmt.Errorf("pod uses host networking, no separate network namespace")
	}

	// Try to find the network namespace through container runtime
	// This is a simplified version - production would need container runtime integration
	
	// Method 1: Try to find via containerID
	for _, containerStatus := range pod.Status.ContainerStatuses {
		if containerStatus.State.Running != nil {
			netnsPath, err := nsm.getContainerNetworkNamespace(containerStatus.ContainerID)
			if err == nil {
				return netnsPath, nil
			}
		}
	}

	// Method 2: Try to find via pod sandbox
	if pod.Status.Phase == v1.PodRunning {
		netnsPath, err := nsm.findPodNetworkNamespaceByUID(string(pod.UID))
		if err == nil {
			return netnsPath, nil
		}
	}

	return "", fmt.Errorf("could not determine network namespace path for pod %s/%s", 
		pod.Namespace, pod.Name)
}

func (nsm *NetworkNamespaceManager) getContainerNetworkNamespace(containerID string) (string, error) {
	// Extract runtime and ID from containerID (format: runtime://id)
	parts := strings.SplitN(containerID, "://", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid container ID format: %s", containerID)
	}

	runtime := parts[0]
	id := parts[1]

	// Try different paths based on container runtime
	switch runtime {
	case "docker":
		return nsm.getDockerContainerNetNS(id)
	case "containerd":
		return nsm.getContainerdContainerNetNS(id) 
	case "cri-o":
		return nsm.getCRIOContainerNetNS(id)
	default:
		return "", fmt.Errorf("unsupported container runtime: %s", runtime)
	}
}

func (nsm *NetworkNamespaceManager) getDockerContainerNetNS(containerID string) (string, error) {
	// Query Docker for container PID
	// This would use Docker API or command line
	// For now, return error
	return "", fmt.Errorf("Docker network namespace resolution not implemented")
}

func (nsm *NetworkNamespaceManager) getContainerdContainerNetNS(containerID string) (string, error) {
	// Query containerd for container PID
	// This would use containerd API
	// For now, return error  
	return "", fmt.Errorf("containerd network namespace resolution not implemented")
}

func (nsm *NetworkNamespaceManager) getCRIOContainerNetNS(containerID string) (string, error) {
	// Query CRI-O for container PID
	// This would use CRI-O API
	// For now, return error
	return "", fmt.Errorf("CRI-O network namespace resolution not implemented")
}

func (nsm *NetworkNamespaceManager) findPodNetworkNamespaceByUID(podUID string) (string, error) {
	// This would search through /proc/*/ns/net to find the pod's namespace
	// Implementation would need to correlate with container runtime data
	return "", fmt.Errorf("pod network namespace discovery not implemented")
}

func (nsm *NetworkNamespaceManager) configurePodGatewayNetworking(config *PolicyGatewayConfig) error {
	// This function runs within the pod's network namespace
	// and sets up any necessary networking configuration
	
	nsm.logger.WithFields(logrus.Fields{
		"interface": config.iface,
		"egressIP":  config.egressIP,
	}).Info("Configuring pod gateway networking")

	// Validate interface exists
	if config.iface != "" {
		if err := nsm.validateInterfaceExists(config.iface); err != nil {
			return fmt.Errorf("interface validation failed: %w", err)
		}
	}

	// Configure routing if needed
	if err := nsm.setupGatewayRouting(config); err != nil {
		return fmt.Errorf("gateway routing setup failed: %w", err)
	}

	return nil
}

func (nsm *NetworkNamespaceManager) validateInterfaceExists(interfaceName string) error {
	_, err := net.InterfaceByName(interfaceName)
	return err
}

func (nsm *NetworkNamespaceManager) setupGatewayRouting(config *PolicyGatewayConfig) error {
	// Set up any necessary routing rules within the pod
	// This might include:
	// - Default route configuration
	// - Policy routing rules
	// - IP forwarding setup
	
	// For now, just log what we would do
	nsm.logger.WithFields(logrus.Fields{
		"interface": config.iface,
		"egressIP":  config.egressIP,
	}).Debug("Gateway routing setup completed")

	return nil
}

// Cleanup method for periodic cache maintenance
func (nsm *NetworkNamespaceManager) CleanupStaleEntries(maxAge time.Duration) {
	now := time.Now()
	
	for uid, info := range nsm.cache {
		if now.Sub(info.LastUsed) > maxAge {
			nsm.logger.WithField("podUID", uid).Debug("Cleaning up stale network namespace cache entry")
			info.Handle.Close()
			delete(nsm.cache, uid)
		}
	}
}
```

---

## Testing Strategy

### 1. Unit Tests (`pkg/egressgateway/pod_gateway_test.go`)

```go
package egressgateway

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
)

func TestParseEgressGatewayPodSelector(t *testing.T) {
	tests := []struct {
		name        string
		gateway     *ciliumv2.EgressGateway
		expectedErr string
	}{
		{
			name: "valid pod selector",
			gateway: &ciliumv2.EgressGateway{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
				Interface: "tun0",
				EgressIP:  "10.8.0.5",
			},
			expectedErr: "",
		},
		{
			name: "both selectors specified",
			gateway: &ciliumv2.EgressGateway{
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"role": "gateway",
					},
				},
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
			},
			expectedErr: "cannot specify both nodeSelector and podSelector",
		},
		{
			name:        "no selector specified",
			gateway:     &ciliumv2.EgressGateway{},
			expectedErr: "must specify either nodeSelector or podSelector",
		},
		{
			name: "pod namespace with node selector",
			gateway: &ciliumv2.EgressGateway{
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"role": "gateway",
					},
				},
				PodNamespace: "vpn-system",
			},
			expectedErr: "podNamespace can only be used with podSelector",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := parseEgressGateway(tt.gateway)
			
			if tt.expectedErr != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
				assert.Nil(t, config)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, config)
				
				if tt.gateway.PodSelector != nil {
					assert.Equal(t, GatewayTypePod, config.gatewayType)
					assert.Equal(t, tt.gateway.PodSelector, config.podSelector)
				}
			}
		})
	}
}

func TestResolvePodGateway(t *testing.T) {
	// Create test pods
	vpnPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gluetun-12345",
			Namespace: "vpn-system",
			UID:       "pod-uid-123",
			Labels: map[string]string{
				"app": "gluetun",
			},
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: "10.244.1.5",
		},
		Spec: v1.PodSpec{
			NodeName: "worker-1",
		},
	}

	// Mock manager
	manager := &Manager{
		podGatewayCache: &PodGatewayCache{
			policies: make(map[string]*PolicyGatewayConfig),
			pods:     make(map[string]*PodGatewayInfo),
		},
	}

	// Test configuration
	config := &PolicyGatewayConfig{
		gatewayType: GatewayTypePod,
		podSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"app": "gluetun",
			},
		},
		podNamespace: "vpn-system",
		iface:        "tun0",
	}

	// Mock pod selection to return our test pod
	manager.selectMatchingPods = func(selector *metav1.LabelSelector, namespace string) ([]*v1.Pod, error) {
		return []*v1.Pod{vpnPod}, nil
	}

	manager.getNodeIPForPod = func(pod *v1.Pod) (net.IP, error) {
		return net.ParseIP("192.168.1.10"), nil
	}

	manager.getCiliumEndpointID = func(pod *v1.Pod) (uint32, error) {
		return 12345, nil
	}

	manager.resolvePodNetworking = func(config *PolicyGatewayConfig, pod *v1.Pod) error {
		config.egressIP = net.ParseIP("10.8.0.5")
		return nil
	}

	// Test resolution
	err := manager.resolvePodGateway(config)
	require.NoError(t, err)

	// Verify results
	assert.Equal(t, net.ParseIP("10.244.1.5"), config.podIP)
	assert.Equal(t, net.ParseIP("192.168.1.10"), config.nodeIP)
	assert.Equal(t, uint32(12345), config.endpointID)
	assert.Equal(t, "gluetun-12345", config.podName)
}

func TestPodGatewayBPFMapUpdates(t *testing.T) {
	// Test BPF map update logic
	config := &PolicyGatewayConfig{
		gatewayType: GatewayTypePod,
		egressIP:    net.ParseIP("10.8.0.5"),
		podIP:       net.ParseIP("10.244.1.5"),
		nodeIP:      net.ParseIP("192.168.1.10"), 
		endpointID:  12345,
		networkNamespace: "pod",
	}

	// Mock BPF maps
	manager := &Manager{
		podPolicyMap:    newMockPodPolicyMap(),
		podEndpointMap:  newMockPodEndpointMap(),
		podInterfaceMap: newMockPodInterfaceMap(),
	}

	err := manager.updatePodGatewayMaps(config)
	require.NoError(t, err)

	// Verify map updates were called with correct data
	// This would test the actual BPF map update logic
}

// Mock implementations for testing
type mockPodPolicyMap struct {
	entries map[string]*PodGatewayPolicyEntry
}

func newMockPodPolicyMap() *mockPodPolicyMap {
	return &mockPodPolicyMap{
		entries: make(map[string]*PodGatewayPolicyEntry),
	}
}

func (m *mockPodPolicyMap) Update(config *PolicyGatewayConfig, entry *PodGatewayPolicyEntry) error {
	key := fmt.Sprintf("%s_%s", config.podIP.String(), config.nodeIP.String())
	m.entries[key] = entry
	return nil
}
```

### 2. Integration Tests (`test/k8s/egress_gateway_pod_test.go`)

```go
//go:build integration

package k8s

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
)

func TestPodEgressGatewayIntegration(t *testing.T) {
	ctx := context.Background()
	
	// Create test namespace
	testNS := &v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "egress-gateway-pod-test",
		},
	}
	_, err := k8sClient.CoreV1().Namespaces().Create(ctx, testNS, metav1.CreateOptions{})
	require.NoError(t, err)
	defer k8sClient.CoreV1().Namespaces().Delete(ctx, testNS.Name, metav1.DeleteOptions{})

	// Create VPN pod
	vpnPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-vpn-pod",
			Namespace: testNS.Name,
			Labels: map[string]string{
				"app": "test-vpn",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:  "vpn",
					Image: "test-vpn:latest",
					SecurityContext: &v1.SecurityContext{
						Capabilities: &v1.Capabilities{
							Add: []v1.Capability{"NET_ADMIN"},
						},
					},
				},
			},
		},
	}

	createdVPNPod, err := k8sClient.CoreV1().Pods(testNS.Name).Create(ctx, vpnPod, metav1.CreateOptions{})
	require.NoError(t, err)

	// Wait for pod to be running
	err = waitForPodRunning(ctx, testNS.Name, createdVPNPod.Name, 30*time.Second)
	require.NoError(t, err)

	// Create client pod
	clientPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-client-pod", 
			Namespace: testNS.Name,
			Labels: map[string]string{
				"app": "test-client",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:  "client",
					Image: "busybox:latest",
					Command: []string{"/bin/sleep", "3600"},
				},
			},
		},
	}

	createdClientPod, err := k8sClient.CoreV1().Pods(testNS.Name).Create(ctx, clientPod, metav1.CreateOptions{})
	require.NoError(t, err)

	// Wait for client pod to be running
	err = waitForPodRunning(ctx, testNS.Name, createdClientPod.Name, 30*time.Second)
	require.NoError(t, err)

	// Create egress gateway policy with pod selector
	policy := &ciliumv2.CiliumEgressGatewayPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod-egress-policy",
		},
		Spec: ciliumv2.CiliumEgressGatewayPolicySpec{
			Selectors: []ciliumv2.EgressRule{
				{
					PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "test-client",
						},
					},
				},
			},
			DestinationCIDRs: []ciliumv2.CIDR{"8.8.8.8/32"},
			EgressGateway: &ciliumv2.EgressGateway{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "test-vpn",
					},
				},
				PodNamespace:     testNS.Name,
				Interface:        "eth0", // Use eth0 for testing
				NetworkNamespace: "pod",
			},
		},
	}

	createdPolicy, err := ciliumClient.CiliumV2().CiliumEgressGatewayPolicies().Create(ctx, policy, metav1.CreateOptions{})
	require.NoError(t, err)
	defer ciliumClient.CiliumV2().CiliumEgressGatewayPolicies().Delete(ctx, createdPolicy.Name, metav1.DeleteOptions{})

	// Wait for policy to be applied
	time.Sleep(10 * time.Second)

	// Test traffic routing
	t.Run("traffic should route through VPN pod", func(t *testing.T) {
		// Execute curl from client pod to external IP
		output, err := execInPod(ctx, testNS.Name, createdClientPod.Name, "client", 
			[]string{"wget", "-q", "-O", "-", "http://httpbin.org/ip"})
		require.NoError(t, err)

		// Verify that the external IP seen matches the VPN pod's egress IP
		// This would require the test VPN pod to actually provide a different external IP
		assert.Contains(t, output, "origin") // Basic check that httpbin responded
	})

	t.Run("policy should show correct status", func(t *testing.T) {
		// Check that the policy shows the correct gateway pod information
		updatedPolicy, err := ciliumClient.CiliumV2().CiliumEgressGatewayPolicies().Get(ctx, createdPolicy.Name, metav1.GetOptions{})
		require.NoError(t, err)
		
		// Verify policy status (this would require status field implementation)
		assert.NotNil(t, updatedPolicy)
	})
}

func TestPodEgressGatewayFailover(t *testing.T) {
	ctx := context.Background()
	
	// Create multiple VPN pods and test failover when primary goes down
	// This would test the lexical ordering selection logic
}

func TestPodEgressGatewayNetworkNamespaces(t *testing.T) {
	ctx := context.Background()
	
	// Test different networkNamespace modes (auto, host, pod)
	// Verify that traffic routing works correctly in each mode
}

// Helper functions

func waitForPodRunning(ctx context.Context, namespace, name string, timeout time.Duration) error {
	return wait.Poll(1*time.Second, timeout, func() (bool, error) {
		pod, err := k8sClient.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return pod.Status.Phase == v1.PodRunning, nil
	})
}

func execInPod(ctx context.Context, namespace, podName, containerName string, command []string) (string, error) {
	// Implementation would use kubectl exec or client-go exec
	// For now, return placeholder
	return "mock output", nil
}
```

### 3. E2E Tests with Gluetun (`test/e2e/egress_gateway_gluetun_test.go`)

```go
//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
)

func TestGluetunVPNEgressGateway(t *testing.T) {
	ctx := context.Background()
	
	// Create VPN namespace
	vpnNS := createTestNamespace(t, "vpn-gateway-test")
	defer deleteTestNamespace(t, vpnNS.Name)

	// Deploy Gluetun VPN pod
	gluetunPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gluetun-vpn",
			Namespace: vpnNS.Name,
			Labels: map[string]string{
				"app":          "gluetun",
				"vpn-provider": "nordvpn",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:  "gluetun",
					Image: "qmcgaw/gluetun:latest",
					SecurityContext: &v1.SecurityContext{
						Capabilities: &v1.Capabilities{
							Add: []v1.Capability{"NET_ADMIN"},
						},
					},
					Env: []v1.EnvVar{
						{
							Name:  "VPN_SERVICE_PROVIDER",
							Value: "nordvpn",
						},
						{
							Name:  "VPN_TYPE",
							Value: "openvpn",
						},
						// Add other necessary VPN configuration
					},
					Ports: []v1.ContainerPort{
						{
							ContainerPort: 8888,
							Name:          "proxy",
						},
					},
				},
			},
		},
	}

	createdGluetun, err := k8sClient.CoreV1().Pods(vpnNS.Name).Create(ctx, gluetunPod, metav1.CreateOptions{})
	require.NoError(t, err)

	// Wait for Gluetun to establish VPN connection
	err = waitForPodCondition(ctx, vpnNS.Name, createdGluetun.Name, func(pod *v1.Pod) bool {
		// Check if Gluetun has established VPN connection
		// This would check logs or other indicators
		return pod.Status.Phase == v1.PodRunning
	}, 120*time.Second)
	require.NoError(t, err)

	// Create test client pods
	clientPod := createTestClientPod(t, vpnNS.Name, "test-client", map[string]string{
		"app": "test-client",
	})

	// Create egress gateway policy using Gluetun
	policy := &ciliumv2.CiliumEgressGatewayPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gluetun-egress-policy",
		},
		Spec: ciliumv2.CiliumEgressGatewayPolicySpec{
			Selectors: []ciliumv2.EgressRule{
				{
					PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "test-client",
						},
					},
				},
			},
			DestinationCIDRs: []ciliumv2.CIDR{"0.0.0.0/0"},
			ExcludedCIDRs: []ciliumv2.CIDR{
				"10.0.0.0/8",
				"172.16.0.0/12", 
				"192.168.0.0/16",
			},
			EgressGateway: &ciliumv2.EgressGateway{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
				PodNamespace:     vpnNS.Name,
				Interface:        "tun0",
				NetworkNamespace: "pod",
			},
		},
	}

	createdPolicy, err := ciliumClient.CiliumV2().CiliumEgressGatewayPolicies().Create(ctx, policy, metav1.CreateOptions{})
	require.NoError(t, err)
	defer ciliumClient.CiliumV2().CiliumEgressGatewayPolicies().Delete(ctx, createdPolicy.Name, metav1.DeleteOptions{})

	// Wait for policy propagation
	time.Sleep(30 * time.Second)

	// Test 1: Verify external IP matches VPN exit IP
	t.Run("external IP should match VPN exit IP", func(t *testing.T) {
		// Get VPN exit IP from Gluetun
		vpnExitIP, err := getGluetunExitIP(ctx, vpnNS.Name, createdGluetun.Name)
		require.NoError(t, err)

		// Check external IP as seen by client pod
		clientExternalIP, err := getClientExternalIP(ctx, vpnNS.Name, clientPod.Name)
		require.NoError(t, err)

		assert.Equal(t, vpnExitIP, clientExternalIP)
	})

	// Test 2: Verify DNS resolution works through VPN
	t.Run("DNS should work through VPN", func(t *testing.T) {
		output, err := execInPod(ctx, vpnNS.Name, clientPod.Name, "client",
			[]string{"nslookup", "google.com"})
		require.NoError(t, err)
		assert.Contains(t, output, "google.com")
	})

	// Test 3: Verify VPN geo-location
	t.Run("geo-location should match VPN server location", func(t *testing.T) {
		geoInfo, err := getClientGeoLocation(ctx, vpnNS.Name, clientPod.Name)
		require.NoError(t, err)
		
		// This would verify that the geo-location matches the VPN server location
		// based on the VPN configuration
		assert.NotEmpty(t, geoInfo)
	})

	// Test 4: Test traffic isolation
	t.Run("traffic should not leak outside VPN", func(t *testing.T) {
		// This would test that even if VPN connection fails,
		// traffic doesn't leak to the original external IP
		// Implementation would depend on specific testing strategy
	})
}

func TestMultipleGluetunInstances(t *testing.T) {
	ctx := context.Background()
	
	// Test multiple Gluetun instances for redundancy
	// Verify that the lexical ordering selection works correctly
	// Test failover when primary VPN pod fails
}

func TestGluetunPodRecreation(t *testing.T) {
	ctx := context.Background()
	
	// Test that when Gluetun pod is deleted and recreated,
	// the egress gateway policy correctly updates to use the new pod
}

// Helper functions specific to Gluetun testing

func getGluetunExitIP(ctx context.Context, namespace, podName string) (string, error) {
	// Query Gluetun's control interface or logs to get VPN exit IP
	output, err := execInPod(ctx, namespace, podName, "gluetun",
		[]string{"wget", "-q", "-O", "-", "http://ipinfo.io/ip"})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(output), nil
}

func getClientExternalIP(ctx context.Context, namespace, podName string) (string, error) {
	// Get external IP as seen by client pod
	output, err := execInPod(ctx, namespace, podName, "client",
		[]string{"wget", "-q", "-O", "-", "http://ipinfo.io/ip"})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(output), nil
}

func getClientGeoLocation(ctx context.Context, namespace, podName string) (string, error) {
	// Get geo-location information for client pod's external IP
	output, err := execInPod(ctx, namespace, podName, "client",
		[]string{"wget", "-q", "-O", "-", "http://ipinfo.io/json"})
	if err != nil {
		return "", err
	}
	return output, nil
}

func createTestClientPod(t *testing.T, namespace, name string, labels map[string]string) *v1.Pod {
	clientPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:  "client",
					Image: "curlimages/curl:latest",
					Command: []string{"/bin/sleep", "3600"},
				},
			},
		},
	}

	createdPod, err := k8sClient.CoreV1().Pods(namespace).Create(context.Background(), clientPod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForPodRunning(context.Background(), namespace, createdPod.Name, 30*time.Second)
	require.NoError(t, err)

	return createdPod
}
```

---

## Migration and Compatibility

### 1. Backward Compatibility Strategy

```go
// Migration helper for existing policies
func migrateExistingPolicies(ctx context.Context, ciliumClient ciliumv2.Interface) error {
	// List all existing policies
	policies, err := ciliumClient.CiliumEgressGatewayPolicies().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list existing policies: %w", err)
	}

	for _, policy := range policies.Items {
		// Check if policy uses old format that needs migration
		if needsMigration(&policy) {
			migratedPolicy := migratePolicy(&policy)
			
			// Update the policy
			_, err := ciliumClient.CiliumEgressGatewayPolicies().Update(ctx, migratedPolicy, metav1.UpdateOptions{})
			if err != nil {
				return fmt.Errorf("failed to migrate policy %s: %w", policy.Name, err)
			}
		}
	}

	return nil
}

func needsMigration(policy *ciliumv2.CiliumEgressGatewayPolicy) bool {
	// Check if policy uses deprecated fields or formats
	return false // No migration needed for this new feature
}

func migratePolicy(policy *ciliumv2.CiliumEgressGatewayPolicy) *ciliumv2.CiliumEgressGatewayPolicy {
	// Apply any necessary migrations
	return policy
}
```

### 2. Feature Flag Support

```go
// Feature flag for pod gateway functionality
const (
	FeaturePodEgressGateway = "pod-egress-gateway"
)

// Check if pod egress gateway feature is enabled
func (m *Manager) isPodEgressGatewayEnabled() bool {
	return option.Config.IsEnabled(FeaturePodEgressGateway)
}

// Conditional handling based on feature flag
func (m *Manager) handleEgressGatewayPolicy(policy *ciliumv2.CiliumEgressGatewayPolicy) error {
	if policy.Spec.EgressGateway != nil && policy.Spec.EgressGateway.PodSelector != nil {
		if !m.isPodEgressGatewayEnabled() {
			return fmt.Errorf("pod egress gateway feature is not enabled")
		}
		return m.handlePodEgressGateway(policy)
	}
	
	return m.handleNodeEgressGateway(policy)
}
```

---

## Implementation Phases

### Phase 1: Core Infrastructure (4-6 weeks)
1. **API Changes**: Update Go types and CRD schema
2. **Basic Parser**: Implement `parseEgressGateway` with pod selector support
3. **Pod Discovery**: Basic pod selection and tracking
4. **Unit Tests**: Core functionality testing

### Phase 2: BPF Datapath (6-8 weeks)
1. **BPF Maps**: Implement new pod gateway maps
2. **Core BPF Functions**: Pod lookup and redirect logic
3. **Integration**: Hook into existing BPF programs
4. **Basic Testing**: BPF functionality testing

### Phase 3: Network Namespace Handling (4-6 weeks)
1. **Namespace Manager**: Pod network namespace operations
2. **Interface Resolution**: Pod interface introspection
3. **Networking Setup**: Pod gateway network configuration
4. **Integration Tests**: End-to-end testing

### Phase 4: Production Readiness (4-6 weeks)
1. **Monitoring**: Metrics and observability
2. **Error Handling**: Robust error recovery
3. **Performance**: Optimization and tuning
4. **E2E Tests**: Comprehensive testing with real VPN pods

### Phase 5: Documentation and Release (2-3 weeks)
1. **Documentation**: User guides and API documentation
2. **Examples**: Gluetun and other VPN pod examples
3. **Migration Guide**: Upgrade instructions
4. **Release**: Alpha/Beta release preparation

---

## Conclusion

This implementation plan provides a complete roadmap for adding pod-based egress gateway support to Cilium. The design maintains backward compatibility while enabling powerful new use cases like routing traffic through VPN pods.

Key benefits:
- True pod-level gateway routing through VPN interfaces
- Flexible network namespace handling (auto, host, pod modes)
- Robust pod lifecycle management
- Comprehensive testing strategy
- Phased implementation approach

The implementation touches multiple layers of Cilium (API, control plane, BPF datapath) but follows established patterns and maintains architectural consistency.

Estimated total implementation time: **20-29 weeks** with proper testing and documentation.