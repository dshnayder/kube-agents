package taskgate

import (
	"fmt"
	"strings"
	"time"

	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/k8s-api-proxy/pkg/k8sapiproxy"
)

const (
	// AXGrantNATSURLEnv names the NATS URL for watching active AX actor grants.
	AXGrantNATSURLEnv = "KUBE_PROXY_AX_GRANT_NATS_URL"
	// AXGrantNATSTokenFileEnv names the optional projected token file for NATS auth.
	AXGrantNATSTokenFileEnv = "KUBE_PROXY_AX_GRANT_NATS_TOKEN_FILE" // #nosec G101 -- an environment variable name
	// AXGrantNATSCAFileEnv names the optional CA bundle file for NATS TLS.
	AXGrantNATSCAFileEnv = "KUBE_PROXY_AX_GRANT_NATS_CA_FILE"

	// ReasonAXTaskGrant is the audit reason for a refused AX actor request.
	ReasonAXTaskGrant k8sapiproxy.RejectionReason = "caller.ax-task-grant"

	messageAXTaskGrant = "kube-proxy: this AX actor has no active task grant for this request."

	axJWTAuthenticator = "jwt"
	axActorUserPrefix  = "actor/"
)

// AXGrant is an active turn grant for an AX actor UID.
type AXGrant = axgrants.Grant

// AXGrantLookup returns the active grant for an AX actor UID at now.
type AXGrantLookup interface {
	LookupAXGrant(actorUID string, now time.Time) (AXGrant, bool, string)
}

type watcherGrantLookup struct {
	w *axgrants.Watcher
}

// NewWatcherGrantLookup adapts an axgrants.Watcher to AXGrantLookup.
func NewWatcherGrantLookup(w *axgrants.Watcher) AXGrantLookup {
	if w == nil {
		return nil
	}
	return watcherGrantLookup{w: w}
}

func (l watcherGrantLookup) LookupAXGrant(actorUID string, now time.Time) (AXGrant, bool, string) {
	return l.w.Lookup(actorUID, now)
}

func isAXActorCaller(caller *k8sapiproxy.CallerIdentity) bool {
	if caller == nil {
		return false
	}
	return caller.Authenticator == axJWTAuthenticator || strings.HasPrefix(caller.Username, axActorUserPrefix)
}

func refuseAXGrant(format string, args ...any) error {
	return &refusal{
		authz:  &k8sapiproxy.AuthorizeError{Reason: ReasonAXTaskGrant, Message: messageAXTaskGrant},
		detail: bound(fmt.Sprintf(format, args...)),
	}
}

func checkAXGrant(attrs k8sapiproxy.AuthorizeAttributes, lookup AXGrantLookup, now time.Time) error {
	if lookup == nil {
		return nil
	}
	uid := strings.TrimSpace(attrs.Caller.UID)
	if uid == "" {
		return refuseAXGrant("AX caller %q has no UID", attrs.Caller.Username)
	}
	grant, ok, reason := lookup.LookupAXGrant(uid, now)
	if !ok {
		return refuseAXGrant("AX actor %s refused: %s", uid, reason)
	}
	if grant.TargetCluster != "" && attrs.ClusterID != "" && grant.TargetCluster != attrs.ClusterID {
		return refuseAXGrant("AX actor %s grant confines target cluster to %s; request addresses %q", uid, grant.TargetCluster, attrs.ClusterID)
	}
	if grant.Namespace != "" && attrs.RequestInfo != nil && attrs.RequestInfo.IsResourceRequest &&
		attrs.RequestInfo.Namespace != "" && attrs.RequestInfo.Namespace != grant.Namespace {
		return refuseAXGrant("AX actor %s grant confines namespace to %s; request addresses %q", uid, grant.Namespace, attrs.RequestInfo.Namespace)
	}
	return nil
}
