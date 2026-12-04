package taskgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/taskcred"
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

// TestAXSharedFixtures replays all cases from the shared credential-proxy
// fixture suite through the AX OIDC Actor + out-of-sandbox ax-grant.<uid> path.
//
// Scope parity notes:
//   - Kubernetes-Pod JWT header parsing cases (malformed JWT syntax, bad
//     signatures, untrusted signing keys, duplicate or case-variant JSON keys)
//     apply only to the X-Kube-Agents-Task-Credential header path. In AX mode,
//     ATE OIDC authenticates the actor out of band and the control plane writes
//     an ax-grant.<uid> entry only for valid turns. Every refused fixture case
//     therefore has no active grant and is refused with ReasonAXTaskGrant.
//   - AX grants enforce strict ExpiresAt bounds with zero clock-skew grace.
//     Fixtures that expire inside taskcred.Skew (for example "expired inside
//     the skew") are strictly refused on the AX path.
//   - Every valid cluster-targeted fixture (including cases carrying VCS write
//     permits) must admit its target cluster, refuse any other cluster, enforce
//     namespace bounds, block protected namespace log reads, and fail closed on
//     expiration, revocation, and unready watcher state.
func TestAXSharedFixtures(t *testing.T) {
	raw, err := os.ReadFile(fixturesPath)
	if err != nil {
		t.Fatalf("read shared fixtures: %v", err)
	}
	var file fixtureFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("unmarshal shared fixtures: %v", err)
	}
	if file.Audience != string(taskcred.AudienceCredentialProxy) {
		t.Fatalf("fixtures audience = %q, want %q", file.Audience, taskcred.AudienceCredentialProxy)
	}
	if skew := time.Duration(file.SkewSeconds) * time.Second; skew != taskcred.Skew {
		t.Fatalf("fixtures skew = %s, want %s", skew, taskcred.Skew)
	}
	if len(file.Cases) == 0 {
		t.Fatal("shared fixtures contain no cases")
	}
	lifetime := time.Duration(file.MaxLifetimeSeconds) * time.Second

	var (
		admitted       int
		refused        int
		expiredStrict  int
		permitsCovered int
	)

	for _, tc := range file.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			keys := tc.Trusted
			if keys == nil {
				keys = file.Trusted
			}
			now := time.Unix(tc.Now, 0).UTC()
			claims, verr := taskcred.Verify(tc.Token, keys, taskcred.AudienceCredentialProxy, now, lifetime, taskcred.Skew)
			if (verr == nil) != tc.GoOK {
				t.Fatalf("taskcred.Verify = %v, fixture go_ok = %v", verr, tc.GoOK)
			}

			lookup := &fakeAXGrantLookup{
				ready:  true,
				grants: make(map[string]AXGrant),
			}
			currentNow := now
			hook := New(Config{
				PlatformNamespace:           "kubeagents-system",
				ExtraProtectedLogNamespaces: []string{"ax-system", "ate-system"},
				AXGrantLookup:               lookup,
			}, slog.New(slog.DiscardHandler), func() time.Time { return currentNow })

			// Refused credentials and non-cluster-targeted credentials never
			// receive a cluster-scoped ax-grant.<uid> entry.
			if verr != nil || claims.Target == nil {
				refused++
				actorUser := "actor/default/ungranted-actor"
				actorUID := "uid-ungranted"
				if verr == nil && claims.Pod != "" {
					actorUser = "actor/default/" + claims.Pod
				}
				if verr == nil && claims.PodUID != "" {
					actorUID = claims.PodUID
				}
				assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", testClusterID)))
				return
			}

			clusterID := fmt.Sprintf(clusterIDFormat, claims.Target.Project, claims.Target.Location, claims.Target.Cluster)
			actorUser := "actor/default/" + claims.Pod
			actorUID := claims.PodUID
			if _, err := axgrants.Key(actorUID); err != nil {
				t.Fatalf("axgrants.Key(%q) failed: %v", actorUID, err)
			}

			grant := AXGrant{
				ActorUID:      actorUID,
				TaskName:      claims.Task,
				Atespace:      "default",
				TargetCluster: clusterID,
				Profile:       claims.Profile,
				ExpiresAt:     claims.Expires,
			}
			lookup.grants[actorUID] = grant

			if len(claims.Permits) > 0 {
				permitsCovered++
			}

			// AX grants have zero clock-skew grace: a grant at or past ExpiresAt fails closed.
			if grant.Expired(now) {
				expiredStrict++
				assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", clusterID)))
				return
			}

			admitted++

			// 1. Authorized target cluster is admitted.
			if err := hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", clusterID)); err != nil {
				t.Fatalf("admitted AX grant refused on target cluster %s: %v", clusterID, err)
			}

			// 2. Cluster-A grant is refused on Cluster-B.
			assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", testOtherID)))

			// 3. Namespace-bound grant admits only its namespace.
			scoped := grant
			scoped.Namespace = "default"
			lookup.grants[actorUID] = scoped
			if err := hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", clusterID)); err != nil {
				t.Fatalf("namespace-scoped AX grant refused on allowed namespace: %v", err)
			}
			assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/chat/pods", actorUser, actorUID, "jwt", clusterID)))
			lookup.grants[actorUID] = grant

			// 4. Protected control-plane namespaces block pods/log reads.
			for _, protectedPath := range []string{
				"/api/v1/namespaces/kubeagents-system/pods/platform-agent-0/log",
				"/api/v1/namespaces/ax-system/pods/ax-server-0/log",
				"/api/v1/namespaces/ate-system/pods/atenet-router-0/log",
			} {
				assertLogReadRefused(t, hook(axTestAttrs(protectedPath, actorUser, actorUID, "jwt", clusterID)), messageLogNamespace, "")
			}

			// 5. Unready watcher fails closed.
			lookup.ready = false
			assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", clusterID)))
			lookup.ready = true

			// 6. Expired grant fails closed.
			currentNow = grant.ExpiresAt
			assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", clusterID)))
			currentNow = now

			// 7. Revoked grant fails closed.
			delete(lookup.grants, actorUID)
			assertAXGrantRefused(t, hook(axTestAttrs("/api/v1/namespaces/default/pods", actorUser, actorUID, "jwt", clusterID)))
		})
	}

	if admitted == 0 || refused == 0 || expiredStrict == 0 || permitsCovered == 0 {
		t.Errorf("fixture coverage: admitted=%d refused=%d expiredStrict=%d permitsCovered=%d (want all > 0)",
			admitted, refused, expiredStrict, permitsCovered)
	}
	if total := admitted + refused + expiredStrict; total != len(file.Cases) {
		t.Errorf("processed %d cases, want %d", total, len(file.Cases))
	}
}
