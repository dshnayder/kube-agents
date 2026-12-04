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
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentv1alpha1 "github.com/gke-labs/kube-agents/k8s-operator/api/v1alpha1"
)

type fakeAXTaskClient struct {
	mu          sync.Mutex
	tasks       map[string]*AXTask
	deleted     []string
	created     []*AXTask
	getOverride func(atespace, name string, current *AXTask) (*AXTask, error)
}

func newFakeAXTaskClient(tasks ...*AXTask) *fakeAXTaskClient {
	m := make(map[string]*AXTask, len(tasks))
	for _, task := range tasks {
		m[task.Atespace+"/"+task.Name] = cloneAXTask(task)
	}
	return &fakeAXTaskClient{tasks: m}
}

func cloneAXTask(t *AXTask) *AXTask {
	if t == nil {
		return nil
	}
	labels := make(map[string]string, len(t.Labels))
	for k, v := range t.Labels {
		labels[k] = v
	}
	return &AXTask{
		Atespace:    t.Atespace,
		Name:        t.Name,
		Labels:      labels,
		GatewayName: t.GatewayName,
		State:       t.State,
		RawSpec:     append([]byte(nil), t.RawSpec...),
	}
}

func (f *fakeAXTaskClient) ListTasks(_ context.Context, atespace string) ([]*AXTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*AXTask
	for _, t := range f.tasks {
		if t.Atespace == atespace {
			out = append(out, cloneAXTask(t))
		}
	}
	return out, nil
}

func (f *fakeAXTaskClient) GetTask(_ context.Context, atespace, name string) (*AXTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[atespace+"/"+name]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	if f.getOverride != nil {
		return f.getOverride(atespace, name, cloneAXTask(t))
	}
	return cloneAXTask(t), nil
}

func (f *fakeAXTaskClient) DeleteTask(_ context.Context, atespace, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := atespace + "/" + name
	if _, ok := f.tasks[key]; !ok {
		return status.Error(codes.NotFound, "not found")
	}
	delete(f.tasks, key)
	f.deleted = append(f.deleted, key)
	return nil
}

func (f *fakeAXTaskClient) CreateTask(_ context.Context, task *AXTask) (*AXTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := task.Atespace + "/" + task.Name
	if _, exists := f.tasks[key]; exists {
		return nil, status.Error(codes.AlreadyExists, "already exists")
	}
	stored := cloneAXTask(task)
	stored.State = axTaskStateSuspended
	f.tasks[key] = stored
	f.created = append(f.created, cloneAXTask(stored))
	return cloneAXTask(stored), nil
}

func newTestAXAgent() *agentv1alpha1.PlatformAgent {
	return &agentv1alpha1.PlatformAgent{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "platform-agent",
			Namespace:  "kubeagents-system",
			Generation: 3,
		},
		Spec: agentv1alpha1.PlatformAgentSpec{
			ExecutionBackend: agentv1alpha1.ExecutionBackendAX,
			AX: &agentv1alpha1.AXBackendSpec{
				Atespace:         "default",
				AgentGatewayName: "kube-agents-agent-gw",
			},
		},
	}
}

func TestAXGatewaySpecHashDeterministicAndSensitive(t *testing.T) {
	agent := newTestAXAgent()
	base := buildDesiredAXGatewaySpec(agent)
	h1 := gatewaySpecHash(base)
	h2 := gatewaySpecHash(base)
	if h1 != h2 {
		t.Fatalf("gatewaySpecHash not deterministic: %q != %q", h1, h2)
	}
	if len(h1) != 32 {
		t.Fatalf("len(gatewaySpecHash) = %d, want 32", len(h1))
	}

	// Hostname change produces a different hash.
	hostMut := buildDesiredAXGatewaySpec(agent)
	hostMut.Egress[0].Hostnames = append(hostMut.Egress[0].Hostnames, "extra.example.com")
	if got := gatewaySpecHash(hostMut); got == h1 {
		t.Fatalf("expected hostname change to change gatewaySpecHash")
	}

	// Port change produces a different hash.
	portMut := buildDesiredAXGatewaySpec(agent)
	portMut.Egress[1].Ports = []int32{9443}
	if got := gatewaySpecHash(portMut); got == h1 {
		t.Fatalf("expected port change to change gatewaySpecHash")
	}

	// Header / credential URI change produces a different hash.
	headerMut := buildDesiredAXGatewaySpec(agent)
	headerMut.Egress[0].ReplaceHeaders[0].CredentialURI = "ate-secret://k8s.io/default/kubeagents-system/rotated/api-key"
	if got := gatewaySpecHash(headerMut); got == h1 {
		t.Fatalf("expected credential header change to change gatewaySpecHash")
	}

	// Ingress rule addition produces a different hash.
	ingressMut := buildDesiredAXGatewaySpec(agent)
	ingressMut.Ingress = []axIngressRule{{Protocol: "https", Hostnames: []string{"agent.internal"}, Ports: []int32{443}}}
	if got := gatewaySpecHash(ingressMut); got == h1 {
		t.Fatalf("expected ingress rule change to change gatewaySpecHash")
	}
}

func TestAXGatewayDriftRecreatesSuspendedTask(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	ctx := context.Background()
	agent := newTestAXAgent()
	desiredHash := gatewaySpecHash(buildDesiredAXGatewaySpec(agent))

	rawSpec := []byte("opaque-task-spec-bytes")
	fakeAX := newFakeAXTaskClient(
		&AXTask{
			Atespace:    "default",
			Name:        "platform-agent-s-abc123def456",
			GatewayName: "kube-agents-agent-gw",
			State:       axTaskStateSuspended,
			Labels: map[string]string{
				"kube-agents.gke.io/managed-by": "hermes-bridge",
				axGatewayHashLabelKey:           "stale-hash-0000",
			},
			RawSpec: rawSpec,
		},
		&AXTask{
			Atespace:    "default",
			Name:        "unrelated-task",
			GatewayName: "other-gateway",
			State:       axTaskStateSuspended,
			Labels: map[string]string{
				axGatewayHashLabelKey: "stale-hash-0000",
			},
		},
	)

	r := &PlatformAgentReconciler{AXTaskClient: fakeAX}
	res := r.reconcileAXMode(ctx, agent)

	if res.requeue != 0 {
		t.Fatalf("requeue = %v, want 0", res.requeue)
	}
	if res.condition == nil || res.condition.Type != axGatewayDriftedCondition ||
		res.condition.Status != metav1.ConditionFalse || res.condition.Reason != reasonAXGatewaySynced {
		t.Fatalf("unexpected condition: %+v", res.condition)
	}
	if len(fakeAX.deleted) != 1 || fakeAX.deleted[0] != "default/platform-agent-s-abc123def456" {
		t.Fatalf("deleted = %v, want [default/platform-agent-s-abc123def456]", fakeAX.deleted)
	}
	if len(fakeAX.created) != 1 {
		t.Fatalf("created count = %d, want 1", len(fakeAX.created))
	}
	recreated := fakeAX.created[0]
	if recreated.Labels[axGatewayHashLabelKey] != desiredHash {
		t.Fatalf("recreated gateway-hash = %q, want %q", recreated.Labels[axGatewayHashLabelKey], desiredHash)
	}
	if recreated.Labels["kube-agents.gke.io/managed-by"] != "hermes-bridge" {
		t.Fatalf("expected existing labels to be preserved, got %v", recreated.Labels)
	}
	if string(recreated.RawSpec) != string(rawSpec) {
		t.Fatalf("expected RawSpec to be preserved, got %q", string(recreated.RawSpec))
	}
	if _, ok := fakeAX.tasks["default/unrelated-task"]; !ok {
		t.Fatalf("unrelated task on another gateway should not have been deleted")
	}
}

func TestAXGatewayDriftRunningTaskPendingDrainThenRecreatesOnSuspend(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	ctx := context.Background()
	agent := newTestAXAgent()
	desiredHash := gatewaySpecHash(buildDesiredAXGatewaySpec(agent))

	scheme := runtime.NewScheme()
	if err := agentv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentv1alpha1.PlatformAgent{}).
		WithObjects(agent.DeepCopy()).
		Build()

	fakeAX := newFakeAXTaskClient(
		&AXTask{
			Atespace:    "default",
			Name:        "platform-agent-s-running0001",
			GatewayName: "kube-agents-agent-gw",
			State:       axTaskStateRunning,
			Labels: map[string]string{
				axGatewayHashLabelKey: "old-hash-1111",
			},
		},
		&AXTask{
			Atespace:    "default",
			Name:        "platform-agent-s-starting002",
			GatewayName: "kube-agents-agent-gw",
			State:       axTaskStateResuming,
			Labels: map[string]string{
				axGatewayHashLabelKey: "old-hash-1111",
			},
		},
	)

	r := &PlatformAgentReconciler{
		Client:       k8sClient,
		Scheme:       scheme,
		AXTaskClient: fakeAX,
	}

	// Pass 1: tasks are active -> must NOT be killed, condition True, requeue 15s.
	res1 := r.reconcileAXMode(ctx, agent)
	if len(fakeAX.deleted) != 0 || len(fakeAX.created) != 0 {
		t.Fatalf("active drifted tasks must not be killed: deleted=%v created=%d", fakeAX.deleted, len(fakeAX.created))
	}
	if res1.requeue != axGatewayDriftRequeueInterval {
		t.Fatalf("requeue = %v, want %v", res1.requeue, axGatewayDriftRequeueInterval)
	}
	if res1.condition == nil || res1.condition.Status != metav1.ConditionTrue ||
		res1.condition.Reason != reasonAXGatewayRevisionPendingDrain ||
		!strings.Contains(res1.condition.Message, "2 active AX task(s)") {
		t.Fatalf("unexpected pending-drain condition: %+v", res1.condition)
	}

	// Persist condition via syncAXGatewayDrifted and verify on stored CR.
	stored := &agentv1alpha1.PlatformAgent{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, stored); err != nil {
		t.Fatalf("Get PlatformAgent: %v", err)
	}
	if err := r.syncAXGatewayDrifted(ctx, stored, res1.condition); err != nil {
		t.Fatalf("syncAXGatewayDrifted (True): %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, stored); err != nil {
		t.Fatalf("Get PlatformAgent after update: %v", err)
	}
	cond := meta.FindStatusCondition(stored.Status.Conditions, axGatewayDriftedCondition)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reasonAXGatewayRevisionPendingDrain {
		t.Fatalf("stored AXGatewayDrifted condition = %+v, want True/GatewayRevisionPendingDrain", cond)
	}

	// Transition both tasks to SUSPENDED -> next reconcile recreates them and clears condition.
	fakeAX.mu.Lock()
	fakeAX.tasks["default/platform-agent-s-running0001"].State = axTaskStateSuspended
	fakeAX.tasks["default/platform-agent-s-starting002"].State = axTaskStateSuspended
	fakeAX.mu.Unlock()

	res2 := r.reconcileAXMode(ctx, stored)
	if res2.requeue != 0 {
		t.Fatalf("requeue after suspend = %v, want 0", res2.requeue)
	}
	if res2.condition == nil || res2.condition.Status != metav1.ConditionFalse || res2.condition.Reason != reasonAXGatewaySynced {
		t.Fatalf("unexpected synced condition: %+v", res2.condition)
	}
	if len(fakeAX.deleted) != 2 || len(fakeAX.created) != 2 {
		t.Fatalf("expected 2 recreated tasks, got deleted=%d created=%d", len(fakeAX.deleted), len(fakeAX.created))
	}
	for _, name := range []string{"default/platform-agent-s-running0001", "default/platform-agent-s-starting002"} {
		if got := fakeAX.tasks[name].Labels[axGatewayHashLabelKey]; got != desiredHash {
			t.Fatalf("task %s gateway-hash = %q, want %q", name, got, desiredHash)
		}
	}

	if err := r.syncAXGatewayDrifted(ctx, stored, res2.condition); err != nil {
		t.Fatalf("syncAXGatewayDrifted (False): %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: agent.Name, Namespace: agent.Namespace}, stored); err != nil {
		t.Fatalf("Get PlatformAgent after clear: %v", err)
	}
	cond = meta.FindStatusCondition(stored.Status.Conditions, axGatewayDriftedCondition)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonAXGatewaySynced {
		t.Fatalf("stored AXGatewayDrifted condition after clear = %+v, want False/GatewaySynced", cond)
	}
}

func TestAXGatewayDriftSkipsTaskResumedBeforeDelete(t *testing.T) {
	t.Setenv("AX_ENABLED", "true")
	ctx := context.Background()
	agent := newTestAXAgent()

	fakeAX := newFakeAXTaskClient(&AXTask{
		Atespace:    "default",
		Name:        "platform-agent-s-race0001",
		GatewayName: "kube-agents-agent-gw",
		State:       axTaskStateSuspended,
		Labels:      map[string]string{axGatewayHashLabelKey: "old-hash"},
	})
	fakeAX.getOverride = func(_, _ string, current *AXTask) (*AXTask, error) {
		current.State = axTaskStateRunning
		return current, nil
	}

	r := &PlatformAgentReconciler{AXTaskClient: fakeAX}
	res := r.reconcileAXMode(ctx, agent)
	if len(fakeAX.deleted) != 0 {
		t.Fatalf("task that resumed before delete must not be deleted: %v", fakeAX.deleted)
	}
	if res.requeue != axGatewayDriftRequeueInterval {
		t.Fatalf("requeue = %v, want %v", res.requeue, axGatewayDriftRequeueInterval)
	}
	if res.condition == nil || res.condition.Status != metav1.ConditionTrue || res.condition.Reason != reasonAXGatewayRevisionPendingDrain {
		t.Fatalf("unexpected condition: %+v", res.condition)
	}
}

func TestAXGatewayWireCodecRoundTrip(t *testing.T) {
	var gwRef []byte
	gwRef = protowire.AppendTag(gwRef, 1, protowire.BytesType)
	gwRef = protowire.AppendString(gwRef, "kube-agents-agent-gw")
	var specBytes []byte
	specBytes = protowire.AppendTag(specBytes, 8, protowire.BytesType)
	specBytes = protowire.AppendBytes(specBytes, gwRef)
	// Add a session_id field (field 9) to verify opaque preservation.
	specBytes = protowire.AppendTag(specBytes, 9, protowire.BytesType)
	specBytes = protowire.AppendString(specBytes, "session-42")

	in := &AXTask{
		Atespace:    "default",
		Name:        "platform-agent-s-1234",
		GatewayName: "kube-agents-agent-gw",
		Labels: map[string]string{
			axGatewayHashLabelKey:           "0123456789abcdef0123456789abcdef",
			"kube-agents.gke.io/managed-by": "hermes-bridge",
		},
		RawSpec: specBytes,
	}
	encoded := encodeAXTask(in)
	// Append TaskStatus (field 5) with state = TASK_STATE_SUSPENDED (4).
	var statusBytes []byte
	statusBytes = protowire.AppendTag(statusBytes, 5, protowire.VarintType)
	statusBytes = protowire.AppendVarint(statusBytes, uint64(axTaskStateSuspended))
	encoded = protowire.AppendTag(encoded, 5, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, statusBytes)

	var listResp []byte
	listResp = protowire.AppendTag(listResp, 1, protowire.BytesType)
	listResp = protowire.AppendBytes(listResp, encoded)
	listResp = protowire.AppendTag(listResp, 2, protowire.BytesType)
	listResp = protowire.AppendString(listResp, "next-page")

	tasks, nextToken, err := decodeListTasksResponse(listResp)
	if err != nil {
		t.Fatalf("decodeListTasksResponse: %v", err)
	}
	if nextToken != "next-page" {
		t.Fatalf("nextToken = %q, want next-page", nextToken)
	}
	if len(tasks) != 1 {
		t.Fatalf("len(tasks) = %d, want 1", len(tasks))
	}
	got := tasks[0]
	if got.Atespace != in.Atespace || got.Name != in.Name || got.GatewayName != in.GatewayName || got.State != axTaskStateSuspended {
		t.Fatalf("decoded task mismatch: %+v", got)
	}
	if got.Labels[axGatewayHashLabelKey] != in.Labels[axGatewayHashLabelKey] {
		t.Fatalf("decoded gateway-hash = %q, want %q", got.Labels[axGatewayHashLabelKey], in.Labels[axGatewayHashLabelKey])
	}
	if string(got.RawSpec) != string(specBytes) {
		t.Fatalf("decoded RawSpec mismatch")
	}
}
