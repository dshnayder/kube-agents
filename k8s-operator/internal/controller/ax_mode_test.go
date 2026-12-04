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
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentv1alpha1 "github.com/gke-labs/kube-agents/k8s-operator/api/v1alpha1"
)

func TestAXModeHelpers(t *testing.T) {
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
		Spec: agentv1alpha1.PlatformAgentSpec{
			Harness: &agentv1alpha1.HarnessSpec{
				ProjectID:   "demo-proj",
				ClusterName: "kage-management",
				Location:    "us-central1",
			},
			Integration: &agentv1alpha1.PlatformAgentIntegrationSpec{
				IntegrationSpec: agentv1alpha1.IntegrationSpec{
					GitHub: &agentv1alpha1.GitHubSpec{
						Org: "demo-org",
					},
				},
			},
		},
	}

	if axModeEnabled() {
		t.Fatal("expected axModeEnabled() to be false by default")
	}
	wantKubeProxyURL := "https://platform-agent-kube-proxy.kubeagents-system.svc.cluster.local:8443"
	if got := kubeProxyServiceURL(agent); got != wantKubeProxyURL {
		t.Fatalf("kubeProxyServiceURL(default) = %q, want %q", got, wantKubeProxyURL)
	}
	if got := a2aCalloutReplicas(); got != 2 {
		t.Fatalf("a2aCalloutReplicas(default) = %d, want 2", got)
	}
	if got := a2aVerifierReplicas(); got != 2 {
		t.Fatalf("a2aVerifierReplicas(default) = %d, want 2", got)
	}

	t.Setenv("AX_ENABLED", "true")
	if !axModeEnabled() {
		t.Fatal("expected axModeEnabled() to be true when AX_ENABLED=true")
	}
	if got := kubeProxyServiceURL(agent); got != wantKubeProxyURL {
		t.Fatalf("kubeProxyServiceURL(AX) = %q, want %q", got, wantKubeProxyURL)
	}
	if got := kubeProxyURL(agent); got != wantKubeProxyURL {
		t.Fatalf("kubeProxyURL(AX) = %q, want %q", got, wantKubeProxyURL)
	}
	if got := axServerAddr(); got != "ax-server.ax-system.svc.cluster.local:8080" {
		t.Fatalf("axServerAddr(default) = %q", got)
	}
	t.Setenv("AX_SERVER_ADDR", "custom-ax.ax-system.svc:9090")
	if got := axServerAddr(); got != "custom-ax.ax-system.svc:9090" {
		t.Fatalf("axServerAddr(custom) = %q", got)
	}
	if got := atenetRouterAddr(); got != "atenet-router.ate-system.svc.cluster.local:443" {
		t.Fatalf("atenetRouterAddr(default) = %q", got)
	}
	t.Setenv("ATENET_ROUTER_ADDR", "custom-router.ate-system.svc:8443")
	if got := atenetRouterAddr(); got != "custom-router.ate-system.svc:8443" {
		t.Fatalf("atenetRouterAddr(custom) = %q", got)
	}
	if got := a2aCalloutReplicas(); got != 1 {
		t.Fatalf("a2aCalloutReplicas(AX) = %d, want 1", got)
	}
	if got := a2aVerifierReplicas(); got != 1 {
		t.Fatalf("a2aVerifierReplicas(AX) = %d, want 1", got)
	}
}

func TestAXModeKeepsKubeProxyAndDeletesLegacyGatewayAndShell(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	ctx := context.Background()
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
		Spec: agentv1alpha1.PlatformAgentSpec{
			Security: &agentv1alpha1.SecuritySpec{EgressPolicy: "Allowlist"},
		},
	}

	legacy := []client.Object{
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: shellSandboxName(agent), Namespace: agent.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: shellSandboxName(agent), Namespace: agent.Namespace}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: shellSandboxName(agent), Namespace: agent.Namespace}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agent.Name + "-gateway", Namespace: agent.Namespace}},
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: agent.Name + "-gateway", Namespace: agent.Namespace}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: agent.Name + "-data", Namespace: agent.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: agent.Name, Namespace: agent.Namespace}},
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: agent.Name, Namespace: agent.Namespace}},
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: agent.Name + "-gateway-pdb", Namespace: agent.Namespace}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: agent.Name + "-gateway-netpol", Namespace: agent.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: a2aSandboxBrokerName(agent), Namespace: agent.Namespace}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: a2aSandboxBrokerName(agent), Namespace: agent.Namespace}},
	}

	scheme := setupScheme()
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(append([]client.Object{agent}, legacy...)...).
		WithStatusSubresource(agent).
		WithInterceptorFuncs(fakeServerSideApplyInterceptors()).
		Build()
	r := &PlatformAgentReconciler{Client: cl, APIReader: cl, Scheme: scheme}

	if err := r.reconcilePVC(ctx, agent); err != nil {
		t.Fatalf("reconcilePVC: %v", err)
	}
	if _, err := r.reconcileKubeProxy(ctx, agent, "", true, credentialProxyProfileRead{}); err != nil {
		t.Fatalf("reconcileKubeProxy: %v", err)
	}
	if err := r.reconcileShellSandbox(ctx, agent, "settings-hash"); err != nil {
		t.Fatalf("reconcileShellSandbox: %v", err)
	}
	if err := r.reconcileWorkload(ctx, agent, "cfg", "fb", "set", "pol", nil, "", true); err != nil {
		t.Fatalf("reconcileWorkload: %v", err)
	}
	if err := r.reconcileService(ctx, agent); err != nil {
		t.Fatalf("reconcileService: %v", err)
	}
	if err := r.reconcilePodDisruptionBudget(ctx, agent); err != nil {
		t.Fatalf("reconcilePodDisruptionBudget: %v", err)
	}
	if err := r.reconcileNetworkPolicy(ctx, agent, netpolProfile{Generated: true}, "", true); err != nil {
		t.Fatalf("reconcileNetworkPolicy: %v", err)
	}
	if err := r.reconcileAgentEgressPolicy(ctx, agent, nil, ""); err != nil {
		t.Fatalf("reconcileAgentEgressPolicy: %v", err)
	}
	if err := r.deleteStaleAXSandboxBroker(ctx, agent); err != nil {
		t.Fatalf("deleteStaleAXSandboxBroker: %v", err)
	}

	for _, deleted := range legacy {
		probe := deleted.DeepCopyObject().(client.Object)
		err := cl.Get(ctx, client.ObjectKeyFromObject(deleted), probe)
		if !errors.IsNotFound(err) {
			t.Errorf("expected %T %s/%s to be deleted in AX mode, got err=%v", deleted, deleted.GetNamespace(), deleted.GetName(), err)
		}
	}

	// Verify <agent>-kube-proxy Service, Deployment, PDB, and NetworkPolicy are present in kubeagents-system!
	kpDep := &appsv1.Deployment{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: kubeProxyName(agent)}, kpDep); err != nil {
		t.Fatalf("expected kube-proxy Deployment in kubeagents-system, got err=%v", err)
	}
	kpContainer := kpDep.Spec.Template.Spec.Containers[0]
	kpEnv := map[string]string{}
	for _, e := range kpContainer.Env {
		kpEnv[e.Name] = e.Value
	}
	wantKPEnv := map[string]string{
		"KUBE_PROXY_TLS_CERT_FILE":                  "/run/servicedns-cert/credential-bundle.pem",
		"KUBE_PROXY_TLS_KEY_FILE":                   "/run/servicedns-cert/credential-bundle.pem",
		"KUBE_PROXY_AUTH_MODE":                      "jwt,token-review",
		"KUBE_PROXY_JWT_ISSUER":                     "https://idp.ate-system.svc",
		"KUBE_PROXY_JWT_AUDIENCES":                  "https://platform-agent-kube-proxy.kubeagents-system.svc:8443",
		"KUBE_PROXY_JWT_CA_FILE":                    "/run/servicedns-ca/trust-bundle.pem",
		"KUBE_PROXY_JWT_REQUIRED_SUB_PREFIX":        "actor/",
		"KUBE_PROXY_JWT_PARTITION_CLAIM":            `actor\.ate\.dev.atespace`,
		"KUBE_PROXY_JWT_UID_CLAIM":                  `actor\.ate\.dev.actorUID`,
		"KUBE_PROXY_JWT_ALLOWED_PARTITIONS":         "default",
		"KUBE_PROXY_PARTITION_BY_CALLER":            "partition",
		"KUBE_PROXY_EXTRA_PROTECTED_LOG_NAMESPACES": "ax-system,ate-system",
		"KUBE_PROXY_AX_GRANT_NATS_URL":              a2aNATSClientURL(agent),
		"KUBE_PROXY_AX_GRANT_NATS_TOKEN_FILE":       a2aBusTokenPath + "/" + a2aBusTokenFile,
		"KUBE_PROXY_AX_GRANT_NATS_CA_FILE":          a2aNATSCAFile(),
	}
	for k, want := range wantKPEnv {
		if got := kpEnv[k]; got != want {
			t.Errorf("kube-proxy env %s = %q, want %q", k, got, want)
		}
	}
	var kpServiceDNSCert *corev1.PodCertificateProjection
	var kpServiceDNSCA *corev1.ClusterTrustBundleProjection
	for _, v := range kpDep.Spec.Template.Spec.Volumes {
		if v.Name == "servicedns-cert" && v.Projected != nil && len(v.Projected.Sources) == 1 {
			kpServiceDNSCert = v.Projected.Sources[0].PodCertificate
		}
		if v.Name == "servicedns-ca" && v.Projected != nil && len(v.Projected.Sources) == 1 {
			kpServiceDNSCA = v.Projected.Sources[0].ClusterTrustBundle
		}
		if v.Name == kubeProxyTLSVolumeName {
			t.Errorf("kube-proxy in AX mode must not mount static Secret volume %s", kubeProxyTLSVolumeName)
		}
	}
	if kpServiceDNSCert == nil ||
		kpServiceDNSCert.SignerName != "servicedns.podcert.ate.dev/identity" ||
		kpServiceDNSCert.KeyType != "ECDSAP256" ||
		kpServiceDNSCert.CredentialBundlePath != "credential-bundle.pem" {
		t.Errorf("kube-proxy servicedns-cert PodCertificate = %+v", kpServiceDNSCert)
	}
	if kpServiceDNSCA == nil || kpServiceDNSCA.SignerName == nil || *kpServiceDNSCA.SignerName != "servicedns.podcert.ate.dev/identity" {
		t.Errorf("kube-proxy servicedns-ca ClusterTrustBundle = %+v", kpServiceDNSCA)
	}

	kpNP := &networkingv1.NetworkPolicy{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: kubeProxyName(agent)}, kpNP); err != nil {
		t.Fatalf("expected kube-proxy NetworkPolicy, got err=%v", err)
	}
	kpAdmitsATEEgress := false
	for _, peer := range kpNP.Spec.Ingress[0].From {
		if peer.NamespaceSelector != nil &&
			peer.NamespaceSelector.MatchLabels[labelMetadataName] == "ate-system" &&
			peer.PodSelector != nil &&
			peer.PodSelector.MatchLabels["app"] == "atenet-egress" {
			kpAdmitsATEEgress = true
			break
		}
	}
	if !kpAdmitsATEEgress {
		t.Errorf("expected kube-proxy NetworkPolicy port 8443 ingress to admit ate-system/atenet-egress, got %+v", kpNP.Spec.Ingress[0].From)
	}

	// reconcileAgentEgressPolicy must be a no-op and not create <agent>-sandbox-metadata-deny.
	egressNP := &networkingv1.NetworkPolicy{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name + "-sandbox-metadata-deny"}, egressNP); !errors.IsNotFound(err) {
		t.Errorf("expected egress NetworkPolicy not to be created in AX mode, got err=%v", err)
	}

	if reason, msg := r.checkShellSandboxKeys(ctx, agent); reason != "" || msg != "" {
		t.Errorf("checkShellSandboxKeys(AX) = (%q, %q), want empty", reason, msg)
	}
}

func TestAXModeInjectsBridgeIntoA2AGateway(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	t.Setenv("AX_AGENT_IMAGE", "us-central1-docker.pkg.dev/demo/ate-images/ax-kube-agent@sha256:1111")
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
		Spec: agentv1alpha1.PlatformAgentSpec{
			Harness: &agentv1alpha1.HarnessSpec{
				ProjectID:   "demo-proj",
				ClusterName: "kage-management",
				Location:    "us-central1",
			},
			Integration: &agentv1alpha1.PlatformAgentIntegrationSpec{
				IntegrationSpec: agentv1alpha1.IntegrationSpec{
					GitHub: &agentv1alpha1.GitHubSpec{
						Org: "demo-org",
					},
				},
			},
		},
	}

	dep := buildA2AGatewayDeployment(agent)
	var bridge *corev1.Container
	for i := range dep.Spec.Template.Spec.Containers {
		if dep.Spec.Template.Spec.Containers[i].Name == a2aBridgeContainerName {
			bridge = &dep.Spec.Template.Spec.Containers[i]
			break
		}
	}
	if bridge == nil {
		t.Fatalf("expected %s container in %s Deployment", a2aBridgeContainerName, dep.Name)
	}
	if bridge.WorkingDir != "/" {
		t.Errorf("bridge.WorkingDir = %q, want /", bridge.WorkingDir)
	}
	if len(bridge.Ports) != 0 {
		t.Errorf("bridge.Ports = %+v, want empty", bridge.Ports)
	}

	envByName := map[string]corev1.EnvVar{}
	for _, e := range bridge.Env {
		envByName[e.Name] = e
	}
	wantValues := map[string]string{
		"NATS_URL":                  a2aNATSClientURL(agent),
		"NATS_USER":                 "bridge",
		"BRIDGE_CONCURRENCY":        "2",
		"BRIDGE_DURABLE_PRECREATED": "true",
		"BRIDGE_EXECUTOR":           "ax",
		"BRIDGE_API_MODEL":          "model-default",
		"AX_SERVER_ADDR":            "ax-server.ax-system.svc.cluster.local:8080",
		"ATENET_ROUTER_ADDR":        "atenet-router.ate-system.svc.cluster.local:443",
		"AX_ATESPACE":               "default",
		"AX_DEFAULT_TASK":           "platform-agent",
		"AX_TASK_MODE":                "session",
		"AX_SESSION_TTL":              "24h",
		"AX_INFERENCE_CREDENTIAL_URI": "ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key",
		"PLATFORM_AGENT_NAME":         "platform-agent",
		"AX_AGENT_GATEWAY_NAME":     "kube-agents-agent-gw",
		"AX_AGENT_IMAGE":            "us-central1-docker.pkg.dev/demo/ate-images/ax-kube-agent@sha256:1111",
		"AX_TASK_CPU":               "500m",
		"AX_TASK_MEMORY":            "1Gi",
		"AX_OIDC_ISSUER_URL":        "https://idp.ate-system.svc",
		"AX_OIDC_CA_FILE":           "/run/servicedns-ca/trust-bundle.pem",
		"ATENET_CERT_FILE":          "/run/podidentity.podcert.ate.dev/credential-bundle.pem",
		"ATENET_CA_FILE":            "/run/servicedns-ca/trust-bundle.pem",
		"BRIDGE_ACTIVITY_LISTEN":    "off",
		"A2A_CAPABILITY_REQUIRED":   a2aCapabilityRequired(),
		"GKE_PROJECT_ID":            "demo-proj",
		"GKE_CLUSTER_NAME":          "kage-management",
		"GKE_LOCATION":              "us-central1",
		"GITHUB_ORG":                "demo-org",
	}
	for k, want := range wantValues {
		if got := envByName[k].Value; got != want {
			t.Errorf("bridge env %s = %q, want %q", k, got, want)
		}
	}
	for _, removed := range []string{
		"BRIDGE_API_URL",
		"API_SERVER_KEY",
		"AX_SANDBOX_IMAGE",
		"AX_SANDBOX_GATEWAY_NAME",
		"AX_SANDBOX_BROKER_LISTEN",
		"AX_SANDBOX_BROKER_TLS_CERT_FILE",
		"AX_SANDBOX_BROKER_TLS_KEY_FILE",
		"AX_SANDBOX_BROKER_URL",
	} {
		if _, present := envByName[removed]; present {
			t.Errorf("bridge env %s must not be set in AX mode", removed)
		}
	}
	pw := envByName["NATS_PASSWORD"]
	if pw.ValueFrom == nil || pw.ValueFrom.SecretKeyRef == nil ||
		pw.ValueFrom.SecretKeyRef.Name != a2aCredsSecretName(agent) ||
		pw.ValueFrom.SecretKeyRef.Key != a2aBridgePasswordKey {
		t.Errorf("bridge NATS_PASSWORD = %+v, want secret %s/%s", pw, a2aCredsSecretName(agent), a2aBridgePasswordKey)
	}
	podNS := envByName["POD_NAMESPACE"]
	if podNS.ValueFrom == nil || podNS.ValueFrom.FieldRef == nil || podNS.ValueFrom.FieldRef.FieldPath != "metadata.namespace" {
		t.Errorf("bridge POD_NAMESPACE = %+v, want downward API metadata.namespace", podNS)
	}

	wantMounts := []corev1.VolumeMount{
		a2aNATSCABundleMount(),
		{Name: "servicedns-ca", MountPath: "/run/servicedns-ca", ReadOnly: true},
		{Name: "podidentity", MountPath: "/run/podidentity.podcert.ate.dev", ReadOnly: true},
	}
	if !reflect.DeepEqual(bridge.VolumeMounts, wantMounts) {
		t.Errorf("bridge.VolumeMounts = %+v, want %+v", bridge.VolumeMounts, wantMounts)
	}

	var ctb *corev1.ClusterTrustBundleProjection
	var podCert *corev1.PodCertificateProjection
	var podCertMode *int32
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == "servicedns-ca" && v.Projected != nil && len(v.Projected.Sources) == 1 {
			ctb = v.Projected.Sources[0].ClusterTrustBundle
		}
		if v.Name == "podidentity" && v.Projected != nil && len(v.Projected.Sources) == 1 {
			podCertMode = v.Projected.DefaultMode
			podCert = v.Projected.Sources[0].PodCertificate
		}
	}
	if ctb == nil {
		t.Fatalf("expected projected ClusterTrustBundle volume servicedns-ca on %s, got %+v", dep.Name, dep.Spec.Template.Spec.Volumes)
	}
	if ctb.SignerName == nil || *ctb.SignerName != "servicedns.podcert.ate.dev/identity" || ctb.Path != "trust-bundle.pem" {
		t.Errorf("gateway servicedns-ca ClusterTrustBundle = %+v", ctb)
	}
	if podCert == nil {
		t.Fatalf("expected projected PodCertificate volume podidentity on %s, got %+v", dep.Name, dep.Spec.Template.Spec.Volumes)
	}
	if podCertMode == nil || *podCertMode != int32(0444) {
		t.Errorf("podidentity DefaultMode = %v, want 0444", podCertMode)
	}
	if podCert.SignerName != "podidentity.podcert.ate.dev/identity" ||
		podCert.KeyType != "ECDSAP256" ||
		podCert.CredentialBundlePath != "credential-bundle.pem" {
		t.Errorf("podidentity PodCertificate = %+v", podCert)
	}

	// Verify operator env overrides for AX_TASK_MODE and AX_SESSION_TTL propagate to the bridge container.
	t.Setenv("AX_TASK_MODE", "ephemeral")
	t.Setenv("AX_SESSION_TTL", "2h")
	overrideDep := buildA2AGatewayDeployment(agent)
	var overrideBridge *corev1.Container
	for i := range overrideDep.Spec.Template.Spec.Containers {
		if overrideDep.Spec.Template.Spec.Containers[i].Name == a2aBridgeContainerName {
			overrideBridge = &overrideDep.Spec.Template.Spec.Containers[i]
			break
		}
	}
	if overrideBridge == nil {
		t.Fatalf("expected %s container in override Deployment", a2aBridgeContainerName)
	}
	overrideEnv := map[string]string{}
	for _, e := range overrideBridge.Env {
		overrideEnv[e.Name] = e.Value
	}
	if got := overrideEnv["AX_TASK_MODE"]; got != "ephemeral" {
		t.Errorf("override bridge env AX_TASK_MODE = %q, want ephemeral", got)
	}
	if got := overrideEnv["AX_SESSION_TTL"]; got != "2h" {
		t.Errorf("override bridge env AX_SESSION_TTL = %q, want 2h", got)
	}
}

func TestAXModeCredentialProxyOIDCAndNetworkPolicy(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
		Spec: agentv1alpha1.PlatformAgentSpec{
			Harness: &agentv1alpha1.HarnessSpec{
				ProjectID:   "demo-proj",
				ClusterName: "kage-management",
				Location:    "us-central1",
			},
			Integration: &agentv1alpha1.PlatformAgentIntegrationSpec{
				IntegrationSpec: agentv1alpha1.IntegrationSpec{
					GitHub: &agentv1alpha1.GitHubSpec{
						Org: "demo-org",
					},
				},
			},
		},
	}

	dep := buildCredentialProxyDeployment(agent, "policy-hash")
	container := dep.Spec.Template.Spec.Containers[0]

	envByName := map[string]string{}
	for _, e := range container.Env {
		envByName[e.Name] = e.Value
	}
	if got := envByName["CREDENTIAL_PROXY_OIDC_ISSUER_URL"]; got != "https://idp.ate-system.svc" {
		t.Errorf("CREDENTIAL_PROXY_OIDC_ISSUER_URL = %q, want https://idp.ate-system.svc", got)
	}
	if got := envByName["CREDENTIAL_PROXY_OIDC_CA_FILE"]; got != "/run/servicedns-ca/trust-bundle.pem" {
		t.Errorf("CREDENTIAL_PROXY_OIDC_CA_FILE = %q, want /run/servicedns-ca/trust-bundle.pem", got)
	}
	if got := envByName["CREDENTIAL_PROXY_OIDC_REQUIRED_SUB_PREFIX"]; got != "actor/" {
		t.Errorf("CREDENTIAL_PROXY_OIDC_REQUIRED_SUB_PREFIX = %q, want actor/", got)
	}
	if got := envByName["CREDENTIAL_PROXY_OIDC_UID_CLAIM"]; got != `actor\.ate\.dev.actorUID` {
		t.Errorf("CREDENTIAL_PROXY_OIDC_UID_CLAIM = %q, want %q", got, `actor\.ate\.dev.actorUID`)
	}
	if got := envByName["CREDENTIAL_PROXY_TLS_PORT"]; got != "8767" {
		t.Errorf("CREDENTIAL_PROXY_TLS_PORT = %q, want 8767", got)
	}
	if got := envByName["CREDENTIAL_PROXY_TLS_CERT_FILE"]; got != "/run/servicedns-cert/credential-bundle.pem" {
		t.Errorf("CREDENTIAL_PROXY_TLS_CERT_FILE = %q, want /run/servicedns-cert/credential-bundle.pem", got)
	}
	if got := envByName["CREDENTIAL_PROXY_EXTRA_PROTECTED_LOG_NAMESPACES"]; got != "ax-system,ate-system" {
		t.Errorf("CREDENTIAL_PROXY_EXTRA_PROTECTED_LOG_NAMESPACES = %q, want ax-system,ate-system", got)
	}
	if got := envByName["CREDENTIAL_PROXY_AX_GRANTS_ENFORCE"]; got != "true" {
		t.Errorf("CREDENTIAL_PROXY_AX_GRANTS_ENFORCE = %q, want true", got)
	}
	if got := envByName["CREDENTIAL_PROXY_AX_GRANTS_SOCKET"]; got != "/var/run/credential-proxy/session-revocations.sock" {
		t.Errorf("CREDENTIAL_PROXY_AX_GRANTS_SOCKET = %q, want /var/run/credential-proxy/session-revocations.sock", got)
	}
	if got := envByName["A2A_AX_GRANTS_ENABLED"]; got != "true" {
		t.Errorf("A2A_AX_GRANTS_ENABLED = %q, want true", got)
	}
	if got := envByName["A2A_SESSION_REVOCATIONS"]; got != "1" {
		t.Errorf("A2A_SESSION_REVOCATIONS = %q, want 1", got)
	}
	if got := envByName["NATS_URL"]; got != a2aNATSClientURL(agent) {
		t.Errorf("NATS_URL = %q, want %q", got, a2aNATSClientURL(agent))
	}
	if got := envByName["NATS_CA_FILE"]; got != a2aNATSCAFile() {
		t.Errorf("NATS_CA_FILE = %q, want %q", got, a2aNATSCAFile())
	}

	foundMount := false
	for _, m := range container.VolumeMounts {
		if m.Name == "servicedns-ca" && m.MountPath == "/run/servicedns-ca" && m.ReadOnly {
			foundMount = true
			break
		}
	}
	if !foundMount {
		t.Errorf("expected read-only servicedns-ca mount at /run/servicedns-ca on %s, got %+v", container.Name, container.VolumeMounts)
	}

	var ctb *corev1.ClusterTrustBundleProjection
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == "servicedns-ca" && v.Projected != nil && len(v.Projected.Sources) == 1 {
			ctb = v.Projected.Sources[0].ClusterTrustBundle
			break
		}
	}
	if ctb == nil {
		t.Fatalf("expected projected ClusterTrustBundle volume servicedns-ca, got %+v", dep.Spec.Template.Spec.Volumes)
	}
	if ctb.SignerName == nil || *ctb.SignerName != "servicedns.podcert.ate.dev/identity" || ctb.Path != "trust-bundle.pem" {
		t.Errorf("ClusterTrustBundle = %+v", ctb)
	}
	if ctb.LabelSelector == nil || ctb.LabelSelector.MatchLabels["podcert.ate.dev/canarying"] != "live" {
		t.Errorf("ClusterTrustBundle.LabelSelector = %+v", ctb.LabelSelector)
	}

	np := buildCredentialProxyNetworkPolicy(agent)
	admitsATEEgress := false
	for _, peer := range np.Spec.Ingress[0].From {
		if peer.NamespaceSelector != nil &&
			peer.NamespaceSelector.MatchLabels[labelMetadataName] == "ate-system" &&
			peer.PodSelector != nil &&
			peer.PodSelector.MatchLabels["app"] == "atenet-egress" {
			admitsATEEgress = true
			break
		}
	}
	if !admitsATEEgress {
		t.Errorf("expected credential-proxy NetworkPolicy port 8080 ingress to admit ate-system/atenet-egress, got %+v", np.Spec.Ingress[0].From)
	}
}

func TestAXModeReadinessTransitionsReadyAndScansKubeProxyPods(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	agent := splitReadinessAgent()

	a2aGw := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: a2aGatewayName(agent), Namespace: agent.Namespace},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
	}
	phase, msg := settleStatus(t, agent, append(a2aStackUp(agent), credentialBroker(agent, 1), a2aGw)...)
	if phase != "Ready" {
		t.Fatalf("updateStatusReady(AX) phase = %q (msg = %q), want Ready", phase, msg)
	}
	if agent.Status.DeploymentStatus.Name != a2aGatewayName(agent) || agent.Status.DeploymentStatus.ReadyReplicas != 1 {
		t.Errorf("agent.Status.DeploymentStatus = %+v, want %s with 1 ready replica", agent.Status.DeploymentStatus, a2aGatewayName(agent))
	}

	// Verify getDeploymentStatusDetails includes kubeProxySelector(agent) in AX mode.
	kpPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kubeProxyName(agent) + "-abc12",
			Namespace: agent.Namespace,
			Labels:    kubeProxySelector(agent),
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "kube-proxy",
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "Back-off pulling image",
					},
				},
			}},
		},
	}
	scheme := setupScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(agent, kpPod).Build()
	r := &PlatformAgentReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	gotPhase, gotReason, gotMsg := r.getDeploymentStatusDetails(context.Background(), agent, true)
	if gotPhase != degradedPhase || gotReason != "ImagePullBackOff" || !strings.Contains(gotMsg, kpPod.Name) {
		t.Fatalf("getDeploymentStatusDetails(kube-proxy ImagePullBackOff) = (%q, %q, %q), want Degraded/ImagePullBackOff", gotPhase, gotReason, gotMsg)
	}
}

func TestAXModeGatewayEgressPolicyAllowsAXAndATE(t *testing.T) {
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
		Spec: agentv1alpha1.PlatformAgentSpec{
			Harness: &agentv1alpha1.HarnessSpec{
				ProjectID:   "demo-proj",
				ClusterName: "kage-management",
				Location:    "us-central1",
			},
			Integration: &agentv1alpha1.PlatformAgentIntegrationSpec{
				IntegrationSpec: agentv1alpha1.IntegrationSpec{
					GitHub: &agentv1alpha1.GitHubSpec{
						Org: "demo-org",
					},
				},
			},
		},
	}

	hasNS := func(np *networkingv1.NetworkPolicy, ns, key, val string) bool {
		for _, rule := range np.Spec.Egress {
			for _, peer := range rule.To {
				if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[labelMetadataName] == ns &&
					peer.PodSelector != nil && peer.PodSelector.MatchLabels[key] == val {
					return true
				}
			}
		}
		return false
	}

	t.Setenv("AX_ENABLED", "")
	offNP := buildA2AGatewayEgressPolicy(agent, nil, nil)
	if hasNS(offNP, "ax-system", "app.kubernetes.io/name", "ax-server") || hasNS(offNP, "ate-system", "app", "atenet-router") || hasNS(offNP, agent.Namespace, "app", "litellm") {
		t.Errorf("non-AX gateway egress policy must not include ax-system, ate-system, or litellm peers")
	}

	t.Setenv("AX_ENABLED", "true")
	onNP := buildA2AGatewayEgressPolicy(agent, nil, nil)
	if !hasNS(onNP, "ax-system", "app.kubernetes.io/name", "ax-server") {
		t.Errorf("AX gateway egress policy missing ax-system/ax-server peer")
	}
	if !hasNS(onNP, "ate-system", "app", "atenet-router") {
		t.Errorf("AX gateway egress policy missing ate-system/atenet-router peer")
	}
	if !hasNS(onNP, "ate-system", "app", "ate-idp-server") {
		t.Errorf("AX gateway egress policy missing ate-system/ate-idp-server peer")
	}
	if !hasNS(onNP, agent.Namespace, "app", "litellm") {
		t.Errorf("AX gateway egress policy missing %s/litellm peer", agent.Namespace)
	}
}

func TestAXModeBridgeIdentityAddsAXHistoryGrant(t *testing.T) {
	wantGrants := []string{
		"$JS.API.DIRECT.GET.KV_runtime-state.$KV.runtime-state.ax-history.>",
		"$JS.API.DIRECT.GET.KV_runtime-state.$KV.runtime-state.ax-grant.>",
	}
	hasGrant := func(list []string, target string) bool {
		for _, item := range list {
			if item == target {
				return true
			}
		}
		return false
	}

	t.Setenv("AX_ENABLED", "")
	for _, want := range wantGrants {
		if hasGrant(bridgeIdentity().publish, want) {
			t.Fatalf("non-AX bridgeIdentity must not include %q", want)
		}
	}

	t.Setenv("AX_ENABLED", "true")
	for _, want := range wantGrants {
		if !hasGrant(bridgeIdentity().publish, want) {
			t.Fatalf("AX bridgeIdentity missing %q", want)
		}
	}
}

func TestAXModeInferenceKeySecretLabel(t *testing.T) {
	ctx := context.Background()
	scheme := setupScheme()
	makeReconciler := func(agent *agentv1alpha1.PlatformAgent) (*PlatformAgentReconciler, client.Client) {
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(agent).
			WithStatusSubresource(agent).
			Build()
		return &PlatformAgentReconciler{Client: cl, APIReader: cl, Scheme: scheme}, cl
	}

	t.Run("non-AX omits ax.io/credential label", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "")
		agent := &agentv1alpha1.PlatformAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system", UID: "agent-uid-1"},
		}
		r, cl := makeReconciler(agent)
		cls := installInferenceKeyClass(agent, inferenceKeyClassAgent)
		if _, _, err := r.ensureInferenceKey(ctx, agent, cls, ""); err != nil {
			t.Fatalf("ensureInferenceKey: %v", err)
		}
		sec := &corev1.Secret{}
		if err := cl.Get(ctx, cls.secret, sec); err != nil {
			t.Fatalf("get secret: %v", err)
		}
		if _, ok := sec.Labels[axCredentialLabelKey]; ok {
			t.Fatalf("non-AX secret must not carry %s label, got %v", axCredentialLabelKey, sec.Labels)
		}
	})

	t.Run("AX stamps ax.io/credential label on minted and existing secrets", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "true")
		agent := &agentv1alpha1.PlatformAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system", UID: "agent-uid-2"},
		}
		r, cl := makeReconciler(agent)
		cls := installInferenceKeyClass(agent, inferenceKeyClassAgent)
		if _, _, err := r.ensureInferenceKey(ctx, agent, cls, ""); err != nil {
			t.Fatalf("ensureInferenceKey: %v", err)
		}
		sec := &corev1.Secret{}
		if err := cl.Get(ctx, cls.secret, sec); err != nil {
			t.Fatalf("get secret: %v", err)
		}
		if got := sec.Labels[axCredentialLabelKey]; got != axCredentialLabelValue {
			t.Fatalf("AX secret label %s = %q, want %q", axCredentialLabelKey, got, axCredentialLabelValue)
		}
	})
}

func TestAXModeInferenceCredentialURIOverrides(t *testing.T) {
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
	}
	t.Setenv("AX_INFERENCE_CREDENTIAL_URI", "")
	wantDefault := "ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key"
	if got := axInferenceCredentialURI(agent); got != wantDefault {
		t.Fatalf("default axInferenceCredentialURI = %q, want %q", got, wantDefault)
	}
	t.Setenv("AX_INFERENCE_CREDENTIAL_URI", "ate-secret://k8s.io/custom/ns/sec/key")
	if got := axInferenceCredentialURI(agent); got != "ate-secret://k8s.io/custom/ns/sec/key" {
		t.Fatalf("override axInferenceCredentialURI = %q", got)
	}
	for _, disabled := range []string{"off", "OFF", "none", "NONE"} {
		t.Setenv("AX_INFERENCE_CREDENTIAL_URI", disabled)
		if got := axInferenceCredentialURI(agent); got != "" {
			t.Fatalf("axInferenceCredentialURI(%q) = %q, want empty", disabled, got)
		}
	}
}

func TestAXModeLiteLLMNetworkPolicyAllowsATEEgress(t *testing.T) {
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
	}
	hasATEEgressOnPorts := func(np *networkingv1.NetworkPolicy) bool {
		for _, rule := range np.Spec.Ingress {
			has4000, has8080 := false, false
			for _, p := range rule.Ports {
				if p.Port != nil && p.Port.IntVal == a2aLiteLLMUpstreamPort {
					has4000 = true
				}
				if p.Port != nil && p.Port.IntVal == litellmPort {
					has8080 = true
				}
			}
			for _, peer := range rule.From {
				if peer.NamespaceSelector != nil &&
					peer.NamespaceSelector.MatchLabels[labelMetadataName] == ateSystemNamespace &&
					peer.PodSelector != nil &&
					peer.PodSelector.MatchLabels[podLabelApp] == ateEgressAppLabel &&
					has4000 && has8080 {
					return true
				}
			}
		}
		return false
	}

	t.Setenv("AX_ENABLED", "")
	if hasATEEgressOnPorts(buildLiteLLMNetworkPolicy(agent, netpolProfile{})) {
		t.Fatal("non-AX LiteLLM NetworkPolicy must not admit ate-system/atenet-egress")
	}

	t.Setenv("AX_ENABLED", "true")
	if !hasATEEgressOnPorts(buildLiteLLMNetworkPolicy(agent, netpolProfile{})) {
		t.Fatal("AX LiteLLM NetworkPolicy must admit ate-system/atenet-egress on ports 4000 and 8080")
	}
}

func TestAXModeSessionRevocationsIdentityAndNATSNetpol(t *testing.T) {
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
	}

	hasKubeProxyNATSPeer := func(np *networkingv1.NetworkPolicy) bool {
		for _, peer := range np.Spec.Ingress[0].From {
			if peer.PodSelector != nil && reflect.DeepEqual(peer.PodSelector.MatchLabels, kubeProxySelector(agent)) {
				return true
			}
		}
		return false
	}

	t.Setenv("AX_ENABLED", "")
	if hasKubeProxyNATSPeer(buildA2ANATSNetworkPolicy(agent)) {
		t.Fatal("non-AX NATS NetworkPolicy must not admit kube-proxy")
	}
	nonAXKP := buildKubeProxyDeployment(agent, "", true, "")
	for _, v := range nonAXKP.Spec.Template.Spec.Volumes {
		if v.Name == a2aBusTokenVolume || v.Name == a2aNATSCABundleVolumeName {
			t.Fatalf("non-AX kube-proxy must not mount volume %s", v.Name)
		}
	}

	t.Setenv("AX_ENABLED", "true")
	if !hasKubeProxyNATSPeer(buildA2ANATSNetworkPolicy(agent)) {
		t.Fatal("AX NATS NetworkPolicy must admit kube-proxy on port 4222")
	}

	axKP := buildKubeProxyDeployment(agent, "", true, "")
	hasBusTokenVol, hasNATSCAVol := false, false
	for _, v := range axKP.Spec.Template.Spec.Volumes {
		if v.Name == a2aBusTokenVolume {
			hasBusTokenVol = true
		}
		if v.Name == a2aNATSCABundleVolumeName && v.ConfigMap != nil && v.ConfigMap.Optional != nil && *v.ConfigMap.Optional {
			hasNATSCAVol = true
		}
	}
	if !hasBusTokenVol || !hasNATSCAVol {
		t.Fatalf("AX kube-proxy missing bus token (%v) or optional NATS CA (%v) volume", hasBusTokenVol, hasNATSCAVol)
	}

	id := sessionRevocationsIdentity(agent, agent.Namespace)
	if len(id.denyPublish) != 0 {
		t.Fatalf("AX sessionRevocationsIdentity.denyPublish = %v, want empty", id.denyPublish)
	}
	for _, wantPub := range []string{
		"$JS.API.STREAM.INFO.KV_runtime-state",
		"$JS.API.CONSUMER.CREATE.KV_runtime-state.*.$KV.runtime-state.ax-grant.>",
		"$JS.API.CONSUMER.DELETE.KV_runtime-state.*",
		"$JS.FC.KV_runtime-state.>",
		"$JS.API.DIRECT.GET.KV_runtime-state.$KV.runtime-state.ax-grant.>",
		"_INBOX.session-revocations.>",
		"_INBOX.kube-proxy.>",
	} {
		found := false
		for _, got := range id.publish {
			if got == wantPub {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("AX sessionRevocationsIdentity.publish missing %q", wantPub)
		}
	}
	for _, wantSub := range []string{
		a2aSessionTurnEndSubject,
		"$KV.runtime-state.ax-grant.>",
		"_INBOX.session-revocations.>",
		"_INBOX.kube-proxy.>",
	} {
		found := false
		for _, got := range id.subscribe {
			if got == wantSub {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("AX sessionRevocationsIdentity.subscribe missing %q", wantSub)
		}
	}
	if _, err := renderA2AAuthMap(agent, nil); err != nil {
		t.Fatalf("renderA2AAuthMap(AX) failed: %v", err)
	}
}

func TestAXExecutionBackendOptInAndOverrides(t *testing.T) {
	baseAgent := func(backend string, axSpec *agentv1alpha1.AXBackendSpec) *agentv1alpha1.PlatformAgent {
		return &agentv1alpha1.PlatformAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
			Spec: agentv1alpha1.PlatformAgentSpec{
				ExecutionBackend: backend,
				AX:               axSpec,
			},
		}
	}

	t.Run("pods and agent-sandbox disable AX rendering even when AX_ENABLED=true", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "true")
		for _, backend := range []string{agentv1alpha1.ExecutionBackendPods, agentv1alpha1.ExecutionBackendAgentSandbox} {
			agent := baseAgent(backend, nil)
			if effectiveAXEnabled(agent) {
				t.Fatalf("effectiveAXEnabled(%q) = true, want false", backend)
			}
			if err := validateAXBackend(agent); err != nil {
				t.Fatalf("validateAXBackend(%q) = %v, want nil", backend, err)
			}
			dep := buildA2AGatewayDeployment(agent)
			for _, c := range dep.Spec.Template.Spec.Containers {
				if c.Name == a2aBridgeContainerName {
					t.Fatalf("backend %q must not inject AX bridge container into A2A gateway", backend)
				}
			}
			kp := buildKubeProxyDeployment(agent, "", true, "")
			for _, e := range kp.Spec.Template.Spec.Containers[0].Env {
				if e.Name == kubeProxyAuthModeEnv {
					t.Fatalf("backend %q must not set %s on kube-proxy", backend, kubeProxyAuthModeEnv)
				}
			}
			if got := a2aCalloutReplicasFor(agent); got != 2 {
				t.Fatalf("a2aCalloutReplicasFor(%q) = %d, want 2", backend, got)
			}
			if got := a2aVerifierReplicasFor(agent); got != 2 {
				t.Fatalf("a2aVerifierReplicasFor(%q) = %d, want 2", backend, got)
			}
		}
	})

	t.Run("ax backend with AX_ENABLED=true renders AX mode and honors Spec.AX overrides", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "true")
		agent := baseAgent(agentv1alpha1.ExecutionBackendAX, &agentv1alpha1.AXBackendSpec{
			Atespace:               "custom-space",
			AgentGatewayName:       "custom-agent-gw",
			TaskMode:               "ephemeral",
			SessionTTL:             "6h",
			InferenceCredentialURI: "ate-secret://k8s.io/custom-space/kubeagents-system/my-key/api-key",
			TaskCPU:                "2",
			TaskMemory:             "4Gi",
		})
		if !effectiveAXEnabled(agent) {
			t.Fatal("effectiveAXEnabled(ax) = false, want true")
		}
		if err := validateAXBackend(agent); err != nil {
			t.Fatalf("validateAXBackend(ax) = %v, want nil", err)
		}

		dep := buildA2AGatewayDeployment(agent)
		var bridge *corev1.Container
		for i := range dep.Spec.Template.Spec.Containers {
			if dep.Spec.Template.Spec.Containers[i].Name == a2aBridgeContainerName {
				bridge = &dep.Spec.Template.Spec.Containers[i]
				break
			}
		}
		if bridge == nil {
			t.Fatalf("expected %s container when executionBackend=ax", a2aBridgeContainerName)
		}
		envByName := map[string]string{}
		for _, e := range bridge.Env {
			envByName[e.Name] = e.Value
		}
		wantEnv := map[string]string{
			"AX_ATESPACE":                 "custom-space",
			"AX_AGENT_GATEWAY_NAME":       "custom-agent-gw",
			"AX_TASK_MODE":                "ephemeral",
			"AX_SESSION_TTL":              "6h",
			"AX_INFERENCE_CREDENTIAL_URI": "ate-secret://k8s.io/custom-space/kubeagents-system/my-key/api-key",
			"AX_TASK_CPU":                 "2",
			"AX_TASK_MEMORY":              "4Gi",
		}
		for k, want := range wantEnv {
			if got := envByName[k]; got != want {
				t.Errorf("bridge env %s = %q, want %q", k, got, want)
			}
		}

		kp := buildKubeProxyDeployment(agent, "", true, "")
		kpEnv := map[string]string{}
		for _, e := range kp.Spec.Template.Spec.Containers[0].Env {
			kpEnv[e.Name] = e.Value
		}
		if got := kpEnv[kubeProxyJWTAllowedPartitionsEnv]; got != "custom-space" {
			t.Errorf("kube-proxy %s = %q, want custom-space", kubeProxyJWTAllowedPartitionsEnv, got)
		}

		// Verify spec.ax.inferenceCredentialURI "off" disables injection even when env is set.
		t.Setenv("AX_INFERENCE_CREDENTIAL_URI", "ate-secret://k8s.io/env/ns/sec/key")
		agentOff := baseAgent(agentv1alpha1.ExecutionBackendAX, &agentv1alpha1.AXBackendSpec{
			InferenceCredentialURI: "off",
		})
		if got := axInferenceCredentialURI(agentOff); got != "" {
			t.Errorf("axInferenceCredentialURI(spec off) = %q, want empty", got)
		}
	})

	t.Run("ax backend without AX_ENABLED=true fails validation", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "")
		agent := baseAgent(agentv1alpha1.ExecutionBackendAX, nil)
		if effectiveAXEnabled(agent) {
			t.Fatal("effectiveAXEnabled(ax without AX_ENABLED) = true, want false")
		}
		if err := validateAXBackend(agent); err == nil {
			t.Fatal("validateAXBackend(ax without AX_ENABLED) = nil, want error")
		}
	})

	t.Run("empty executionBackend preserves AX_ENABLED behavior", func(t *testing.T) {
		agent := baseAgent("", nil)
		t.Setenv("AX_ENABLED", "")
		if effectiveAXEnabled(agent) {
			t.Fatal("effectiveAXEnabled(empty, AX_ENABLED='') = true, want false")
		}
		t.Setenv("AX_ENABLED", "true")
		if !effectiveAXEnabled(agent) {
			t.Fatal("effectiveAXEnabled(empty, AX_ENABLED='true') = false, want true")
		}
	})
}

func TestAXDispatcherDeploymentAndIdentities(t *testing.T) {
	baseAgent := func(backend string) *agentv1alpha1.PlatformAgent {
		return &agentv1alpha1.PlatformAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
			Spec: agentv1alpha1.PlatformAgentSpec{
				ExecutionBackend: backend,
				AX: &agentv1alpha1.AXBackendSpec{
					Atespace:         "prod-space",
					AgentGatewayName: "custom-gw",
					TaskCPU:          "1",
					TaskMemory:       "2Gi",
				},
			},
		}
	}

	envMap := func(c corev1.Container) map[string]string {
		out := map[string]string{}
		for _, e := range c.Env {
			out[e.Name] = e.Value
		}
		return out
	}
	hasVolume := func(vols []corev1.Volume, name string) bool {
		for _, v := range vols {
			if v.Name == name {
				return true
			}
		}
		return false
	}
	hasMount := func(mounts []corev1.VolumeMount, name string) bool {
		for _, m := range mounts {
			if m.Name == name {
				return true
			}
		}
		return false
	}
	hasGrant := func(grants []string, target string) bool {
		for _, g := range grants {
			if g == target {
				return true
			}
		}
		return false
	}

	t.Run("AX_ENABLED=true configures dispatcher for AX execution", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "true")
		agent := baseAgent("")
		dep := buildA2ADispatcherDeployment(agent)
		c := dep.Spec.Template.Spec.Containers[0]
		envs := envMap(c)
		wantEnvs := map[string]string{
			"A2A_DISPATCHER_EXECUTOR": "ax",
			"AX_SERVER_ADDR":          defaultAXServerAddr,
			"ATENET_ROUTER_ADDR":      defaultAtenetRouterAddr,
			"AX_ATESPACE":             "prod-space",
			"AX_AGENT_GATEWAY_NAME":   "custom-gw",
			"AX_TASK_CPU":             "1",
			"AX_TASK_MEMORY":          "2Gi",
			"ATENET_CERT_FILE":        axPodIdentityCertFile,
			"ATENET_CA_FILE":          axOIDCCAFile,
			"KUBE_PROXY_URL":          axKubeProxyServiceURL(agent),
		}
		for k, want := range wantEnvs {
			if got := envs[k]; got != want {
				t.Errorf("dispatcher env %s = %q, want %q", k, got, want)
			}
		}
		if !hasVolume(dep.Spec.Template.Spec.Volumes, axServiceDNSCAName) || !hasVolume(dep.Spec.Template.Spec.Volumes, axPodIdentityVolumeName) {
			t.Errorf("expected servicedns-ca and podidentity volumes on AX dispatcher Deployment")
		}
		if !hasMount(c.VolumeMounts, axServiceDNSCAName) || !hasMount(c.VolumeMounts, axPodIdentityVolumeName) {
			t.Errorf("expected servicedns-ca and podidentity mounts on AX dispatcher container")
		}

		id := dispatcherIdentity(agent, agent.Namespace, nil, nil)
		for _, want := range []string{
			"$KV.runtime-state.ax-grant.>",
			"$JS.API.STREAM.INFO.KV_runtime-state",
			"a2a.tasks.*.*.events",
		} {
			if !hasGrant(id.publish, want) {
				t.Errorf("AX dispatcher identity missing publish grant %q", want)
			}
		}
	})

	t.Run("pods backend or AX_ENABLED off omits AX dispatcher config and grants", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			axEnabled string
			backend   string
		}{
			{name: "AX_ENABLED off", axEnabled: "", backend: ""},
			{name: "pods override", axEnabled: "true", backend: agentv1alpha1.ExecutionBackendPods},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("AX_ENABLED", tc.axEnabled)
				agent := baseAgent(tc.backend)
				dep := buildA2ADispatcherDeployment(agent)
				c := dep.Spec.Template.Spec.Containers[0]
				envs := envMap(c)
				if got := envs["A2A_DISPATCHER_EXECUTOR"]; got != "" {
					t.Errorf("A2A_DISPATCHER_EXECUTOR = %q, want empty", got)
				}
				if hasVolume(dep.Spec.Template.Spec.Volumes, axPodIdentityVolumeName) || hasVolume(dep.Spec.Template.Spec.Volumes, axServiceDNSCAName) {
					t.Errorf("non-AX dispatcher Deployment must not mount AX volumes")
				}
				id := dispatcherIdentity(agent, agent.Namespace, nil, nil)
				if hasGrant(id.publish, "$KV.runtime-state.ax-grant.>") || hasGrant(id.publish, "a2a.tasks.*.*.events") {
					t.Errorf("non-AX dispatcher identity must not carry AX grants: %v", id.publish)
				}
			})
		}
	})
}

func TestAXModeSkipsProfilePoolsAndJobTemplates(t *testing.T) {
	ctx := context.Background()
	agent := &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
	}
	profile := agentv1alpha1.AgentProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-audit", Namespace: agent.Namespace},
		Spec: agentv1alpha1.AgentProfileSpec{
			AllowedTiers: []string{"read"},
			Harness: agentv1alpha1.AgentProfileHarness{
				Image: "example.com/worker:latest",
			},
		},
	}
	profiles := []agentv1alpha1.AgentProfile{profile}
	resolved := resolveAgentProfileIdentities(agent, profiles)
	caCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: a2aNATSCABundleName(agent), Namespace: agent.Namespace},
		Data:       map[string]string{"ca.crt": "test-ca"},
	}

	t.Run("AX_ENABLED=true skips warm-pool Deployment rendering", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "true")
		scheme := setupScheme()
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(agent, caCM).
			WithInterceptorFuncs(fakeServerSideApplyInterceptors()).
			Build()
		r := &PlatformAgentReconciler{Client: cl, APIReader: cl, Scheme: scheme}

		if err := r.reconcileProfilePools(ctx, agent, profiles, resolved, false, false); err != nil {
			t.Fatalf("reconcileProfilePools(AX): %v", err)
		}
		var deps appsv1.DeploymentList
		if err := cl.List(ctx, &deps, client.InNamespace(profileNamespaceName(agent))); err != nil {
			t.Fatalf("list profile pool Deployments: %v", err)
		}
		if len(deps.Items) != 0 {
			t.Fatalf("expected 0 warm-pool Deployments in AX mode, got %d", len(deps.Items))
		}
	})

	t.Run("non-AX mode renders warm-pool Deployment", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "")
		scheme := setupScheme()
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(agent, caCM).
			WithInterceptorFuncs(fakeServerSideApplyInterceptors()).
			Build()
		r := &PlatformAgentReconciler{Client: cl, APIReader: cl, Scheme: scheme}

		if err := r.reconcileProfilePools(ctx, agent, profiles, resolved, false, false); err != nil {
			t.Fatalf("reconcileProfilePools(non-AX): %v", err)
		}
		var deps appsv1.DeploymentList
		if err := cl.List(ctx, &deps, client.InNamespace(profileNamespaceName(agent))); err != nil {
			t.Fatalf("list profile pool Deployments: %v", err)
		}
		if len(deps.Items) != 1 {
			t.Fatalf("expected 1 warm-pool Deployment in non-AX mode, got %d", len(deps.Items))
		}
	})
}

func TestAXModeGatewaySessionExecutor(t *testing.T) {
	baseAgent := func(backend string) *agentv1alpha1.PlatformAgent {
		return &agentv1alpha1.PlatformAgent{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-agent", Namespace: "kubeagents-system"},
			Spec: agentv1alpha1.PlatformAgentSpec{
				ExecutionBackend: backend,
			},
		}
	}
	envMap := func(c corev1.Container) map[string]string {
		out := make(map[string]string, len(c.Env))
		for _, e := range c.Env {
			out[e.Name] = e.Value
		}
		return out
	}
	hasMount := func(c corev1.Container, name string) bool {
		for _, m := range c.VolumeMounts {
			if m.Name == name {
				return true
			}
		}
		return false
	}
	countVolume := func(vols []corev1.Volume, name string) int {
		n := 0
		for _, v := range vols {
			if v.Name == name {
				n++
			}
		}
		return n
	}
	hasGrant := func(list []string, target string) bool {
		for _, item := range list {
			if item == target {
				return true
			}
		}
		return false
	}

	t.Run("AX_ENABLED=true wires gateway session executor, mounts, and NATS grants", func(t *testing.T) {
		t.Setenv("AX_ENABLED", "true")
		agent := baseAgent("")
		dep := buildA2AGatewayDeployment(agent)
		gw := dep.Spec.Template.Spec.Containers[0]
		if gw.Name != a2aGatewayContainerName {
			t.Fatalf("first container = %q, want %q", gw.Name, a2aGatewayContainerName)
		}
		envs := envMap(gw)
		for _, want := range []struct{ k, v string }{
			{a2aSessionExecutorEnvVar, a2aBridgeExecutorAX},
			{axServerAddrEnvVar, defaultAXServerAddr},
			{atenetRouterAddrEnvVar, defaultAtenetRouterAddr},
			{"AX_ATESPACE", axDefaultAtespace},
			{axAgentGatewayNameEnvVar, axDefaultAgentGatewayName},
			{axTaskCPUEnvVar, axDefaultTaskCPU},
			{axTaskMemoryEnvVar, axDefaultTaskMemory},
			{axSessionTTLEnvVar, axDefaultSessionTTL},
			{"PLATFORM_AGENT_NAME", agent.Name},
			{"ATENET_CERT_FILE", axPodIdentityCertFile},
			{"ATENET_CA_FILE", axOIDCCAFile},
			{"GOOGLE_GEMINI_BASE_URL", "http://inference-gateway.kubeagents-system.svc.cluster.local"},
			{"KUBE_PROXY_URL", "https://platform-agent-kube-proxy.kubeagents-system.svc:8443"},
			{"CREDENTIAL_PROXY_URL", "https://platform-agent-credential-proxy.kubeagents-system.svc:8767"},
		} {
			if got := envs[want.k]; got != want.v {
				t.Errorf("gateway env %s = %q, want %q", want.k, got, want.v)
			}
		}
		if envs[axAgentImageEnvVar] == "" {
			t.Errorf("gateway env %s is empty", axAgentImageEnvVar)
		}
		if envs[axInferenceCredentialURIEnvVar] == "" {
			t.Errorf("gateway env %s is empty", axInferenceCredentialURIEnvVar)
		}
		if !hasMount(gw, axServiceDNSCAName) || !hasMount(gw, axPodIdentityVolumeName) {
			t.Errorf("gateway container missing AX mounts: %+v", gw.VolumeMounts)
		}
		if countVolume(dep.Spec.Template.Spec.Volumes, axServiceDNSCAName) != 1 {
			t.Errorf("expected exactly 1 %s volume on gateway pod", axServiceDNSCAName)
		}
		if countVolume(dep.Spec.Template.Spec.Volumes, axPodIdentityVolumeName) != 1 {
			t.Errorf("expected exactly 1 %s volume on gateway pod", axPodIdentityVolumeName)
		}

		id := gatewayIdentity(agent, agent.Namespace)
		for _, pub := range []string{
			"a2a.tasks.*.*.events",
			"$KV.runtime-state.ax-grant.>",
			"$KV.runtime-state.ax-history.>",
			"$JS.API.STREAM.INFO.KV_runtime-state",
			"$JS.API.DIRECT.GET.KV_runtime-state.$KV.runtime-state.ax-history.>",
			"$JS.API.DIRECT.GET.KV_runtime-state.$KV.runtime-state.ax-grant.>",
		} {
			if !hasGrant(id.publish, pub) {
				t.Errorf("AX gatewayIdentity missing publish grant %q", pub)
			}
		}
		if !hasGrant(id.subscribe, "a2a.tasks.*.*.in") {
			t.Errorf("AX gatewayIdentity missing subscribe grant %q", "a2a.tasks.*.*.in")
		}
	})

	t.Run("pods backend or AX_ENABLED off omits AX gateway session config and grants", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			axEnabled string
			backend   string
		}{
			{name: "AX_ENABLED off", axEnabled: "", backend: ""},
			{name: "pods override", axEnabled: "true", backend: agentv1alpha1.ExecutionBackendPods},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("AX_ENABLED", tc.axEnabled)
				agent := baseAgent(tc.backend)
				dep := buildA2AGatewayDeployment(agent)
				gw := dep.Spec.Template.Spec.Containers[0]
				envs := envMap(gw)
				if got := envs[a2aSessionExecutorEnvVar]; got != "" {
					t.Errorf("%s = %q, want empty", a2aSessionExecutorEnvVar, got)
				}
				if hasMount(gw, axServiceDNSCAName) || hasMount(gw, axPodIdentityVolumeName) {
					t.Errorf("non-AX gateway container must not mount AX volumes")
				}
				id := gatewayIdentity(agent, agent.Namespace)
				for _, forbidden := range []string{
					"a2a.tasks.*.*.events",
					"$KV.runtime-state.ax-grant.>",
					"$KV.runtime-state.ax-history.>",
					"$JS.API.STREAM.INFO.KV_runtime-state",
				} {
					if hasGrant(id.publish, forbidden) {
						t.Errorf("non-AX gatewayIdentity must not include publish grant %q", forbidden)
					}
				}
				if hasGrant(id.subscribe, "a2a.tasks.*.*.in") {
					t.Errorf("non-AX gatewayIdentity must not include subscribe grant %q", "a2a.tasks.*.*.in")
				}
			})
		}
	})
}
