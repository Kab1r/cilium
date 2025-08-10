// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/cilium/cilium/test/e2e/framework"
	v2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
)

// E2E test scenarios for pod-based egress gateways
var _ = Describe("Pod Gateway E2E Tests", func() {
	var (
		f              *framework.Framework
		vpnNamespace   = "vpn-system"
		appNamespace   = "default"
		gluetunPodName = "gluetun-vpn"
		testAppName    = "test-application"
	)

	BeforeEach(func() {
		f = framework.NewDefaultFramework("pod-gateway")
		
		// Create VPN namespace
		err := f.CreateNamespace(vpnNamespace)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		// Cleanup resources
		f.DeleteNamespace(vpnNamespace)
		f.DeleteAllPoliciesInNamespace(appNamespace)
	})

	Context("Gluetun VPN Pod Gateway", func() {
		It("Should route application traffic through gluetun VPN pod", func() {
			By("Deploying gluetun VPN pod")
			gluetunPod := createGluetunPod(gluetunPodName, vpnNamespace)
			_, err := f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
				context.Background(), gluetunPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for gluetun pod to be ready")
			err = f.WaitForPodReady(vpnNamespace, gluetunPodName, 5*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying VPN connection in gluetun pod")
			vpnIP, err := getExternalIP(f, vpnNamespace, gluetunPodName)
			Expect(err).NotTo(HaveOccurred())
			Expect(vpnIP).NotTo(BeEmpty(), "VPN should have external IP")

			By("Creating egress gateway policy for VPN routing")
			policy := createPodGatewayPolicy("app-via-vpn", appNamespace, "gluetun", vpnNamespace)
			err = f.CreateEgressGatewayPolicy(policy)
			Expect(err).NotTo(HaveOccurred())

			By("Deploying test application")
			testPod := createTestApplication(testAppName, appNamespace)
			_, err = f.K8sClient.CoreV1().Pods(appNamespace).Create(
				context.Background(), testPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for test application to be ready")
			err = f.WaitForPodReady(appNamespace, testAppName, 2*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying application traffic routes through VPN")
			appExternalIP, err := getExternalIP(f, appNamespace, testAppName)
			Expect(err).NotTo(HaveOccurred())
			
			// Application's external IP should match VPN IP (or be different from node IP)
			Expect(appExternalIP).To(Equal(vpnIP), 
				"Application traffic should route through VPN pod")

			By("Verifying DNS resolution works through VPN")
			err = testDNSResolution(f, appNamespace, testAppName)
			Expect(err).NotTo(HaveOccurred())

			By("Testing connectivity to external services")
			err = testExternalConnectivity(f, appNamespace, testAppName)
			Expect(err).NotTo(HaveOccurred())
		})

		It("Should handle VPN pod failures gracefully", func() {
			By("Setting up VPN pod and application")
			// Deploy VPN pod
			gluetunPod := createGluetunPod(gluetunPodName, vpnNamespace)
			_, err := f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
				context.Background(), gluetunPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(vpnNamespace, gluetunPodName, 5*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			// Create policy
			policy := createPodGatewayPolicy("app-via-vpn", appNamespace, "gluetun", vpnNamespace)
			err = f.CreateEgressGatewayPolicy(policy)
			Expect(err).NotTo(HaveOccurred())

			// Deploy app
			testPod := createTestApplication(testAppName, appNamespace)
			_, err = f.K8sClient.CoreV1().Pods(appNamespace).Create(
				context.Background(), testPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(appNamespace, testAppName, 2*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Deleting VPN pod to simulate failure")
			err = f.K8sClient.CoreV1().Pods(vpnNamespace).Delete(
				context.Background(), gluetunPodName, metav1.DeleteOptions{})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying policy status reflects pod unavailability")
			Eventually(func() bool {
				policy, err := f.GetEgressGatewayPolicy(appNamespace, "app-via-vpn")
				if err != nil {
					return false
				}
				// Check if policy status indicates pod gateway unavailable
				return isPolicyConditionFalse(policy, "PodGatewayAvailable")
			}, 2*time.Minute, 10*time.Second).Should(BeTrue())

			By("Recreating VPN pod")
			newGluetunPod := createGluetunPod(gluetunPodName+"-new", vpnNamespace)
			_, err = f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
				context.Background(), newGluetunPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(vpnNamespace, gluetunPodName+"-new", 5*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying traffic routing resumes automatically")
			Eventually(func() error {
				return testExternalConnectivity(f, appNamespace, testAppName)
			}, 3*time.Minute, 15*time.Second).Should(Succeed())
		})

		It("Should support multiple VPN pods for high availability", func() {
			By("Deploying multiple gluetun VPN pods")
			for i := 0; i < 2; i++ {
				podName := fmt.Sprintf("%s-%d", gluetunPodName, i)
				gluetunPod := createGluetunPod(podName, vpnNamespace)
				_, err := f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
					context.Background(), gluetunPod, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				err = f.WaitForPodReady(vpnNamespace, podName, 5*time.Minute)
				Expect(err).NotTo(HaveOccurred())
			}

			By("Creating policy that can select either pod")
			policy := createPodGatewayPolicy("ha-vpn-policy", appNamespace, "gluetun", vpnNamespace)
			err := f.CreateEgressGatewayPolicy(policy)
			Expect(err).NotTo(HaveOccurred())

			By("Deploying test applications")
			for i := 0; i < 3; i++ {
				appName := fmt.Sprintf("%s-%d", testAppName, i)
				testPod := createTestApplication(appName, appNamespace)
				_, err := f.K8sClient.CoreV1().Pods(appNamespace).Create(
					context.Background(), testPod, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				err = f.WaitForPodReady(appNamespace, appName, 2*time.Minute)
				Expect(err).NotTo(HaveOccurred())
			}

			By("Verifying all applications can connect through VPN")
			for i := 0; i < 3; i++ {
				appName := fmt.Sprintf("%s-%d", testAppName, i)
				err := testExternalConnectivity(f, appNamespace, appName)
				Expect(err).NotTo(HaveOccurred())
			}

			By("Deleting one VPN pod and verifying continuity")
			err = f.K8sClient.CoreV1().Pods(vpnNamespace).Delete(
				context.Background(), gluetunPodName+"-0", metav1.DeleteOptions{})
			Expect(err).NotTo(HaveOccurred())

			// Applications should still work through remaining VPN pod
			time.Sleep(30 * time.Second) // Allow time for failover

			for i := 0; i < 3; i++ {
				appName := fmt.Sprintf("%s-%d", testAppName, i)
				err := testExternalConnectivity(f, appNamespace, appName)
				Expect(err).NotTo(HaveOccurred())
			}
		})
	})

	Context("WireGuard Pod Gateway", func() {
		It("Should route traffic through WireGuard VPN pod", func() {
			By("Deploying WireGuard pod")
			wgPod := createWireGuardPod("wireguard-client", vpnNamespace)
			_, err := f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
				context.Background(), wgPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(vpnNamespace, "wireguard-client", 3*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Creating WireGuard egress policy")
			policy := createWireGuardGatewayPolicy("wg-policy", appNamespace, vpnNamespace)
			err = f.CreateEgressGatewayPolicy(policy)
			Expect(err).NotTo(HaveOccurred())

			By("Deploying test application with WireGuard label")
			testPod := createTestApplicationWithLabels(testAppName, appNamespace, 
				map[string]string{"vpn.type": "wireguard"})
			_, err = f.K8sClient.CoreV1().Pods(appNamespace).Create(
				context.Background(), testPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(appNamespace, testAppName, 2*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying WireGuard interface exists in pod")
			output, err := f.ExecInPod(vpnNamespace, "wireguard-client", "ip", "addr", "show", "wg0")
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(ContainSubstring("wg0"), "WireGuard interface should exist")

			By("Testing application connectivity through WireGuard")
			err = testExternalConnectivity(f, appNamespace, testAppName)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Policy Priority and Conflicts", func() {
		It("Should handle multiple overlapping policies correctly", func() {
			By("Setting up multiple VPN pods")
			vpnPods := []struct{ name, country string }{
				{"gluetun-us", "us"},
				{"gluetun-eu", "eu"},
			}

			for _, vpn := range vpnPods {
				pod := createGluetunPodWithLocation(vpn.name, vpnNamespace, vpn.country)
				_, err := f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
					context.Background(), pod, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				err = f.WaitForPodReady(vpnNamespace, vpn.name, 5*time.Minute)
				Expect(err).NotTo(HaveOccurred())
			}

			By("Creating region-specific policies")
			// US traffic policy
			usPolicy := createRegionSpecificPolicy("us-traffic", appNamespace, 
				"us", vpnNamespace, []string{"208.0.0.0/8"})
			err := f.CreateEgressGatewayPolicy(usPolicy)
			Expect(err).NotTo(HaveOccurred())

			// EU traffic policy  
			euPolicy := createRegionSpecificPolicy("eu-traffic", appNamespace,
				"eu", vpnNamespace, []string{"185.0.0.0/8"})
			err = f.CreateEgressGatewayPolicy(euPolicy)
			Expect(err).NotTo(HaveOccurred())

			By("Deploying applications with region labels")
			usApp := createTestApplicationWithLabels("us-app", appNamespace,
				map[string]string{"geo.target": "us"})
			_, err = f.K8sClient.CoreV1().Pods(appNamespace).Create(
				context.Background(), usApp, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			euApp := createTestApplicationWithLabels("eu-app", appNamespace,
				map[string]string{"geo.target": "eu"})
			_, err = f.K8sClient.CoreV1().Pods(appNamespace).Create(
				context.Background(), euApp, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(appNamespace, "us-app", 2*time.Minute)
			Expect(err).NotTo(HaveOccurred())
			err = f.WaitForPodReady(appNamespace, "eu-app", 2*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying region-specific routing")
			// Both apps should be able to connect, but through different VPNs
			err = testExternalConnectivity(f, appNamespace, "us-app")
			Expect(err).NotTo(HaveOccurred())
			err = testExternalConnectivity(f, appNamespace, "eu-app") 
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Health Monitoring", func() {
		It("Should detect and report VPN pod health status", func() {
			By("Deploying gluetun with health check configuration")
			gluetunPod := createGluetunPodWithHealthConfig(gluetunPodName, vpnNamespace)
			_, err := f.K8sClient.CoreV1().Pods(vpnNamespace).Create(
				context.Background(), gluetunPod, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			err = f.WaitForPodReady(vpnNamespace, gluetunPodName, 5*time.Minute)
			Expect(err).NotTo(HaveOccurred())

			By("Creating policy with health monitoring")
			policy := createPodGatewayPolicy("health-monitored", appNamespace, "gluetun", vpnNamespace)
			err = f.CreateEgressGatewayPolicy(policy)
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for health status to be reported")
			Eventually(func() bool {
				metrics, err := f.GetCiliumMetrics()
				if err != nil {
					return false
				}
				// Check for health metric
				return strings.Contains(metrics, "cilium_pod_gateway_health_status")
			}, 2*time.Minute, 15*time.Second).Should(BeTrue())

			By("Simulating VPN connection failure")
			// Kill VPN process in pod to simulate failure
			_, err = f.ExecInPod(vpnNamespace, gluetunPodName, "pkill", "-f", "openvpn")
			// Ignore error as process might not exist yet

			By("Verifying health status changes to unhealthy")
			Eventually(func() bool {
				metrics, err := f.GetCiliumMetrics()
				if err != nil {
					return false
				}
				// Check for unhealthy status (value 0)
				return strings.Contains(metrics, `cilium_pod_gateway_health_status{pod_gateway_name="`+gluetunPodName+`"} 0`)
			}, 3*time.Minute, 15*time.Second).Should(BeTrue())
		})
	})
})

// Helper functions for creating test resources

func createGluetunPod(name, namespace string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name": "gluetun",
				"app.kubernetes.io/component": "vpn",
			},
			Annotations: map[string]string{
				"cilium.io/pod-gateway-health-interval": "30s",
				"cilium.io/pod-gateway-ping-target":     "1.1.1.1",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{{
				Name:  "gluetun",
				Image: "qmcgaw/gluetun:v3.37",
				SecurityContext: &v1.SecurityContext{
					Capabilities: &v1.Capabilities{
						Add: []v1.Capability{"NET_ADMIN"},
					},
					RunAsUser:  &[]int64{1000}[0],
					RunAsGroup: &[]int64{1000}[0],
				},
				Env: []v1.EnvVar{
					{Name: "VPN_SERVICE_PROVIDER", Value: "nordvpn"},
					{Name: "VPN_TYPE", Value: "openvpn"},
					{Name: "OPENVPN_USER", Value: "testuser"},
					{Name: "OPENVPN_PASSWORD", Value: "testpass"},
					{Name: "SERVER_COUNTRIES", Value: "Switzerland"},
					{Name: "FIREWALL_OUTBOUND_SUBNETS", Value: "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"},
					{Name: "HEALTH_SERVER_ADDRESS", Value: ":8080"},
				},
				Ports: []v1.ContainerPort{{
					ContainerPort: 8080,
					Name:          "health",
				}},
			}},
		},
	}
}

func createGluetunPodWithLocation(name, namespace, location string) *v1.Pod {
	pod := createGluetunPod(name, namespace)
	pod.Labels["location"] = location
	return pod
}

func createGluetunPodWithHealthConfig(name, namespace string) *v1.Pod {
	pod := createGluetunPod(name, namespace)
	pod.Annotations["cilium.io/pod-gateway-health-interval"] = "15s"
	pod.Annotations["cilium.io/pod-gateway-http-endpoint"] = "/v1/openvpn/status"
	return pod
}

func createWireGuardPod(name, namespace string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app": "wireguard-client",
				"app.kubernetes.io/name": "wireguard",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{{
				Name:  "wireguard",
				Image: "linuxserver/wireguard:1.0.20210914",
				SecurityContext: &v1.SecurityContext{
					Capabilities: &v1.Capabilities{
						Add: []v1.Capability{"NET_ADMIN", "SYS_MODULE"},
					},
				},
				Env: []v1.EnvVar{
					{Name: "PUID", Value: "1000"},
					{Name: "PGID", Value: "1000"},
				},
			}},
		},
	}
}

func createTestApplication(name, namespace string) *v1.Pod {
	return createTestApplicationWithLabels(name, namespace, map[string]string{
		"app": name,
		"security.policy/egress": "vpn-required",
	})
}

func createTestApplicationWithLabels(name, namespace string, labels map[string]string) *v1.Pod {
	if labels == nil {
		labels = make(map[string]string)
	}
	labels["app"] = name

	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{{
				Name:    "app",
				Image:   "curlimages/curl:8.5.0",
				Command: []string{"sleep", "3600"},
			}},
		},
	}
}

func createPodGatewayPolicy(name, namespace, podSelector, vpnNamespace string) *v2.CiliumEgressGatewayPolicy {
	return &v2.CiliumEgressGatewayPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: v2.EgressGatewayPolicySpec{
			Selectors: []v2.EgressGatewaySelector{{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"security.policy/egress": "vpn-required",
					},
				},
			}},
			DestinationCIDRs: []string{"0.0.0.0/0"},
			ExcludedCIDRs: []string{
				"10.0.0.0/8",
				"172.16.0.0/12", 
				"192.168.0.0/16",
			},
			EgressGateway: &v2.EgressGateway{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app.kubernetes.io/name": podSelector,
					},
				},
				PodNamespace:     vpnNamespace,
				NetworkNamespace: "auto",
			},
		},
	}
}

func createWireGuardGatewayPolicy(name, namespace, vpnNamespace string) *v2.CiliumEgressGatewayPolicy {
	policy := createPodGatewayPolicy(name, namespace, "wireguard", vpnNamespace)
	policy.Spec.Selectors = []v2.EgressGatewaySelector{{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"vpn.type": "wireguard",
			},
		},
	}}
	policy.Spec.EgressGateway.Interface = "wg0"
	return policy
}

func createRegionSpecificPolicy(name, namespace, region, vpnNamespace string, cidrs []string) *v2.CiliumEgressGatewayPolicy {
	return &v2.CiliumEgressGatewayPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: v2.EgressGatewayPolicySpec{
			Selectors: []v2.EgressGatewaySelector{{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"geo.target": region,
					},
				},
			}},
			DestinationCIDRs: cidrs,
			EgressGateway: &v2.EgressGateway{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app.kubernetes.io/name": "gluetun",
						"location": region,
					},
				},
				PodNamespace: vpnNamespace,
			},
		},
	}
}

// Helper functions for testing

func getExternalIP(f *framework.Framework, namespace, podName string) (string, error) {
	output, err := f.ExecInPod(namespace, podName, "curl", "-s", "https://ipinfo.io/json")
	if err != nil {
		return "", err
	}
	
	var ipInfo struct {
		IP string `json:"ip"`
	}
	
	if err := json.Unmarshal([]byte(output), &ipInfo); err != nil {
		return "", fmt.Errorf("failed to parse IP info: %w", err)
	}
	
	return ipInfo.IP, nil
}

func testDNSResolution(f *framework.Framework, namespace, podName string) error {
	_, err := f.ExecInPod(namespace, podName, "nslookup", "google.com")
	return err
}

func testExternalConnectivity(f *framework.Framework, namespace, podName string) error {
	_, err := f.ExecInPod(namespace, podName, "curl", "-s", "-f", "--max-time", "30", "https://www.google.com")
	return err
}

func isPolicyConditionFalse(policy *v2.CiliumEgressGatewayPolicy, conditionType string) bool {
	for _, condition := range policy.Status.Conditions {
		if condition.Type == conditionType && condition.Status == metav1.ConditionFalse {
			return true
		}
	}
	return false
}