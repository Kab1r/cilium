// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"net"
	"net/netip"

	"github.com/cilium/cilium/pkg/policy/api"
)

// NetInterface represents a network interface within a namespace
type NetInterface struct {
	Name    string
	Index   int
	MTU     int
	IP      net.IP
	Gateway net.IP
	Type    string // tun, tap, veth, etc.
}

// GatewayType represents the type of gateway (node or pod)
type GatewayType int

const (
	GatewayTypeNode GatewayType = iota
	GatewayTypePod
)

// policyGatewayConfig is the internal representation of an egress gateway,
// describing which node or pod should act as egress gateway for a given policy.
type policyGatewayConfig struct {
	gatewayType      GatewayType
	nodeSelector     api.EndpointSelector
	podSelector      api.EndpointSelector
	podNamespace     string
	networkNamespace string
	iface            string
	egressIP         netip.Addr
}