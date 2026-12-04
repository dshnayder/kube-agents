package axexec

import (
	"testing"

	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
)

func TestGatewaySpecHashDeterministicAndSensitive(t *testing.T) {
	base := &axv1alpha1.GatewaySpec{
		Egress: []*ateapipb.EgressRule{
			{
				Http: &ateapipb.HttpRule{
					Hostnames: []string{
						"inference-gateway.kubeagents-system.svc.cluster.local",
						"inference-gateway.kubeagents-system.svc",
					},
					Ports: &ateapipb.Ports{Numbers: []int32{80}},
					Effects: &ateapipb.HttpRuleEffects{
						ReplaceHeaders: []*ateapipb.CredentialHeader{{
							Header:        "x-goog-api-key",
							CredentialUri: "ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key",
						}},
					},
				},
			},
			{
				Https: &ateapipb.HttpsRule{
					Hostnames: []string{
						"platform-agent-kube-proxy.kubeagents-system.svc",
						"platform-agent-kube-proxy.kubeagents-system.svc.cluster.local",
					},
					Ports: &ateapipb.Ports{Numbers: []int32{8443}},
					Effects: &ateapipb.HttpRuleEffects{
						ReplaceHeaders: []*ateapipb.CredentialHeader{{
							Header: "Authorization",
							Prefix: "Bearer ",
							ActorJwt: &ateapipb.ActorJwtSource{
								Audiences:         []string{"https://platform-agent-kube-proxy.kubeagents-system.svc:8443"},
								ExpirationSeconds: 900,
							},
						}},
					},
				},
			},
		},
	}

	h1 := GatewaySpecHash(base)
	h2 := GatewaySpecHash(base)
	if h1 != h2 {
		t.Fatalf("GatewaySpecHash not deterministic: %q != %q", h1, h2)
	}
	if len(h1) != 32 {
		t.Fatalf("len(GatewaySpecHash) = %d, want 32", len(h1))
	}

	// Hostname change changes hash.
	hostChanged := &axv1alpha1.GatewaySpec{
		Egress: []*ateapipb.EgressRule{
			{
				Http: &ateapipb.HttpRule{
					Hostnames: []string{"inference-gateway.other-ns.svc.cluster.local"},
					Ports:     &ateapipb.Ports{Numbers: []int32{80}},
				},
			},
		},
	}
	if got := GatewaySpecHash(hostChanged); got == h1 {
		t.Fatalf("expected hostname change to produce a different hash")
	}

	// Port change changes hash.
	portChanged := &axv1alpha1.GatewaySpec{
		Egress: []*ateapipb.EgressRule{
			{
				Http: &ateapipb.HttpRule{
					Hostnames: []string{
						"inference-gateway.kubeagents-system.svc.cluster.local",
						"inference-gateway.kubeagents-system.svc",
					},
					Ports: &ateapipb.Ports{Numbers: []int32{8080}},
					Effects: &ateapipb.HttpRuleEffects{
						ReplaceHeaders: []*ateapipb.CredentialHeader{{
							Header:        "x-goog-api-key",
							CredentialUri: "ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key",
						}},
					},
				},
			},
			base.Egress[1],
		},
	}
	if got := GatewaySpecHash(portChanged); got == h1 {
		t.Fatalf("expected port change to produce a different hash")
	}

	// Credential URI / header change changes hash.
	headerChanged := &axv1alpha1.GatewaySpec{
		Egress: []*ateapipb.EgressRule{
			{
				Http: &ateapipb.HttpRule{
					Hostnames: []string{
						"inference-gateway.kubeagents-system.svc.cluster.local",
						"inference-gateway.kubeagents-system.svc",
					},
					Ports: &ateapipb.Ports{Numbers: []int32{80}},
					Effects: &ateapipb.HttpRuleEffects{
						ReplaceHeaders: []*ateapipb.CredentialHeader{{
							Header:        "x-goog-api-key",
							CredentialUri: "ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key-v2",
						}},
					},
				},
			},
			base.Egress[1],
		},
	}
	if got := GatewaySpecHash(headerChanged); got == h1 {
		t.Fatalf("expected credential URI change to produce a different hash")
	}
}
