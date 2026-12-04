package taskgate

import (
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/gke-labs/kube-agents/k8s-api-proxy/pkg/k8sapiproxy"
)

type fakeAXGrantLookup struct {
	ready  bool
	grants map[string]AXGrant
}

func (f *fakeAXGrantLookup) LookupAXGrant(actorUID string, now time.Time) (AXGrant, bool, string) {
	if !f.ready {
		return AXGrant{}, false, "AX grants watcher is not ready"
	}
	g, ok := f.grants[actorUID]
	if !ok {
		return AXGrant{}, false, "no active AX grant for actor_uid"
	}
	if g.Expired(now) {
		return AXGrant{}, false, "AX grant is expired"
	}
	return g, true, ""
}

func axTestAttrs(path, username, uid, authenticator, clusterID string) k8sapiproxy.AuthorizeAttributes {
	attrs := testAttrsFor(path, username, clusterID, nil)
	attrs.Caller.UID = uid
	attrs.Caller.Authenticator = authenticator
	return attrs
}

func TestParseProtectedNamespaces(t *testing.T) {
	if got := ParseProtectedNamespaces(""); got != nil {
		t.Errorf("ParseProtectedNamespaces(\"\") = %v, want nil", got)
	}
	got := ParseProtectedNamespaces(" ax-system , ate-system, ax-system, InvalidNS, , kube-system ")
	want := []string{"ax-system", "ate-system", "kube-system"}
	if !slices.Equal(got, want) {
		t.Errorf("ParseProtectedNamespaces = %v, want %v", got, want)
	}
}

func TestAXActorLogReadProtectedNamespaces(t *testing.T) {
	hook := New(Config{
		PlatformNamespace:           "kubeagents-system",
		ExtraProtectedLogNamespaces: []string{"ax-system", "ate-system"},
	}, slog.New(slog.DiscardHandler), nil)

	callers := []struct {
		name          string
		username      string
		authenticator string
	}{
		{name: "jwt authenticator", username: "actor/default/platform-agent", authenticator: "jwt"},
		{name: "actor prefix", username: "actor/default/session-1", authenticator: ""},
	}

	blockedPaths := map[string]string{
		"platform namespace": "/api/v1/namespaces/kubeagents-system/pods/platform-agent-0/log",
		"ax-system":          "/api/v1/namespaces/ax-system/pods/ax-server-0/log",
		"ate-system":         "/api/v1/namespaces/ate-system/pods/atenet-router-0/log",
		"empty namespace":    "/api/v1/pods/web-0/log",
	}
	allowedPaths := map[string]string{
		"default namespace": "/api/v1/namespaces/default/pods/web-0/log",
		"chat namespace":    "/api/v1/namespaces/chat/pods/bot-0/log",
		"pod list in ax":    "/api/v1/namespaces/ax-system/pods",
	}

	for _, caller := range callers {
		t.Run(caller.name, func(t *testing.T) {
			for desc, path := range blockedPaths {
				err := hook(axTestAttrs(path, caller.username, "uid-1", caller.authenticator, testClusterID))
				assertLogReadRefused(t, err, messageLogNamespace, "")
				if err == nil {
					t.Errorf("%s: expected refusal for %s", desc, path)
				}
			}
			for desc, path := range allowedPaths {
				if err := hook(axTestAttrs(path, caller.username, "uid-1", caller.authenticator, testClusterID)); err != nil {
					t.Errorf("%s: unexpected refusal for %s: %v", desc, path, err)
				}
			}
		})
	}

	// Missing platform namespace fails closed for AX pods/log reads.
	noPlatform := New(Config{
		ExtraProtectedLogNamespaces: []string{"ax-system"},
	}, slog.New(slog.DiscardHandler), nil)
	err := noPlatform(axTestAttrs("/api/v1/namespaces/default/pods/web-0/log", "actor/default/platform-agent", "uid-1", "jwt", testClusterID))
	assertLogReadRefused(t, err, messageLogNamespacesUnknown, "")
}

func TestProfileWorkerExtraProtectedLogNamespaces(t *testing.T) {
	kp, pub := newTestKey(t)
	hook := New(Config{
		Identities:                  testIdentities(),
		SigningKeys:                 []string{pub},
		MaxLifetime:                 testLifetime,
		PlatformNamespace:           testPlatformNamespace,
		ExtraProtectedLogNamespaces: []string{"ax-system", "ate-system"},
	}, slog.New(slog.DiscardHandler), nil)
	credential := mintTest(t, kp, testClaims())

	for _, path := range []string{
		"/api/v1/namespaces/ax-system/pods/ax-server-0/log",
		"/api/v1/namespaces/ate-system/pods/atenet-router-0/log",
	} {
		err := hook(testAttrsFor(path, testWorker, testClusterID, testExtra(), credential))
		assertLogReadRefused(t, err, messageLogNamespace, credential)
	}
	if err := hook(testAttrsFor(testOtherLog, testWorker, testClusterID, testExtra(), credential)); err != nil {
		t.Errorf("workload namespace log read refused: %v", err)
	}
}

func assertAXGrantRefused(t *testing.T, err error) {
	t.Helper()
	var authz *k8sapiproxy.AuthorizeError
	if !errors.As(err, &authz) || authz == nil {
		t.Fatalf("err = %v, want refusal wrapping AuthorizeError", err)
	}
	if authz.Reason != ReasonAXTaskGrant || authz.Message != messageAXTaskGrant {
		t.Errorf("refusal = (%q, %q), want (%q, %q)", authz.Reason, authz.Message, ReasonAXTaskGrant, messageAXTaskGrant)
	}
	if len(err.Error()) > detailLimit {
		t.Errorf("detail is %d bytes, want at most %d", len(err.Error()), detailLimit)
	}
}

func TestAXActiveGrantEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	lookup := &fakeAXGrantLookup{
		ready: true,
		grants: map[string]AXGrant{
			"uid-active": {
				ActorUID:      "uid-active",
				TaskName:      "platform-agent",
				TargetCluster: testClusterID,
				Namespace:     "default",
				ExpiresAt:     now.Add(time.Hour),
			},
			"uid-expired": {
				ActorUID:  "uid-expired",
				TaskName:  "platform-agent",
				ExpiresAt: now.Add(-time.Second),
			},
		},
	}

	hook := New(Config{
		PlatformNamespace:           "kubeagents-system",
		ExtraProtectedLogNamespaces: []string{"ax-system", "ate-system"},
		AXGrantLookup:               lookup,
	}, slog.New(slog.DiscardHandler), func() time.Time { return now })

	// Valid grant matching cluster and namespace -> allowed.
	if err := hook(axTestAttrs("/api/v1/namespaces/default/pods", "actor/default/platform-agent", "uid-active", "jwt", testClusterID)); err != nil {
		t.Fatalf("valid AX grant refused: %v", err)
	}

	// Missing UID -> refused.
	assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", "actor/default/platform-agent", "", "jwt", testClusterID)))

	// Expired grant -> refused.
	assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", "actor/default/platform-agent", "uid-expired", "jwt", testClusterID)))

	// Cluster mismatch -> refused.
	assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", "actor/default/platform-agent", "uid-active", "jwt", testOtherID)))

	// Namespace mismatch -> refused.
	assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/chat/pods", "actor/default/platform-agent", "uid-active", "jwt", testClusterID)))

	// Revoked grant -> refused.
	delete(lookup.grants, "uid-active")
	assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", "actor/default/platform-agent", "uid-active", "jwt", testClusterID)))

	// Non-AX caller is unaffected.
	if err := hook(testAttrsFor("/api/v1/namespaces/kubeagents-system/pods/platform-agent-0/log", testNonWorker, testClusterID, nil)); err != nil {
		t.Errorf("non-AX caller refused: %v", err)
	}
}
