/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1alpha1 "github.com/gke-labs/kube-agents/k8s-operator/api/v1alpha1"
)

const (
	axEnabledEnvVar          = "AX_ENABLED"
	axServerAddrEnvVar       = "AX_SERVER_ADDR"
	atenetRouterAddrEnvVar   = "ATENET_ROUTER_ADDR"
	axAgentImageEnvVar       = "AX_AGENT_IMAGE"
	axAgentGatewayNameEnvVar = "AX_AGENT_GATEWAY_NAME"
	axTaskCPUEnvVar          = "AX_TASK_CPU"
	axTaskMemoryEnvVar       = "AX_TASK_MEMORY"
	axTaskModeEnvVar               = "AX_TASK_MODE"
	axSessionTTLEnvVar             = "AX_SESSION_TTL"
	axInferenceCredentialURIEnvVar = "AX_INFERENCE_CREDENTIAL_URI"

	axCredentialLabelKey   = "ax.io/credential"
	axCredentialLabelValue = "true"

	defaultAXServerAddr     = "ax-server.ax-system.svc.cluster.local:8080"
	defaultAtenetRouterAddr = "atenet-router.ate-system.svc.cluster.local:443"

	credentialProxyOIDCIssuerURLEnv               = "CREDENTIAL_PROXY_OIDC_ISSUER_URL"
	credentialProxyOIDCCAFileEnv                  = "CREDENTIAL_PROXY_OIDC_CA_FILE"
	credentialProxyOIDCRequiredSubPrefixEnv       = "CREDENTIAL_PROXY_OIDC_REQUIRED_SUB_PREFIX"
	credentialProxyOIDCUIDClaimEnv                = "CREDENTIAL_PROXY_OIDC_UID_CLAIM"
	credentialProxyTLSPortEnv                     = "CREDENTIAL_PROXY_TLS_PORT"
	credentialProxyTLSCertFileEnv                 = "CREDENTIAL_PROXY_TLS_CERT_FILE"
	credentialProxyExtraProtectedLogNamespacesEnv = "CREDENTIAL_PROXY_EXTRA_PROTECTED_LOG_NAMESPACES"
	credentialProxyAXGrantsEnforceEnv             = "CREDENTIAL_PROXY_AX_GRANTS_ENFORCE"
	credentialProxyAXGrantsSocketEnv              = "CREDENTIAL_PROXY_AX_GRANTS_SOCKET"
	a2aAXGrantsEnabledEnv                         = "A2A_AX_GRANTS_ENABLED"
	axSessionRevocationsSocketPath                = "/var/run/credential-proxy/session-revocations.sock"
	credentialProxyTLSPort                        = int32(8767)
	credentialProxyTLSPortName                    = "cred-proxy-tls"

	kubeProxyAuthModeEnv                    = "KUBE_PROXY_AUTH_MODE"
	kubeProxyJWTIssuerEnv                   = "KUBE_PROXY_JWT_ISSUER"
	kubeProxyJWTAudiencesEnv                = "KUBE_PROXY_JWT_AUDIENCES"
	kubeProxyJWTCAFileEnv                   = "KUBE_PROXY_JWT_CA_FILE"
	kubeProxyJWTRequiredSubPrefixEnv        = "KUBE_PROXY_JWT_REQUIRED_SUB_PREFIX"
	kubeProxyJWTPartitionClaimEnv           = "KUBE_PROXY_JWT_PARTITION_CLAIM"
	kubeProxyJWTUIDClaimEnv                 = "KUBE_PROXY_JWT_UID_CLAIM"
	kubeProxyJWTAllowedPartitionsEnv        = "KUBE_PROXY_JWT_ALLOWED_PARTITIONS"
	kubeProxyPartitionByCallerEnv           = "KUBE_PROXY_PARTITION_BY_CALLER"
	kubeProxyExtraProtectedLogNamespacesEnv = "KUBE_PROXY_EXTRA_PROTECTED_LOG_NAMESPACES"
	kubeProxyAXGrantNATSURLEnv              = "KUBE_PROXY_AX_GRANT_NATS_URL"
	kubeProxyAXGrantNATSTokenFileEnv        = "KUBE_PROXY_AX_GRANT_NATS_TOKEN_FILE" // #nosec G101 -- Environment variable name, not hardcoded credentials
	kubeProxyAXGrantNATSCAFileEnv           = "KUBE_PROXY_AX_GRANT_NATS_CA_FILE"
	axKubeProxyAuthMode                     = "jwt,token-review"
	axKubeProxyPartitionByCaller            = "partition"
	a2aKubeProxyBusUser                     = "kube-proxy"
	axExtraProtectedLogNamespaces           = axSystemNamespace + "," + ateSystemNamespace

	axOIDCIssuerURL            = "https://idp.ate-system.svc"
	axOIDCRequiredSubPrefix    = "actor/"
	axOIDCPartitionClaim       = `actor\.ate\.dev.atespace`
	axOIDCUIDClaim             = `actor\.ate\.dev.actorUID`
	axServiceDNSCAName         = "servicedns-ca"
	axServiceDNSCAMountPath    = "/run/servicedns-ca"
	axServiceDNSCAPath         = "trust-bundle.pem"
	axOIDCCAFile               = axServiceDNSCAMountPath + "/" + axServiceDNSCAPath
	axServiceDNSSignerName     = "servicedns.podcert.ate.dev/identity"
	axServiceDNSCertVolumeName = "servicedns-cert"
	axServiceDNSCertMountPath  = "/run/servicedns-cert"
	axServiceDNSCertBundlePath = "credential-bundle.pem"
	axServiceDNSCertFile       = axServiceDNSCertMountPath + "/" + axServiceDNSCertBundlePath
	axCanaryingLabelKey        = "podcert.ate.dev/canarying"
	axCanaryingLabelLive       = "live"
	axPodIdentityVolumeName    = "podidentity"
	axPodIdentityMountPath     = "/run/podidentity.podcert.ate.dev"
	axPodIdentityBundlePath    = "credential-bundle.pem"
	axPodIdentityCertFile      = axPodIdentityMountPath + "/" + axPodIdentityBundlePath
	axPodIdentitySignerName    = "podidentity.podcert.ate.dev/identity"
	axPodIdentityKeyType       = "ECDSAP256"
	axSystemNamespace          = "ax-system"
	axServerAppNameLabel       = "ax-server"
	ateSystemNamespace         = "ate-system"
	ateEgressAppLabel          = "atenet-egress"
	ateRouterAppLabel          = "atenet-router"
	ateIDPAppLabel             = "ate-idp-server"
	axServerPort               = int32(8080)
	ateRouterTLSPort           = int32(8443)
	ateRouterMetricsOrAltPort  = int32(8444)
	a2aBridgeExecutorAX        = "ax"
	a2aSessionExecutorEnvVar   = "A2A_SESSION_EXECUTOR"
	axDefaultAtespace          = "default"
	axDefaultAgentGatewayName  = "kube-agents-agent-gw"
	axDefaultTaskCPU           = "500m"
	axDefaultTaskMemory        = "1Gi"
	axDefaultTaskMode          = "session"
	axDefaultSessionTTL        = "24h"
	axBridgeConcurrencyValue   = "2"
	axBridgeDefaultAPIModel    = "model-default"
)

func axModeEnabled() bool {
	return os.Getenv(axEnabledEnvVar) == "true"
}

const reasonAXBackendUnavailable = "AXBackendUnavailable"

// effectiveAXEnabled returns true when the operator renders AX manifests for agent.
// Explicit spec.executionBackend values ("pods" or "agent-sandbox") override AX_ENABLED=true.
// An empty spec.executionBackend falls back to the operator AX_ENABLED setting.
func effectiveAXEnabled(agent *agentv1alpha1.PlatformAgent) bool {
	if agent != nil {
		switch strings.TrimSpace(agent.Spec.ExecutionBackend) {
		case agentv1alpha1.ExecutionBackendPods, agentv1alpha1.ExecutionBackendAgentSandbox:
			return false
		case agentv1alpha1.ExecutionBackendAX:
			return axModeEnabled()
		}
	}
	return axModeEnabled()
}

// validateAXBackend returns an error when agent requests the "ax" execution
// backend on an operator running without AX_ENABLED=true.
func validateAXBackend(agent *agentv1alpha1.PlatformAgent) error {
	if agent != nil && strings.TrimSpace(agent.Spec.ExecutionBackend) == agentv1alpha1.ExecutionBackendAX && !axModeEnabled() {
		return fmt.Errorf("spec.executionBackend %q requires operator %s=true", agentv1alpha1.ExecutionBackendAX, axEnabledEnvVar)
	}
	return nil
}

func axAtespaceFor(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.Atespace); v != "" {
			return v
		}
	}
	return axDefaultAtespace
}

func axServerAddr() string {
	if v := strings.TrimSpace(os.Getenv(axServerAddrEnvVar)); v != "" {
		return v
	}
	return defaultAXServerAddr
}

func atenetRouterAddr() string {
	if v := strings.TrimSpace(os.Getenv(atenetRouterAddrEnvVar)); v != "" {
		return v
	}
	return defaultAtenetRouterAddr
}

func axAgentGatewayName() string {
	if v := strings.TrimSpace(os.Getenv(axAgentGatewayNameEnvVar)); v != "" {
		return v
	}
	return axDefaultAgentGatewayName
}

func axAgentGatewayNameFor(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.AgentGatewayName); v != "" {
			return v
		}
	}
	return axAgentGatewayName()
}

func axTaskCPU() string {
	if v := strings.TrimSpace(os.Getenv(axTaskCPUEnvVar)); v != "" {
		return v
	}
	return axDefaultTaskCPU
}

func axTaskCPUFor(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.TaskCPU); v != "" {
			return v
		}
	}
	return axTaskCPU()
}

func axTaskMemory() string {
	if v := strings.TrimSpace(os.Getenv(axTaskMemoryEnvVar)); v != "" {
		return v
	}
	return axDefaultTaskMemory
}

func axTaskMemoryFor(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.TaskMemory); v != "" {
			return v
		}
	}
	return axTaskMemory()
}

func axTaskMode() string {
	if v := strings.TrimSpace(os.Getenv(axTaskModeEnvVar)); v != "" {
		return v
	}
	return axDefaultTaskMode
}

func axTaskModeFor(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.TaskMode); v != "" {
			return v
		}
	}
	return axTaskMode()
}

func axSessionTTL() string {
	if v := strings.TrimSpace(os.Getenv(axSessionTTLEnvVar)); v != "" {
		return v
	}
	return axDefaultSessionTTL
}

func axSessionTTLFor(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.SessionTTL); v != "" {
			return v
		}
	}
	return axSessionTTL()
}

func resolveAXAgentImage(agentImage string) string {
	if v := strings.TrimSpace(os.Getenv(axAgentImageEnvVar)); v != "" {
		return v
	}
	return deriveImageFromOperator(agentImage, "ax-kube-agent")
}

// axInferenceCredentialURI returns the ate-secret URI for AX inference key injection.
// Setting spec.ax.inferenceCredentialURI or AX_INFERENCE_CREDENTIAL_URI to "off" or "none" disables injection.
func axInferenceCredentialURI(agent *agentv1alpha1.PlatformAgent) string {
	if agent != nil && agent.Spec.AX != nil {
		if v := strings.TrimSpace(agent.Spec.AX.InferenceCredentialURI); v != "" {
			if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") {
				return ""
			}
			return v
		}
	}
	if v := strings.TrimSpace(os.Getenv(axInferenceCredentialURIEnvVar)); v != "" {
		if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") {
			return ""
		}
		return v
	}
	return fmt.Sprintf("ate-secret://k8s.io/%s/%s/%s-inference-key-%s/%s",
		axAtespaceFor(agent), agent.Namespace, agent.Name, inferenceKeyClassAgent, inferenceKeyDataKey)
}

func a2aSandboxBrokerName(agent *agentv1alpha1.PlatformAgent) string {
	return agent.Name + "-a2a-sandbox-broker"
}

func axKubeProxyServiceURL(agent *agentv1alpha1.PlatformAgent) string {
	return fmt.Sprintf("https://%s.%s.svc:%d",
		kubeProxyName(agent), agent.Namespace, kubeProxyPort)
}

func a2aCalloutReplicas() int32 {
	return a2aCalloutReplicasFor(nil)
}

func a2aCalloutReplicasFor(agent *agentv1alpha1.PlatformAgent) int32 {
	if effectiveAXEnabled(agent) {
		return 1
	}
	return 2
}

func a2aVerifierReplicas() int32 {
	return a2aVerifierReplicasFor(nil)
}

func a2aVerifierReplicasFor(agent *agentv1alpha1.PlatformAgent) int32 {
	if effectiveAXEnabled(agent) {
		return 1
	}
	return 2
}

func buildServiceDNSClusterTrustBundleVolume() corev1.Volume {
	return corev1.Volume{
		Name: axServiceDNSCAName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: ptr.To(int32(0444)),
				Sources: []corev1.VolumeProjection{{
					ClusterTrustBundle: &corev1.ClusterTrustBundleProjection{
						SignerName: ptr.To(axServiceDNSSignerName),
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{axCanaryingLabelKey: axCanaryingLabelLive},
						},
						Path: axServiceDNSCAPath,
					},
				}},
			},
		},
	}
}

func buildServiceDNSCertificateVolume() corev1.Volume {
	return corev1.Volume{
		Name: axServiceDNSCertVolumeName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: ptr.To(int32(0444)),
				Sources: []corev1.VolumeProjection{{
					PodCertificate: &corev1.PodCertificateProjection{
						SignerName:           axServiceDNSSignerName,
						KeyType:              axPodIdentityKeyType,
						CredentialBundlePath: axServiceDNSCertBundlePath,
					},
				}},
			},
		},
	}
}

func buildPodIdentityCertificateVolume() corev1.Volume {
	return corev1.Volume{
		Name: axPodIdentityVolumeName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: ptr.To(int32(0444)),
				Sources: []corev1.VolumeProjection{{
					PodCertificate: &corev1.PodCertificateProjection{
						SignerName:           axPodIdentitySignerName,
						KeyType:              axPodIdentityKeyType,
						CredentialBundlePath: axPodIdentityBundlePath,
					},
				}},
			},
		},
	}
}

// deleteStaleAXSandboxBroker removes legacy sandbox broker objects in AX mode.
func (r *PlatformAgentReconciler) deleteStaleAXSandboxBroker(ctx context.Context, agent *agentv1alpha1.PlatformAgent) error {
	meta := metav1.ObjectMeta{Name: a2aSandboxBrokerName(agent), Namespace: agent.Namespace}
	for _, obj := range []client.Object{
		&corev1.Service{ObjectMeta: meta},
		&networkingv1.NetworkPolicy{ObjectMeta: meta},
	} {
		if err := client.IgnoreNotFound(r.Delete(ctx, obj)); err != nil {
			return fmt.Errorf("delete stale AX sandbox broker %T %s/%s: %w", obj, meta.Namespace, meta.Name, err)
		}
	}
	return nil
}

func buildAXGatewayBridgeContainer(agent *agentv1alpha1.PlatformAgent) corev1.Container {
	agentImage := resolveAgentImage(agent.Spec.Deployment, defaultPlatformAgentImage())
	envVars := []corev1.EnvVar{
		{Name: a2aBridgeNATSURLEnvVar, Value: a2aNATSClientURL(agent)},
		a2aNATSCAFileEnvVar(),
		{Name: a2aBridgeNATSUserEnvVar, Value: a2aBridgeUser},
		{Name: a2aBridgeNATSPasswordEnvVar, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: a2aCredsSecretName(agent)},
			Key:                  a2aBridgePasswordKey,
		}}},
		{Name: a2aBridgeConcurrencyEnvVar, Value: axBridgeConcurrencyValue},
		{Name: a2aBridgeDurablePrecreatedEnvVar, Value: "true"},
		{Name: a2aBridgeExecutorEnvVar, Value: a2aBridgeExecutorAX},
		{Name: "BRIDGE_API_MODEL", Value: axBridgeDefaultAPIModel},
		{Name: axServerAddrEnvVar, Value: axServerAddr()},
		{Name: atenetRouterAddrEnvVar, Value: atenetRouterAddr()},
		{Name: "AX_ATESPACE", Value: axAtespaceFor(agent)},
		{Name: "AX_DEFAULT_TASK", Value: agent.Name},
		{Name: axTaskModeEnvVar, Value: axTaskModeFor(agent)},
		{Name: axSessionTTLEnvVar, Value: axSessionTTLFor(agent)},
		{Name: axInferenceCredentialURIEnvVar, Value: axInferenceCredentialURI(agent)},
		{Name: "PLATFORM_AGENT_NAME", Value: agent.Name},
		{Name: axAgentGatewayNameEnvVar, Value: axAgentGatewayNameFor(agent)},
		{Name: axAgentImageEnvVar, Value: resolveAXAgentImage(agentImage)},
		{Name: axTaskCPUEnvVar, Value: axTaskCPUFor(agent)},
		{Name: axTaskMemoryEnvVar, Value: axTaskMemoryFor(agent)},
		{Name: "AX_OIDC_ISSUER_URL", Value: axOIDCIssuerURL},
		{Name: "AX_OIDC_CA_FILE", Value: axOIDCCAFile},
		{Name: "ATENET_CERT_FILE", Value: axPodIdentityCertFile},
		{Name: "ATENET_CA_FILE", Value: axOIDCCAFile},
		{Name: "BRIDGE_ACTIVITY_LISTEN", Value: "off"},
		{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
			FieldPath: "metadata.namespace",
		}}},
		{Name: a2aCapabilityRequiredEnvVar, Value: a2aCapabilityRequired()},
	}
	if h := agent.Spec.Harness; h != nil {
		if v := strings.TrimSpace(h.ProjectID); v != "" {
			envVars = append(envVars, corev1.EnvVar{Name: "GKE_PROJECT_ID", Value: v})
		}
		if v := strings.TrimSpace(h.ClusterName); v != "" {
			envVars = append(envVars, corev1.EnvVar{Name: "GKE_CLUSTER_NAME", Value: v})
		}
		if v := strings.TrimSpace(h.Location); v != "" {
			envVars = append(envVars, corev1.EnvVar{Name: "GKE_LOCATION", Value: v})
		}
	}
	if integration := agent.Spec.Integration; integration != nil {
		if resolved, err := integration.ResolveGit(); err == nil {
			if org := strings.TrimSpace(resolved.PrimaryNamespace(agentv1alpha1.GitProviderGitHub)); org != "" {
				envVars = append(envVars, corev1.EnvVar{Name: "GITHUB_ORG", Value: org})
			}
		}
	}
	return corev1.Container{
		Name:            a2aBridgeContainerName,
		Image:           a2aBridgeImage(agentImage),
		Command:         []string{"/usr/local/bin/hermes-bridge"},
		WorkingDir:      "/",
		Resources:       a2aRenderedBridgeDefaultResources(),
		SecurityContext: hardenedSecurityContext(),
		Env:             envVars,
		VolumeMounts: []corev1.VolumeMount{
			a2aNATSCABundleMount(),
			{Name: axServiceDNSCAName, MountPath: axServiceDNSCAMountPath, ReadOnly: true},
			{Name: axPodIdentityVolumeName, MountPath: axPodIdentityMountPath, ReadOnly: true},
		},
	}
}

// configureAXGatewaySessionContainer wires AX session executor settings and
// Substrate mTLS mounts onto the gateway container in AX mode.
func configureAXGatewaySessionContainer(agent *agentv1alpha1.PlatformAgent, c *corev1.Container) {
	agentImage := resolveAgentImage(agent.Spec.Deployment, defaultPlatformAgentImage())
	c.Env = append(c.Env,
		corev1.EnvVar{Name: a2aSessionExecutorEnvVar, Value: a2aBridgeExecutorAX},
		corev1.EnvVar{Name: axServerAddrEnvVar, Value: axServerAddr()},
		corev1.EnvVar{Name: atenetRouterAddrEnvVar, Value: atenetRouterAddr()},
		corev1.EnvVar{Name: "AX_ATESPACE", Value: axAtespaceFor(agent)},
		corev1.EnvVar{Name: axAgentImageEnvVar, Value: resolveAXAgentImage(agentImage)},
		corev1.EnvVar{Name: axAgentGatewayNameEnvVar, Value: axAgentGatewayNameFor(agent)},
		corev1.EnvVar{Name: axTaskCPUEnvVar, Value: axTaskCPUFor(agent)},
		corev1.EnvVar{Name: axTaskMemoryEnvVar, Value: axTaskMemoryFor(agent)},
		corev1.EnvVar{Name: axSessionTTLEnvVar, Value: axSessionTTLFor(agent)},
		corev1.EnvVar{Name: axInferenceCredentialURIEnvVar, Value: axInferenceCredentialURI(agent)},
		corev1.EnvVar{Name: "PLATFORM_AGENT_NAME", Value: agent.Name},
		corev1.EnvVar{Name: "ATENET_CERT_FILE", Value: axPodIdentityCertFile},
		corev1.EnvVar{Name: "ATENET_CA_FILE", Value: axOIDCCAFile},
		corev1.EnvVar{Name: "GOOGLE_GEMINI_BASE_URL", Value: fmt.Sprintf("http://%s.%s.svc.cluster.local", inferenceGatewayServiceName, agent.Namespace)},
		corev1.EnvVar{Name: "KUBE_PROXY_URL", Value: axKubeProxyServiceURL(agent)},
		corev1.EnvVar{Name: "CREDENTIAL_PROXY_URL", Value: fmt.Sprintf("https://%s-credential-proxy.%s.svc:%d", agent.Name, agent.Namespace, credentialProxyTLSPort)},
	)
	c.VolumeMounts = append(c.VolumeMounts,
		corev1.VolumeMount{Name: axServiceDNSCAName, MountPath: axServiceDNSCAMountPath, ReadOnly: true},
		corev1.VolumeMount{Name: axPodIdentityVolumeName, MountPath: axPodIdentityMountPath, ReadOnly: true},
	)
}

// axGatewayEgressRules allows the A2A gateway pod to reach ax-server,
// atenet-router, ate-idp-server, and the inference gateway in AX mode.
func axGatewayEgressRules(agent *agentv1alpha1.PlatformAgent) []networkingv1.NetworkPolicyEgressRule {
	ns := "kubeagents-system"
	if agent != nil && agent.Namespace != "" {
		ns = agent.Namespace
	}
	return []networkingv1.NetworkPolicyEgressRule{
		{
			Ports: []networkingv1.NetworkPolicyPort{tcpPort(axServerPort)},
			To: []networkingv1.NetworkPolicyPeer{
				namespacedPodPeer(axSystemNamespace, map[string]string{
					"app.kubernetes.io/name": axServerAppNameLabel,
				}),
			},
		},
		{
			Ports: []networkingv1.NetworkPolicyPort{
				tcpPort(apiServerHTTPSPort),
				tcpPort(ateRouterTLSPort),
				tcpPort(ateRouterMetricsOrAltPort),
			},
			To: []networkingv1.NetworkPolicyPeer{
				namespacedPodPeer(ateSystemNamespace, map[string]string{"app": ateRouterAppLabel}),
				namespacedPodPeer(ateSystemNamespace, map[string]string{"app": ateIDPAppLabel}),
			},
		},
		{
			Ports: []networkingv1.NetworkPolicyPort{
				tcpPort(a2aLiteLLMServicePort),
				tcpPort(a2aLiteLLMUpstreamPort),
				tcpPort(a2aLiteLLMContainerPort),
			},
			To: []networkingv1.NetworkPolicyPeer{
				namespacedPodPeer(ns, map[string]string{"app": "litellm"}),
			},
		},
	}
}
