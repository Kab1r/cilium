// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	slimv1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/meta/v1"
	nodeTypes "github.com/cilium/cilium/pkg/node/types"
)

func TestParseEgressGatewayPodSelector(t *testing.T) {
	tests := []struct {
		name        string
		gateway     *v2.EgressGateway
		expectedErr string
		expectedType GatewayType
	}{
		{
			name: "valid pod selector with interface",
			gateway: &v2.EgressGateway{
				PodSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
				Interface: "tun0",
			},
			expectedErr:  "",
			expectedType: GatewayTypePod,
		},
		{
			name: "valid pod selector with egress IP",
			gateway: &v2.EgressGateway{
				PodSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
				EgressIP: "10.8.0.5",
			},
			expectedErr:  "",
			expectedType: GatewayTypePod,
		},
		{
			name: "valid node selector (backward compatibility)",
			gateway: &v2.EgressGateway{
				NodeSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"role": "gateway",
					},
				},
				EgressIP: "192.168.1.100",
			},
			expectedErr:  "",
			expectedType: GatewayTypeNode,
		},
		{
			name: "both selectors specified",
			gateway: &v2.EgressGateway{
				NodeSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"role": "gateway",
					},
				},
				PodSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
			},
			expectedErr: "cannot specify both nodeSelector and podSelector",
		},
		{
			name:        "no selector specified",
			gateway:     &v2.EgressGateway{},
			expectedErr: "must specify either nodeSelector or podSelector",
		},
		{
			name: "pod namespace with node selector",
			gateway: &v2.EgressGateway{
				NodeSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"role": "gateway",
					},
				},
				PodNamespace: "vpn-system",
			},
			expectedErr: "podNamespace can only be used with podSelector",
		},
		{
			name: "network namespace with node selector",
			gateway: &v2.EgressGateway{
				NodeSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"role": "gateway",
					},
				},
				NetworkNamespace: "pod",
			},
			expectedErr: "networkNamespace can only be used with podSelector",
		},
		{
			name: "pod selector with all pod fields",
			gateway: &v2.EgressGateway{
				PodSelector: &slimv1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "gluetun",
					},
				},
				PodNamespace:     "vpn-system",
				NetworkNamespace: "pod",
				Interface:        "tun0",
			},
			expectedErr:  "",
			expectedType: GatewayTypePod,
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
				assert.Equal(t, tt.expectedType, config.gatewayType)

				if tt.gateway.PodSelector != nil {
					assert.Equal(t, GatewayTypePod, config.gatewayType)
					assert.Equal(t, tt.gateway.PodNamespace, config.podNamespace)
					
					expectedNetNS := tt.gateway.NetworkNamespace
					if expectedNetNS == "" {
						expectedNetNS = "auto"
					}
					assert.Equal(t, expectedNetNS, config.networkNamespace)
				}

				if tt.gateway.NodeSelector != nil {
					assert.Equal(t, GatewayTypeNode, config.gatewayType)
				}

				if tt.gateway.EgressIP != "" {
					expectedIP, err := netip.ParseAddr(tt.gateway.EgressIP)
					require.NoError(t, err)
					assert.Equal(t, expectedIP, config.egressIP)
				}

				if tt.gateway.Interface != "" {
					assert.Equal(t, tt.gateway.Interface, config.iface)
				}
			}
		})
	}
}

func TestPolicyGatewayConfigSelectorMethods(t *testing.T) {
	// Test node selector matching
	nodeConfig := &policyGatewayConfig{
		gatewayType: GatewayTypeNode,
	}

	podConfig := &policyGatewayConfig{
		gatewayType:  GatewayTypePod,
		podNamespace: "vpn-system",
	}

	t.Run("node selector only matches nodes", func(t *testing.T) {
		assert.False(t, nodeConfig.selectsPodAsGateway(map[string]string{"app": "gluetun"}, "vpn-system"))
		
		// Create a mock node for testing
		mockNode := nodeTypes.Node{}
		assert.False(t, podConfig.selectsNodeAsGateway(mockNode))
	})

	t.Run("pod selector namespace filtering", func(t *testing.T) {
		// Should not match pods in different namespace
		assert.False(t, podConfig.selectsPodAsGateway(map[string]string{"app": "gluetun"}, "other-namespace"))
		
		// Should match pods in correct namespace (if selector matches)
		// Note: This would require setting up the actual pod selector, which involves more complex setup
	})
}

func TestParseEgressGatewayBackwardCompatibility(t *testing.T) {
	// Test that existing node-based configurations still work
	existingConfig := &v2.EgressGateway{
		NodeSelector: &slimv1.LabelSelector{
			MatchLabels: map[string]string{
				"egress-node": "true",
			},
		},
		EgressIP: "192.168.1.100",
	}

	config, err := parseEgressGateway(existingConfig)
	require.NoError(t, err)
	assert.Equal(t, GatewayTypeNode, config.gatewayType)
	assert.Equal(t, "192.168.1.100", config.egressIP.String())
}

func TestParseEgressGatewayVPNExample(t *testing.T) {
	// Test a realistic gluetun VPN pod configuration
	vpnConfig := &v2.EgressGateway{
		PodSelector: &slimv1.LabelSelector{
			MatchLabels: map[string]string{
				"app":          "gluetun",
				"vpn-provider": "nordvpn",
			},
		},
		PodNamespace:     "vpn-system",
		Interface:        "tun0",
		NetworkNamespace: "pod",
	}

	config, err := parseEgressGateway(vpnConfig)
	require.NoError(t, err)
	assert.Equal(t, GatewayTypePod, config.gatewayType)
	assert.Equal(t, "vpn-system", config.podNamespace)
	assert.Equal(t, "tun0", config.iface)
	assert.Equal(t, "pod", config.networkNamespace)
}

func TestParseEgressGatewayNetworkNamespaceDefault(t *testing.T) {
	// Test that networkNamespace defaults to "auto" for pod selectors
	config := &v2.EgressGateway{
		PodSelector: &slimv1.LabelSelector{
			MatchLabels: map[string]string{
				"app": "gluetun",
			},
		},
		// NetworkNamespace not specified
	}

	parsed, err := parseEgressGateway(config)
	require.NoError(t, err)
	assert.Equal(t, "auto", parsed.networkNamespace)
}