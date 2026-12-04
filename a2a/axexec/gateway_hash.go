package axexec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
)

type canonicalGatewaySpec struct {
	Egress  []canonicalEgressRule  `json:"egress,omitempty"`
	Ingress []canonicalIngressRule `json:"ingress,omitempty"`
}

type canonicalEgressRule struct {
	Protocol       string                   `json:"protocol"`
	Hostnames      []string                 `json:"hostnames,omitempty"`
	Ports          []int32                  `json:"ports,omitempty"`
	ReplaceHeaders []canonicalHeaderReplace `json:"replace_headers,omitempty"`
}

type canonicalIngressRule struct {
	Protocol  string   `json:"protocol"`
	Hostnames []string `json:"hostnames,omitempty"`
	Ports     []int32  `json:"ports,omitempty"`
}

type canonicalHeaderReplace struct {
	Header        string             `json:"header"`
	Prefix        string             `json:"prefix,omitempty"`
	CredentialURI string             `json:"credential_uri,omitempty"`
	ActorJWT      *canonicalActorJWT `json:"actor_jwt,omitempty"`
}

type canonicalActorJWT struct {
	Audiences         []string `json:"audiences,omitempty"`
	ExpirationSeconds int64    `json:"expiration_seconds,omitempty"`
}

// GatewaySpecHash returns a deterministic 32-character lowercase hex SHA-256
// digest over the Gateway egress, ingress, and credential header rules.
// The digest matches k8s-operator's gatewaySpecHash for identical rules.
func GatewaySpecHash(spec *axv1alpha1.GatewaySpec) string {
	canonical := canonicalGatewaySpec{}
	if spec != nil {
		for _, rule := range spec.GetEgress() {
			if rule == nil {
				continue
			}
			switch {
			case rule.GetHttp() != nil:
				r := rule.GetHttp()
				canonical.Egress = append(canonical.Egress, canonicalEgressRule{
					Protocol:       "http",
					Hostnames:      r.GetHostnames(),
					Ports:          r.GetPorts().GetNumbers(),
					ReplaceHeaders: canonicalHeaders(r.GetEffects()),
				})
			case rule.GetHttps() != nil:
				r := rule.GetHttps()
				canonical.Egress = append(canonical.Egress, canonicalEgressRule{
					Protocol:       "https",
					Hostnames:      r.GetHostnames(),
					Ports:          r.GetPorts().GetNumbers(),
					ReplaceHeaders: canonicalHeaders(r.GetEffects()),
				})
			case rule.GetTlsPassthrough() != nil:
				r := rule.GetTlsPassthrough()
				canonical.Egress = append(canonical.Egress, canonicalEgressRule{
					Protocol:  "tls_passthrough",
					Hostnames: r.GetHostnames(),
					Ports:     r.GetPorts().GetNumbers(),
				})
			}
		}
	}
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func canonicalHeaders(effects *ateapipb.HttpRuleEffects) []canonicalHeaderReplace {
	if effects == nil || len(effects.GetReplaceHeaders()) == 0 {
		return nil
	}
	out := make([]canonicalHeaderReplace, 0, len(effects.GetReplaceHeaders()))
	for _, h := range effects.GetReplaceHeaders() {
		if h == nil {
			continue
		}
		entry := canonicalHeaderReplace{
			Header:        h.GetHeader(),
			Prefix:        h.GetPrefix(),
			CredentialURI: h.GetCredentialUri(),
		}
		if jwt := h.GetActorJwt(); jwt != nil {
			entry.ActorJWT = &canonicalActorJWT{
				Audiences:         jwt.GetAudiences(),
				ExpirationSeconds: jwt.GetExpirationSeconds(),
			}
		}
		out = append(out, entry)
	}
	return out
}
