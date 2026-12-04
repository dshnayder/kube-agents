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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentv1alpha1 "github.com/gke-labs/kube-agents/k8s-operator/api/v1alpha1"
)

const (
	axGatewayHashLabelKey               = "kube-agents.gke.io/gateway-hash"
	axGatewayDriftedCondition           = "AXGatewayDrifted"
	reasonAXGatewayRevisionPendingDrain = "GatewayRevisionPendingDrain"
	reasonAXGatewaySynced               = "GatewaySynced"
	axGatewayDriftRequeueInterval       = 15 * time.Second
	axGatewayRPCTimeout                 = 10 * time.Second
	axGatewayMutateRPCTimeout           = 30 * time.Second
	axListTasksPageSize                 = int32(500)

	axActorJWTExpirationSecs  = int64(900)
	axCredentialProxyAudience = "kubeagents-credential-proxy"
)

// axGatewayDriftRemoved signals syncAXGatewayDrifted to remove the condition
// when the PlatformAgent does not use the AX execution backend.
var axGatewayDriftRemoved = &metav1.Condition{Type: axGatewayDriftedCondition}

// axGatewaySpec is the canonical representation of an AX Gateway specification
// hashed by gatewaySpecHash. Field names and JSON tags match a2a/axexec so the
// operator and all task creators produce identical SHA-256 digests.
type axGatewaySpec struct {
	Egress  []axEgressRule  `json:"egress,omitempty"`
	Ingress []axIngressRule `json:"ingress,omitempty"`
}

type axEgressRule struct {
	Protocol       string            `json:"protocol"`
	Hostnames      []string          `json:"hostnames,omitempty"`
	Ports          []int32           `json:"ports,omitempty"`
	ReplaceHeaders []axHeaderReplace `json:"replace_headers,omitempty"`
}

type axIngressRule struct {
	Protocol  string   `json:"protocol"`
	Hostnames []string `json:"hostnames,omitempty"`
	Ports     []int32  `json:"ports,omitempty"`
}

type axHeaderReplace struct {
	Header        string      `json:"header"`
	Prefix        string      `json:"prefix,omitempty"`
	CredentialURI string      `json:"credential_uri,omitempty"`
	ActorJWT      *axActorJWT `json:"actor_jwt,omitempty"`
}

type axActorJWT struct {
	Audiences         []string `json:"audiences,omitempty"`
	ExpirationSeconds int64    `json:"expiration_seconds,omitempty"`
}

// buildDesiredAXGatewaySpec constructs the desired AX Gateway rules for agent.
func buildDesiredAXGatewaySpec(agent *agentv1alpha1.PlatformAgent) axGatewaySpec {
	ns := agent.Namespace
	kubeProxySvc := kubeProxyName(agent)
	credProxySvc := agent.Name + "-credential-proxy"

	inferenceRule := axEgressRule{
		Protocol: "http",
		Hostnames: []string{
			inferenceGatewayServiceName + "." + ns + ".svc.cluster.local",
			inferenceGatewayServiceName + "." + ns + ".svc",
		},
		Ports: []int32{80},
	}
	if credURI := strings.TrimSpace(axInferenceCredentialURI(agent)); credURI != "" {
		inferenceRule.ReplaceHeaders = []axHeaderReplace{{
			Header:        "x-goog-api-key",
			CredentialURI: credURI,
		}}
	}

	kubeProxyRule := axEgressRule{
		Protocol: "https",
		Hostnames: []string{
			kubeProxySvc + "." + ns + ".svc",
			kubeProxySvc + "." + ns + ".svc.cluster.local",
		},
		Ports: []int32{kubeProxyPort},
		ReplaceHeaders: []axHeaderReplace{{
			Header: "Authorization",
			Prefix: "Bearer ",
			ActorJWT: &axActorJWT{
				Audiences:         []string{axKubeProxyServiceURL(agent)},
				ExpirationSeconds: axActorJWTExpirationSecs,
			},
		}},
	}

	credProxyRule := axEgressRule{
		Protocol: "https",
		Hostnames: []string{
			credProxySvc + "." + ns + ".svc",
			credProxySvc + "." + ns + ".svc.cluster.local",
		},
		Ports: []int32{credentialProxyTLSPort},
		ReplaceHeaders: []axHeaderReplace{{
			Header: "Authorization",
			Prefix: "Bearer ",
			ActorJWT: &axActorJWT{
				Audiences:         []string{axCredentialProxyAudience},
				ExpirationSeconds: axActorJWTExpirationSecs,
			},
		}},
	}

	return axGatewaySpec{
		Egress: []axEgressRule{inferenceRule, kubeProxyRule, credProxyRule},
	}
}

// gatewaySpecHash returns a deterministic 32-character lowercase hex SHA-256
// digest over the desired AX Gateway rules (egress, ingress, and headers).
func gatewaySpecHash(spec axGatewaySpec) string {
	raw, _ := json.Marshal(spec)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// AXTaskState mirrors ax.v1alpha1.TaskState enum numbers.
type AXTaskState int32

const (
	axTaskStateUnspecified AXTaskState = 0
	axTaskStateResuming    AXTaskState = 1
	axTaskStateRunning     AXTaskState = 2
	axTaskStateSuspending  AXTaskState = 3
	axTaskStateSuspended   AXTaskState = 4
	axTaskStateCrashed     AXTaskState = 5
	axTaskStateDeleting    AXTaskState = 6
	axTaskStateReverting   AXTaskState = 7
)

func (s AXTaskState) isIdleForRecreate() bool {
	return s == axTaskStateSuspended || s == axTaskStateCrashed || s == axTaskStateUnspecified
}

func (s AXTaskState) isActiveForDrain() bool {
	return s == axTaskStateRunning || s == axTaskStateResuming || s == axTaskStateSuspending || s == axTaskStateReverting
}

// AXTask is the subset of ax.v1alpha1.Task fields used by Gateway drift reconciliation.
type AXTask struct {
	Atespace    string
	Name        string
	Labels      map[string]string
	GatewayName string
	State       AXTaskState
	// RawSpec preserves the protobuf-encoded ax.v1alpha1.TaskSpec so recreating
	// a drifted task retains profile, env, workspace, debug, gateway, and session_id.
	RawSpec []byte
}

// AXTaskClient talks to ax-server for Gateway drift detection and task recreation.
type AXTaskClient interface {
	ListTasks(ctx context.Context, atespace string) ([]*AXTask, error)
	GetTask(ctx context.Context, atespace, name string) (*AXTask, error)
	DeleteTask(ctx context.Context, atespace, name string) error
	CreateTask(ctx context.Context, task *AXTask) (*AXTask, error)
}

type axGatewayDriftResult struct {
	condition *metav1.Condition
	requeue   time.Duration
}

// reconcileAXMode checks AX tasks bound to agent's Gateway for spec hash drift.
// Idle drifted tasks are deleted and recreated immediately on the current
// Gateway revision. Running drifted tasks are left uninterrupted while
// AXGatewayDrifted=True requests a requeue until they suspend.
func (r *PlatformAgentReconciler) reconcileAXMode(ctx context.Context, agent *agentv1alpha1.PlatformAgent) axGatewayDriftResult {
	if !effectiveAXEnabled(agent) {
		return axGatewayDriftResult{condition: axGatewayDriftRemoved}
	}
	if r.AXTaskClient == nil {
		return axGatewayDriftResult{}
	}

	gatewayName := axAgentGatewayNameFor(agent)
	if gatewayName == "" {
		return axGatewayDriftResult{
			condition: &metav1.Condition{
				Type:    axGatewayDriftedCondition,
				Status:  metav1.ConditionFalse,
				Reason:  reasonAXGatewaySynced,
				Message: "No AX Gateway is configured for this PlatformAgent",
			},
		}
	}

	log := logf.FromContext(ctx)
	atespace := axAtespaceFor(agent)
	desiredHash := gatewaySpecHash(buildDesiredAXGatewaySpec(agent))

	tasks, err := r.AXTaskClient.ListTasks(ctx, atespace)
	if err != nil {
		log.Info("WARNING: failed to list AX tasks for Gateway drift check; will retry",
			"atespace", atespace, "gateway", gatewayName, "error", err)
		return axGatewayDriftResult{requeue: axGatewayDriftRequeueInterval}
	}

	var activeDrifted int
	var recreateErrors int
	var recreated int

	for _, task := range tasks {
		if task == nil || task.Name == "" {
			continue
		}
		if task.GatewayName != gatewayName || task.State == axTaskStateDeleting {
			continue
		}
		if task.Labels[axGatewayHashLabelKey] == desiredHash {
			continue
		}

		if task.State.isActiveForDrain() {
			activeDrifted++
			continue
		}
		if !task.State.isIdleForRecreate() {
			continue
		}

		// Re-check live state before deleting to avoid interrupting a task that
		// resumed between ListTasks and DeleteTask.
		live, getErr := r.AXTaskClient.GetTask(ctx, atespace, task.Name)
		if getErr != nil {
			if status.Code(getErr) == codes.NotFound {
				continue
			}
			log.Info("WARNING: failed to re-read drifted AX task before recreate",
				"atespace", atespace, "task", task.Name, "error", getErr)
			recreateErrors++
			continue
		}
		if live == nil || live.State == axTaskStateDeleting || live.Labels[axGatewayHashLabelKey] == desiredHash {
			continue
		}
		if live.State.isActiveForDrain() {
			activeDrifted++
			continue
		}

		if err := r.AXTaskClient.DeleteTask(ctx, atespace, live.Name); err != nil && status.Code(err) != codes.NotFound {
			log.Info("WARNING: failed to delete drifted idle AX task",
				"atespace", atespace, "task", live.Name, "error", err)
			recreateErrors++
			continue
		}

		nextLabels := make(map[string]string, len(live.Labels)+1)
		for k, v := range live.Labels {
			nextLabels[k] = v
		}
		nextLabels[axGatewayHashLabelKey] = desiredHash

		replacement := &AXTask{
			Atespace:    atespace,
			Name:        live.Name,
			Labels:      nextLabels,
			GatewayName: live.GatewayName,
			RawSpec:     append([]byte(nil), live.RawSpec...),
		}
		if _, err := r.AXTaskClient.CreateTask(ctx, replacement); err != nil && status.Code(err) != codes.AlreadyExists {
			log.Info("WARNING: failed to recreate drifted AX task",
				"atespace", atespace, "task", live.Name, "error", err)
			recreateErrors++
			continue
		}
		recreated++
	}

	if recreated > 0 {
		log.Info("Recreated drifted idle AX tasks on current Gateway revision",
			"atespace", atespace, "gateway", gatewayName, "gatewayHash", desiredHash, "count", recreated)
	}

	if activeDrifted > 0 {
		return axGatewayDriftResult{
			condition: &metav1.Condition{
				Type:   axGatewayDriftedCondition,
				Status: metav1.ConditionTrue,
				Reason: reasonAXGatewayRevisionPendingDrain,
				Message: fmt.Sprintf("%d active AX task(s) are bound to a previous Gateway revision and will be recreated after suspend",
					activeDrifted),
			},
			requeue: axGatewayDriftRequeueInterval,
		}
	}

	if recreateErrors > 0 {
		return axGatewayDriftResult{requeue: axGatewayDriftRequeueInterval}
	}

	return axGatewayDriftResult{
		condition: &metav1.Condition{
			Type:    axGatewayDriftedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  reasonAXGatewaySynced,
			Message: "All bound AX tasks match the current Gateway specification",
		},
	}
}

func (r *PlatformAgentReconciler) syncAXGatewayDrifted(ctx context.Context, agent *agentv1alpha1.PlatformAgent, verdict *metav1.Condition) error {
	if verdict == nil {
		return nil
	}
	var condition metav1.Condition
	if verdict != axGatewayDriftRemoved {
		condition = *verdict
		condition.ObservedGeneration = agent.Generation
		condition.LastTransitionTime = metav1.Now()
	}
	apply := func(a *agentv1alpha1.PlatformAgent) bool {
		if verdict == axGatewayDriftRemoved {
			return meta.RemoveStatusCondition(&a.Status.Conditions, axGatewayDriftedCondition)
		}
		return meta.SetStatusCondition(&a.Status.Conditions, condition)
	}
	if !apply(agent) {
		return nil
	}
	err := r.Status().Update(ctx, agent)
	if !apierrors.IsConflict(err) {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &agentv1alpha1.PlatformAgent{}
		if err := r.a2aReader().Get(ctx, client.ObjectKeyFromObject(agent), live); err != nil {
			return err
		}
		if !apply(live) {
			return nil
		}
		return r.Status().Update(ctx, live)
	})
}

// NewDefaultAXTaskClient returns a lazy-dialing gRPC client for ax-server
// configured from AX_SERVER_ADDR (defaulting to ax-server.ax-system.svc.cluster.local:8080).
func NewDefaultAXTaskClient() AXTaskClient {
	return newGRPCAXTaskClient(axServerAddr())
}

// grpcAXTaskClient speaks the ax.v1alpha1.AX gRPC wire protocol directly using
// protowire so k8s-operator does not require conflicting upstream apimachinery versions.
type grpcAXTaskClient struct {
	addr string

	mu   sync.Mutex
	conn *grpc.ClientConn
}

func newGRPCAXTaskClient(addr string) *grpcAXTaskClient {
	trimmed := strings.TrimSpace(addr)
	trimmed = strings.TrimPrefix(trimmed, "http://")
	trimmed = strings.TrimPrefix(trimmed, "https://")
	return &grpcAXTaskClient{addr: strings.TrimSpace(trimmed)}
}

func (c *grpcAXTaskClient) getConn() (*grpc.ClientConn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		return c.conn, nil
	}
	if c.addr == "" {
		return nil, fmt.Errorf("ax-server address is empty")
	}
	conn, err := grpc.NewClient(c.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial ax-server %q: %w", c.addr, err)
	}
	c.conn = conn
	return conn, nil
}

type rawProtoFrame struct {
	data []byte
}

type rawProtoCodec struct{}

func (rawProtoCodec) Marshal(v any) ([]byte, error) {
	frame, ok := v.(*rawProtoFrame)
	if !ok {
		return nil, fmt.Errorf("unexpected rawProtoFrame type %T", v)
	}
	return frame.data, nil
}

func (rawProtoCodec) Unmarshal(data []byte, v any) error {
	frame, ok := v.(*rawProtoFrame)
	if !ok {
		return fmt.Errorf("unexpected rawProtoFrame type %T", v)
	}
	frame.data = append(frame.data[:0], data...)
	return nil
}

func (rawProtoCodec) Name() string { return "proto" }

func (c *grpcAXTaskClient) invoke(ctx context.Context, method string, timeout time.Duration, reqBytes []byte) ([]byte, error) {
	conn, err := c.getConn()
	if err != nil {
		return nil, err
	}
	rpcCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp := &rawProtoFrame{}
	err = conn.Invoke(rpcCtx, method, &rawProtoFrame{data: reqBytes}, resp, grpc.ForceCodec(rawProtoCodec{}))
	if err != nil {
		return nil, err
	}
	return resp.data, nil
}

func (c *grpcAXTaskClient) ListTasks(ctx context.Context, atespace string) ([]*AXTask, error) {
	var all []*AXTask
	var pageToken string
	for {
		var req []byte
		if atespace != "" {
			req = protowire.AppendTag(req, 1, protowire.BytesType)
			req = protowire.AppendString(req, atespace)
		}
		req = protowire.AppendTag(req, 2, protowire.VarintType)
		req = protowire.AppendVarint(req, uint64(axListTasksPageSize))
		if pageToken != "" {
			req = protowire.AppendTag(req, 3, protowire.BytesType)
			req = protowire.AppendString(req, pageToken)
		}

		raw, err := c.invoke(ctx, "/ax.v1alpha1.AX/ListTasks", axGatewayRPCTimeout, req)
		if err != nil {
			return nil, err
		}
		tasks, nextToken, err := decodeListTasksResponse(raw)
		if err != nil {
			return nil, err
		}
		all = append(all, tasks...)
		if nextToken == "" {
			return all, nil
		}
		pageToken = nextToken
	}
}

func (c *grpcAXTaskClient) GetTask(ctx context.Context, atespace, name string) (*AXTask, error) {
	raw, err := c.invoke(ctx, "/ax.v1alpha1.AX/GetTask", axGatewayRPCTimeout, encodeNameRequest(atespace, name))
	if err != nil {
		return nil, err
	}
	return decodeAXTask(raw)
}

func (c *grpcAXTaskClient) DeleteTask(ctx context.Context, atespace, name string) error {
	_, err := c.invoke(ctx, "/ax.v1alpha1.AX/DeleteTask", axGatewayMutateRPCTimeout, encodeNameRequest(atespace, name))
	return err
}

func (c *grpcAXTaskClient) CreateTask(ctx context.Context, task *AXTask) (*AXTask, error) {
	taskBytes := encodeAXTask(task)
	var req []byte
	req = protowire.AppendTag(req, 1, protowire.BytesType)
	req = protowire.AppendBytes(req, taskBytes)
	raw, err := c.invoke(ctx, "/ax.v1alpha1.AX/CreateTask", axGatewayMutateRPCTimeout, req)
	if err != nil {
		return nil, err
	}
	return decodeAXTask(raw)
}

func encodeNameRequest(atespace, name string) []byte {
	var b []byte
	if atespace != "" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, atespace)
	}
	if name != "" {
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		b = protowire.AppendString(b, name)
	}
	return b
}

func encodeAXTask(task *AXTask) []byte {
	var metaBytes []byte
	if task.Name != "" {
		metaBytes = protowire.AppendTag(metaBytes, 1, protowire.BytesType)
		metaBytes = protowire.AppendString(metaBytes, task.Name)
	}
	if task.Atespace != "" {
		metaBytes = protowire.AppendTag(metaBytes, 2, protowire.BytesType)
		metaBytes = protowire.AppendString(metaBytes, task.Atespace)
	}
	for k, v := range task.Labels {
		var entry []byte
		entry = protowire.AppendTag(entry, 1, protowire.BytesType)
		entry = protowire.AppendString(entry, k)
		entry = protowire.AppendTag(entry, 2, protowire.BytesType)
		entry = protowire.AppendString(entry, v)
		metaBytes = protowire.AppendTag(metaBytes, 5, protowire.BytesType)
		metaBytes = protowire.AppendBytes(metaBytes, entry)
	}

	var out []byte
	out = protowire.AppendTag(out, 3, protowire.BytesType)
	out = protowire.AppendBytes(out, metaBytes)
	if len(task.RawSpec) > 0 {
		out = protowire.AppendTag(out, 4, protowire.BytesType)
		out = protowire.AppendBytes(out, task.RawSpec)
	} else if task.GatewayName != "" {
		var gwRef []byte
		gwRef = protowire.AppendTag(gwRef, 1, protowire.BytesType)
		gwRef = protowire.AppendString(gwRef, task.GatewayName)
		var specBytes []byte
		specBytes = protowire.AppendTag(specBytes, 8, protowire.BytesType)
		specBytes = protowire.AppendBytes(specBytes, gwRef)
		out = protowire.AppendTag(out, 4, protowire.BytesType)
		out = protowire.AppendBytes(out, specBytes)
	}
	return out
}

func decodeListTasksResponse(b []byte) ([]*AXTask, string, error) {
	var tasks []*AXTask
	var nextToken string
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, "", protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, "", protowire.ParseError(m)
			}
			b = b[m:]
			task, err := decodeAXTask(v)
			if err != nil {
				return nil, "", err
			}
			tasks = append(tasks, task)
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return nil, "", protowire.ParseError(m)
			}
			b = b[m:]
			nextToken = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return nil, "", protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return tasks, nextToken, nil
}

func decodeAXTask(b []byte) (*AXTask, error) {
	task := &AXTask{Labels: make(map[string]string)}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
			if err := decodeAXObjectMeta(v, task); err != nil {
				return nil, err
			}
		case num == 4 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
			task.RawSpec = append([]byte(nil), v...)
			gwName, err := decodeAXTaskSpecGatewayName(v)
			if err != nil {
				return nil, err
			}
			task.GatewayName = gwName
		case num == 5 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
			st, err := decodeAXTaskStatusState(v)
			if err != nil {
				return nil, err
			}
			task.State = st
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return task, nil
}

func decodeAXObjectMeta(b []byte, task *AXTask) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			task.Name = v
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			task.Atespace = v
		case num == 5 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
			k, val, err := decodeStringMapEntry(v)
			if err != nil {
				return err
			}
			task.Labels[k] = val
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return nil
}

func decodeStringMapEntry(b []byte) (string, string, error) {
	var k, val string
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", "", protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", protowire.ParseError(m)
			}
			b = b[m:]
			k = v
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", protowire.ParseError(m)
			}
			b = b[m:]
			val = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return "", "", protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return k, val, nil
}

func decodeAXTaskSpecGatewayName(b []byte) (string, error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", protowire.ParseError(n)
		}
		b = b[n:]
		if num == 8 && typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return "", protowire.ParseError(m)
			}
			b = b[m:]
			for len(v) > 0 {
				gNum, gTyp, gn := protowire.ConsumeTag(v)
				if gn < 0 {
					return "", protowire.ParseError(gn)
				}
				v = v[gn:]
				if gNum == 1 && gTyp == protowire.BytesType {
					name, gm := protowire.ConsumeString(v)
					if gm < 0 {
						return "", protowire.ParseError(gm)
					}
					return name, nil
				}
				gm := protowire.ConsumeFieldValue(gNum, gTyp, v)
				if gm < 0 {
					return "", protowire.ParseError(gm)
				}
				v = v[gm:]
			}
			return "", nil
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return "", protowire.ParseError(m)
		}
		b = b[m:]
	}
	return "", nil
}

func decodeAXTaskStatusState(b []byte) (AXTaskState, error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return axTaskStateUnspecified, protowire.ParseError(n)
		}
		b = b[n:]
		if num == 5 && typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return axTaskStateUnspecified, protowire.ParseError(m)
			}
			return AXTaskState(v), nil
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return axTaskStateUnspecified, protowire.ParseError(m)
		}
		b = b[m:]
	}
	return axTaskStateUnspecified, nil
}
