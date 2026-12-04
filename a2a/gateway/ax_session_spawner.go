package gateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/nats-io/nats.go/jetstream"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/gke-labs/kube-agents/a2a/axexec"
	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/lib"
	"github.com/gke-labs/kube-agents/a2a/lib/chatanswer"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
	"github.com/gke-labs/kube-agents/a2a/lib/persona/toolgrant"
)

const (
	// SessionExecutorPods runs each session inside a Kubernetes Pod.
	SessionExecutorPods = "pods"
	// SessionExecutorAX runs each session inside a 1:1 AX Task over atenet-router.
	SessionExecutorAX = "ax"

	axGatewayManagedByValue   = "a2a-gateway"
	axSessionBaseTaskName     = "session"
	axSessionProfileName      = "session"
	axSessionAgentType        = "session"
	axLabelSessionPod         = "kube-agents.gke.io/session-pod"
	axLabelSessionKey         = "kube-agents.gke.io/session-key"
	axHistoryKVPrefix         = "ax-history."
	axCoreAgentBinary         = "/usr/local/bin/core-agent-harness"
	axDefaultPersonaDir       = "/usr/share/kube-agents/persona/platform"
	axDefaultWorkdir          = "/workspace"
	axDefaultModel            = "model-default"
	axDefaultNamespace        = "kubeagents-system"
	axDefaultPlatformAgent    = "platform-agent"
	axDefaultGatewayName      = "kube-agents-agent-gw"
	axDefaultTaskCPU          = "500m"
	axDefaultTaskMemory       = "1Gi"
	axEgressCAPath            = "/run/ate/egress-trust-bundle/trust-bundle.pem"
	axTokenFile               = "/ax/token"
	axActorJWTExpirationSecs  = int64(900)
	axCredentialProxyTLSPort  = 8767
	axCredentialProxyAudience = "kubeagents-credential-proxy"
	axDefaultSessionTTL       = 24 * time.Hour
	axDefaultReapInterval     = time.Minute
	axEventPublishTimeout     = 5 * time.Second
	axGrantCleanupTimeout     = 5 * time.Second
	axSessionConsumerIdle     = 30 * time.Second
	axSessionFetchWait        = 2 * time.Second
	axSessionListPageSize     = int32(500)
	axSessionTurnQueueSize    = 16
	axSessionWatchRetryWait   = 500 * time.Millisecond
	axTasksStream             = "TASKS"
)

// AXSessionSpawnerConfig configures AXSessionSpawner.
type AXSessionSpawnerConfig struct {
	AXServerAddr           string
	RouterAddr             string
	RouterServerName       string
	CAFile                 string
	CertFile               string
	Insecure               bool
	Atespace               string
	AgentImage             string
	AgentGatewayName       string
	TaskCPU                string
	TaskMemory             string
	InferenceCredentialURI string
	PlatformAgentName      string
	PodNamespace           string
	Model                  string
	PersonaDir             string
	Workdir                string
	GeminiBaseURL          string
	KubeProxyURL           string
	CredentialProxyURL     string
	SessionTTL             time.Duration
	ReapInterval           time.Duration
	TaskDeadline           time.Duration
	Bus                    *lib.Client
	RuntimeStateKV         jetstream.KeyValue
	RequireGrants          bool
	Client                 *axexec.Client
	Logger                 *slog.Logger
	Now                    func() time.Time
}

func (c *AXSessionSpawnerConfig) applyDefaults() {
	if strings.TrimSpace(c.Atespace) == "" {
		c.Atespace = axexec.DefaultAtespace
	}
	if strings.TrimSpace(c.AgentGatewayName) == "" {
		c.AgentGatewayName = axDefaultGatewayName
	}
	if strings.TrimSpace(c.TaskCPU) == "" {
		c.TaskCPU = axDefaultTaskCPU
	}
	if strings.TrimSpace(c.TaskMemory) == "" {
		c.TaskMemory = axDefaultTaskMemory
	}
	if strings.TrimSpace(c.PodNamespace) == "" {
		c.PodNamespace = axDefaultNamespace
	}
	if strings.TrimSpace(c.PlatformAgentName) == "" {
		c.PlatformAgentName = axDefaultPlatformAgent
	}
	if strings.TrimSpace(c.Model) == "" {
		c.Model = axDefaultModel
	}
	if strings.TrimSpace(c.PersonaDir) == "" {
		c.PersonaDir = axDefaultPersonaDir
	}
	if strings.TrimSpace(c.Workdir) == "" {
		c.Workdir = axDefaultWorkdir
	}
	if c.SessionTTL == 0 {
		c.SessionTTL = axDefaultSessionTTL
	}
	if c.ReapInterval <= 0 {
		c.ReapInterval = axDefaultReapInterval
	}
	if c.TaskDeadline <= 0 {
		c.TaskDeadline = defaultTaskDeadline
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

type axSessionRunner struct {
	podName    string
	axTaskName string
	sessionKey string

	cancel context.CancelFunc
	done   chan struct{}

	mu                sync.Mutex
	primer            string
	actorUID          string
	activeTaskID      string
	activeCancel      context.CancelFunc
	lastTaskID        string
	lastContextID     string
	lastCorrelationID string
}

// AXSessionSpawner implements the gateway spawner interface using 1:1 AX Tasks
// and out-of-sandbox turn loops that execute core-agent-harness over atenet-router.
type AXSessionSpawner struct {
	cfg        AXSessionSpawnerConfig
	client     *axexec.Client
	ownsClient bool

	gatewayMu       sync.Mutex
	gatewaysEnsured map[string]bool

	sessionsMu sync.Mutex
	sessions   map[string]*axSessionRunner

	historyMu  sync.Mutex
	memHistory map[string][]json.RawMessage

	modelIdentityMu sync.Mutex
	modelIdentity   *axexec.ModelIdentityResolver

	reaperCancel context.CancelFunc
	reaperWG     sync.WaitGroup
}

// NewAXSessionSpawner creates an AXSessionSpawner and starts its idle session reaper.
func NewAXSessionSpawner(cfg AXSessionSpawnerConfig) (*AXSessionSpawner, error) {
	cfg.applyDefaults()
	s := &AXSessionSpawner{
		cfg:             cfg,
		gatewaysEnsured: make(map[string]bool),
		sessions:        make(map[string]*axSessionRunner),
		memHistory:      make(map[string][]json.RawMessage),
	}
	if cfg.Client != nil {
		s.client = cfg.Client
	} else {
		client, err := axexec.NewClient(axexec.Config{
			AXServerAddr:     cfg.AXServerAddr,
			RouterAddr:       cfg.RouterAddr,
			RouterServerName: cfg.RouterServerName,
			CAFile:           cfg.CAFile,
			CertFile:         cfg.CertFile,
			Insecure:         cfg.Insecure,
			Logger:           cfg.Logger,
			Now:              cfg.Now,
		})
		if err != nil {
			return nil, err
		}
		s.client = client
		s.ownsClient = true
	}

	if cfg.SessionTTL > 0 {
		reaperCtx, cancel := context.WithCancel(context.Background())
		s.reaperCancel = cancel
		s.reaperWG.Add(1)
		go func() {
			defer s.reaperWG.Done()
			s.client.RunReaper(reaperCtx, cfg.ReapInterval, s.reapFilter())
		}()
	}
	return s, nil
}

// Close stops all active session loops, stops the reaper, and closes the AX client.
func (s *AXSessionSpawner) Close() error {
	s.sessionsMu.Lock()
	runners := make([]*axSessionRunner, 0, len(s.sessions))
	for k, r := range s.sessions {
		runners = append(runners, r)
		delete(s.sessions, k)
	}
	s.sessionsMu.Unlock()

	for _, r := range runners {
		r.cancel()
		<-r.done
	}
	if s.reaperCancel != nil {
		s.reaperCancel()
		s.reaperWG.Wait()
	}
	if s.ownsClient && s.client != nil {
		return s.client.Close()
	}
	return nil
}

func (s *AXSessionSpawner) reapFilter() axexec.ReapFilter {
	return axexec.ReapFilter{
		Atespace:     s.cfg.Atespace,
		ManagedBy:    axGatewayManagedByValue,
		TTL:          s.cfg.SessionTTL,
		AllowedModes: []string{axexec.TaskModeSession},
	}
}

func (s *AXSessionSpawner) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

func (s *AXSessionSpawner) axTaskName(podName string) string {
	return axexec.SessionTaskName(axSessionBaseTaskName, podName)
}

func (s *AXSessionSpawner) inferenceGatewayURL() string {
	if u := strings.TrimSpace(s.cfg.GeminiBaseURL); u != "" {
		return u
	}
	return fmt.Sprintf("http://inference-gateway.%s.svc.cluster.local", s.cfg.PodNamespace)
}

func (s *AXSessionSpawner) resolveModelIdentity(ctx context.Context) string {
	s.modelIdentityMu.Lock()
	resolver := s.modelIdentity
	if resolver == nil {
		resolver = axexec.NewModelIdentityResolver(axexec.ModelIdentityConfig{
			BaseURL:         s.inferenceGatewayURL(),
			ConfiguredModel: s.cfg.Model,
			Now:             s.cfg.Now,
		})
		s.modelIdentity = resolver
	}
	s.modelIdentityMu.Unlock()
	return resolver.ResolveBlock(ctx)
}

func (s *AXSessionSpawner) kubeProxyURL() string {
	if u := strings.TrimSpace(s.cfg.KubeProxyURL); u != "" {
		return u
	}
	return fmt.Sprintf("https://%s-kube-proxy.%s.svc:8443", s.cfg.PlatformAgentName, s.cfg.PodNamespace)
}

func (s *AXSessionSpawner) credentialProxyURL() string {
	if u := strings.TrimSpace(s.cfg.CredentialProxyURL); u != "" {
		return u
	}
	return fmt.Sprintf("https://%s-credential-proxy.%s.svc:%d", s.cfg.PlatformAgentName, s.cfg.PodNamespace, axCredentialProxyTLSPort)
}

func (s *AXSessionSpawner) buildAgentGateway(atespace string) *axv1alpha1.Gateway {
	ns := s.cfg.PodNamespace
	agentName := s.cfg.PlatformAgentName
	kubeProxySvc := agentName + "-kube-proxy"
	credProxySvc := agentName + "-credential-proxy"
	inferenceRule := &ateapipb.HttpRule{
		Hostnames: []string{
			"inference-gateway." + ns + ".svc.cluster.local",
			"inference-gateway." + ns + ".svc",
		},
		Ports: &ateapipb.Ports{Numbers: []int32{80}},
	}
	if credURI := strings.TrimSpace(s.cfg.InferenceCredentialURI); credURI != "" {
		inferenceRule.Effects = &ateapipb.HttpRuleEffects{
			ReplaceHeaders: []*ateapipb.CredentialHeader{{
				Header:        "x-goog-api-key",
				CredentialUri: credURI,
			}},
		}
	}
	return &axv1alpha1.Gateway{
		Metadata: &axv1alpha1.ObjectMeta{
			Atespace: atespace,
			Name:     s.cfg.AgentGatewayName,
		},
		Spec: &axv1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{
				{Http: inferenceRule},
				{
					Https: &ateapipb.HttpsRule{
						Hostnames: []string{
							kubeProxySvc + "." + ns + ".svc",
							kubeProxySvc + "." + ns + ".svc.cluster.local",
						},
						Ports: &ateapipb.Ports{Numbers: []int32{8443}},
						Effects: &ateapipb.HttpRuleEffects{
							ReplaceHeaders: []*ateapipb.CredentialHeader{{
								Header: "Authorization",
								Prefix: "Bearer ",
								ActorJwt: &ateapipb.ActorJwtSource{
									Audiences:         []string{s.kubeProxyURL()},
									ExpirationSeconds: axActorJWTExpirationSecs,
								},
							}},
						},
					},
				},
				{
					Https: &ateapipb.HttpsRule{
						Hostnames: []string{
							credProxySvc + "." + ns + ".svc",
							credProxySvc + "." + ns + ".svc.cluster.local",
						},
						Ports: &ateapipb.Ports{Numbers: []int32{axCredentialProxyTLSPort}},
						Effects: &ateapipb.HttpRuleEffects{
							ReplaceHeaders: []*ateapipb.CredentialHeader{{
								Header: "Authorization",
								Prefix: "Bearer ",
								ActorJwt: &ateapipb.ActorJwtSource{
									Audiences:         []string{axCredentialProxyAudience},
									ExpirationSeconds: axActorJWTExpirationSecs,
								},
							}},
						},
					},
				},
			},
		},
	}
}

func (s *AXSessionSpawner) ensureGateway(ctx context.Context, atespace string) error {
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	if s.gatewaysEnsured[atespace] {
		return nil
	}
	desired := s.buildAgentGateway(atespace)
	if strings.TrimSpace(desired.GetMetadata().GetName()) != "" {
		if err := s.client.EnsureGateway(ctx, desired); err != nil {
			return err
		}
	}
	s.gatewaysEnsured[atespace] = true
	return nil
}

func (s *AXSessionSpawner) buildTaskResources() *axv1alpha1.ResourcesSpec {
	cpu := strings.TrimSpace(s.cfg.TaskCPU)
	mem := strings.TrimSpace(s.cfg.TaskMemory)
	if cpu == "" && mem == "" {
		return nil
	}
	return &axv1alpha1.ResourcesSpec{
		Limits: &axv1alpha1.ResourceList{
			Cpu:    cpu,
			Memory: mem,
		},
	}
}

func (s *AXSessionSpawner) createSessionTask(ctx context.Context, atespace, axTaskName, podName, sessionKey string) (*axv1alpha1.Task, error) {
	labels := map[string]string{
		axexec.LabelManagedBy:   axGatewayManagedByValue,
		axexec.LabelTaskMode:    axexec.TaskModeSession,
		axexec.LabelBaseTask:    axSessionBaseTaskName,
		axexec.LabelSessionHash: axexec.SessionHash(podName),
		axLabelSessionPod:       podName,
	}
	if sessionKey != "" {
		labels[axLabelSessionKey] = sessionKey
	}
	env := []*axv1alpha1.EnvVar{
		{Name: "GOOGLE_GEMINI_BASE_URL", Value: s.inferenceGatewayURL()},
		{Name: "KUBE_PROXY_URL", Value: s.kubeProxyURL()},
		{Name: "KUBE_PROXY_CA_FILE", Value: axEgressCAPath},
		{Name: "CREDENTIAL_PROXY_URL", Value: s.credentialProxyURL()},
		{Name: "CREDENTIAL_PROXY_CA_FILE", Value: axEgressCAPath},
		{Name: "CREDENTIAL_PROXY_TOKEN_FILE", Value: axTokenFile},
		{Name: "SSL_CERT_FILE", Value: axEgressCAPath},
		{Name: "HOME", Value: "/home/agent"},
	}
	spec := &axv1alpha1.TaskSpec{
		Debug: true,
		Profile: &axv1alpha1.Profile{
			Image:     strings.TrimSpace(s.cfg.AgentImage),
			Resources: s.buildTaskResources(),
		},
		Env: env,
	}
	if gw := strings.TrimSpace(s.cfg.AgentGatewayName); gw != "" {
		spec.Gateway = &axv1alpha1.GatewayRef{Name: gw}
		labels[axexec.LabelGatewayHash] = axexec.GatewaySpecHash(s.buildAgentGateway(atespace).GetSpec())
	}
	return s.client.CreateOrGetTask(ctx, atespace, axTaskName, labels, spec)
}

func (s *AXSessionSpawner) isManagedSessionTask(task *axv1alpha1.Task) bool {
	meta := task.GetMetadata()
	if meta == nil {
		return false
	}
	name := meta.GetName()
	if name == "" || strings.HasPrefix(name, "cluster-agent-") {
		return false
	}
	labels := meta.GetLabels()
	return labels[axexec.LabelManagedBy] == axGatewayManagedByValue &&
		labels[axexec.LabelTaskMode] == axexec.TaskModeSession
}

// Spawn ensures the session AX Gateway and 1:1 AX Task, starts the out-of-sandbox
// session turn loop, and returns the session pod name.
func (s *AXSessionSpawner) Spawn(ctx context.Context, rec *SessionRecord, taskID, primer string, originSeq uint64) (string, error) {
	if rec == nil {
		return "", errors.New("AXSessionSpawner.Spawn requires a session record")
	}
	podName := strings.TrimSpace(rec.BusSession)
	if podName == "" {
		podName = mintSessionName(sessionProfile)
	}
	atespace := s.cfg.Atespace
	axTaskName := s.axTaskName(podName)

	if err := s.ensureGateway(ctx, atespace); err != nil {
		return "", err
	}
	createFn := func(createCtx context.Context, createAtespace, createTaskName string) (*axv1alpha1.Task, error) {
		return s.createSessionTask(createCtx, createAtespace, createTaskName, podName, rec.Key)
	}
	_, actorUID, err := s.client.EnsureAndResumeTask(ctx, atespace, axTaskName, nil, createFn)
	if err != nil {
		return "", err
	}

	s.sessionsMu.Lock()
	if existing, ok := s.sessions[podName]; ok {
		existing.mu.Lock()
		if actorUID != "" {
			existing.actorUID = actorUID
		}
		existing.mu.Unlock()
		s.sessionsMu.Unlock()
		return podName, nil
	}

	runnerCtx, cancel := context.WithCancel(context.Background())
	runner := &axSessionRunner{
		podName:           podName,
		axTaskName:        axTaskName,
		sessionKey:        rec.Key,
		cancel:            cancel,
		done:              make(chan struct{}),
		primer:            primer,
		actorUID:          actorUID,
		lastTaskID:        taskID,
		lastContextID:     rec.ContextID,
		lastCorrelationID: activeCorrelation(rec),
	}
	s.sessions[podName] = runner
	s.sessionsMu.Unlock()

	if s.cfg.Bus != nil {
		go s.runSessionLoop(runnerCtx, runner, originSeq)
	} else {
		close(runner.done)
	}
	return podName, nil
}

// Delete stops the session loop, revokes any active grant, and deletes the AX Task.
func (s *AXSessionSpawner) Delete(ctx context.Context, podName string) error {
	var runner *axSessionRunner
	s.sessionsMu.Lock()
	if r, ok := s.sessions[podName]; ok {
		runner = r
		delete(s.sessions, podName)
	}
	s.sessionsMu.Unlock()

	var actorUID string
	if runner != nil {
		runner.mu.Lock()
		actorUID = runner.actorUID
		runner.mu.Unlock()
		runner.cancel()
		select {
		case <-runner.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if s.cfg.RuntimeStateKV != nil && actorUID != "" {
		delCtx, cancel := context.WithTimeout(context.Background(), axGrantCleanupTimeout)
		if err := axgrants.Delete(delCtx, s.cfg.RuntimeStateKV, actorUID); err != nil && s.cfg.Logger != nil {
			s.cfg.Logger.Warn("failed to delete AX session grant on session delete",
				"pod", podName, "actor_uid", actorUID, "err", err)
		}
		cancel()
	}

	return s.client.DeleteTask(ctx, s.cfg.Atespace, s.axTaskName(podName))
}

// TerminalOrphans lists crashed gateway-managed session AX Tasks.
func (s *AXSessionSpawner) TerminalOrphans(ctx context.Context) ([]orphanPod, error) {
	tasks, err := s.listManagedSessionTasks(ctx)
	if err != nil {
		return nil, err
	}
	var out []orphanPod
	for _, task := range tasks {
		if task.GetStatus().GetState() != axv1alpha1.TaskState_TASK_STATE_CRASHED {
			continue
		}
		labels := task.GetMetadata().GetLabels()
		podName := labels[axLabelSessionPod]
		if podName == "" {
			podName = task.GetMetadata().GetName()
		}
		orphan := orphanPod{
			PodName:    podName,
			SessionKey: labels[axLabelSessionKey],
			Addressee:  podName,
		}
		s.sessionsMu.Lock()
		r := s.sessions[podName]
		s.sessionsMu.Unlock()
		if r != nil {
			r.mu.Lock()
			orphan.TaskID = r.lastTaskID
			orphan.ContextID = r.lastContextID
			orphan.CorrelationID = r.lastCorrelationID
			r.mu.Unlock()
		}
		out = append(out, orphan)
	}
	return out, nil
}

// Reusable reports whether podName maps to a live, reusable AX session task.
func (s *AXSessionSpawner) Reusable(ctx context.Context, podName string) (bool, error) {
	if strings.TrimSpace(podName) == "" {
		return false, nil
	}
	if s.cfg.Bus != nil {
		s.sessionsMu.Lock()
		_, active := s.sessions[podName]
		s.sessionsMu.Unlock()
		if !active {
			return false, nil
		}
	}
	task, err := s.client.AXClient().GetTask(ctx, &axv1alpha1.GetTaskRequest{
		Atespace: s.cfg.Atespace,
		Name:     s.axTaskName(podName),
	})
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !s.isManagedSessionTask(task) || task.GetMetadata().GetDeleteTime() != nil {
		return false, nil
	}
	state := task.GetStatus().GetState()
	return state == axv1alpha1.TaskState_TASK_STATE_RUNNING ||
		state == axv1alpha1.TaskState_TASK_STATE_SUSPENDED, nil
}

// SessionPods lists live gateway-managed session AX Tasks.
func (s *AXSessionSpawner) SessionPods(ctx context.Context) ([]sessionPod, error) {
	tasks, err := s.listManagedSessionTasks(ctx)
	if err != nil {
		return nil, err
	}
	var out []sessionPod
	for _, task := range tasks {
		if task.GetMetadata().GetDeleteTime() != nil {
			continue
		}
		if task.GetStatus().GetState() == axv1alpha1.TaskState_TASK_STATE_CRASHED {
			continue
		}
		labels := task.GetMetadata().GetLabels()
		podName := labels[axLabelSessionPod]
		if podName == "" {
			podName = task.GetMetadata().GetName()
		}
		out = append(out, sessionPod{
			PodName:    podName,
			SessionKey: labels[axLabelSessionKey],
			Reuse:      true,
			Warm:       false,
		})
	}
	return out, nil
}

// SpawnWarm is a no-op because AX provides warm capacity via shared WorkerPools.
func (s *AXSessionSpawner) SpawnWarm(_ context.Context, _ string) error {
	return nil
}

// WarmPods returns an empty slice because AX does not maintain idle session Pods.
func (s *AXSessionSpawner) WarmPods(_ context.Context) ([]warmPod, error) {
	return nil, nil
}

// PodStarted returns the AX Task creation time, or zero if the task does not exist.
func (s *AXSessionSpawner) PodStarted(ctx context.Context, podName string) (time.Time, error) {
	task, err := s.client.AXClient().GetTask(ctx, &axv1alpha1.GetTaskRequest{
		Atespace: s.cfg.Atespace,
		Name:     s.axTaskName(podName),
	})
	if status.Code(err) == codes.NotFound {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if ct := task.GetMetadata().GetCreateTime(); ct != nil {
		return ct.AsTime(), nil
	}
	return time.Time{}, nil
}

// SessionPodUID returns the AX actor UID (or task UID) for a live session task.
func (s *AXSessionSpawner) SessionPodUID(ctx context.Context, podName string) (string, error) {
	task, err := s.client.AXClient().GetTask(ctx, &axv1alpha1.GetTaskRequest{
		Atespace: s.cfg.Atespace,
		Name:     s.axTaskName(podName),
	})
	if err != nil {
		return "", err
	}
	if !s.isManagedSessionTask(task) {
		return "", fmt.Errorf("AX task %s is not a gateway session task", podName)
	}
	if task.GetMetadata().GetDeleteTime() != nil {
		return "", fmt.Errorf("AX task %s is being deleted", podName)
	}
	if task.GetStatus().GetState() == axv1alpha1.TaskState_TASK_STATE_CRASHED {
		return "", fmt.Errorf("AX task %s is crashed", podName)
	}
	if uid := strings.TrimSpace(task.GetStatus().GetActorUid()); uid != "" {
		return uid, nil
	}
	if uid := strings.TrimSpace(task.GetMetadata().GetUid()); uid != "" {
		return uid, nil
	}
	return "", fmt.Errorf("AX task %s has no UID", podName)
}

func (s *AXSessionSpawner) listManagedSessionTasks(ctx context.Context) ([]*axv1alpha1.Task, error) {
	var out []*axv1alpha1.Task
	var pageToken string
	for {
		resp, err := s.client.AXClient().ListTasks(ctx, &axv1alpha1.ListTasksRequest{
			Atespace:  s.cfg.Atespace,
			PageSize:  axSessionListPageSize,
			PageToken: pageToken,
		})
		if err != nil {
			return nil, err
		}
		for _, task := range resp.GetTasks() {
			if s.isManagedSessionTask(task) {
				out = append(out, task)
			}
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			return out, nil
		}
	}
}

func (s *AXSessionSpawner) runSessionLoop(ctx context.Context, runner *axSessionRunner, originSeq uint64) {
	defer close(runner.done)

	js, err := jetstream.New(s.cfg.Bus.Conn())
	if err != nil {
		s.cfg.Logger.Error("AX session loop failed to create JetStream handle", "pod", runner.podName, "err", err)
		return
	}

	turnCh := make(chan *lib.Envelope, axSessionTurnQueueSize)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for {
			select {
			case <-ctx.Done():
				return
			case env, ok := <-turnCh:
				if !ok {
					return
				}
				s.runSessionTurn(ctx, runner, env)
			}
		}
	}()

	s.watchSessionTasks(ctx, js, runner, originSeq, turnCh)
	close(turnCh)
	<-workerDone
}

func (s *AXSessionSpawner) watchSessionTasks(
	ctx context.Context,
	js jetstream.JetStream,
	runner *axSessionRunner,
	originSeq uint64,
	turnCh chan<- *lib.Envelope,
) {
	filter := lib.TaskInSubject(runner.podName, "*")
	nextSeq := originSeq
	handled := make(map[string]bool)

	for ctx.Err() == nil {
		cfg := jetstream.ConsumerConfig{
			FilterSubject:     filter,
			AckPolicy:         jetstream.AckNonePolicy,
			InactiveThreshold: axSessionConsumerIdle,
		}
		if nextSeq > 0 {
			cfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
			cfg.OptStartSeq = nextSeq
		} else {
			cfg.DeliverPolicy = jetstream.DeliverAllPolicy
		}
		cons, err := js.CreateConsumer(ctx, axTasksStream, cfg)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.cfg.Logger.Warn("AX session watcher failed to create consumer; retrying",
				"pod", runner.podName, "filter", filter, "err", err)
			if !waitWithContext(ctx, axSessionWatchRetryWait) {
				return
			}
			continue
		}

		for ctx.Err() == nil {
			batch, err := cons.Fetch(1, jetstream.FetchMaxWait(axSessionFetchWait))
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, jetstream.ErrNoMessages) {
					continue
				}
				break
			}
			recreate := false
			for msg := range batch.Messages() {
				if meta, merr := msg.Metadata(); merr == nil && meta.Sequence.Stream >= nextSeq {
					nextSeq = meta.Sequence.Stream + 1
				}
				var env lib.Envelope
				if uerr := json.Unmarshal(msg.Data(), &env); uerr != nil {
					continue
				}
				switch env.Kind {
				case lib.KindCancel:
					runner.mu.Lock()
					if runner.activeTaskID == env.TaskID && runner.activeCancel != nil {
						runner.activeCancel()
					}
					runner.mu.Unlock()
				case lib.KindMessage:
					if env.TaskID == "" || handled[env.TaskID] {
						continue
					}
					handled[env.TaskID] = true
					select {
					case turnCh <- &env:
					case <-ctx.Done():
						return
					}
				}
			}
			if berr := batch.Error(); berr != nil {
				if ctx.Err() != nil {
					return
				}
				if !errors.Is(berr, context.DeadlineExceeded) && !errors.Is(berr, jetstream.ErrNoMessages) {
					recreate = true
				}
			}
			if recreate {
				break
			}
		}
	}
}

func (s *AXSessionSpawner) runSessionTurn(ctx context.Context, runner *axSessionRunner, env *lib.Envelope) {
	turnCtx, turnCancel := context.WithTimeout(ctx, s.cfg.TaskDeadline)
	defer turnCancel()

	runner.mu.Lock()
	runner.activeTaskID = env.TaskID
	runner.activeCancel = turnCancel
	runner.lastTaskID = env.TaskID
	runner.lastContextID = env.ContextID
	runner.lastCorrelationID = env.CorrelationID
	runner.mu.Unlock()

	defer func() {
		runner.mu.Lock()
		runner.activeTaskID = ""
		runner.activeCancel = nil
		runner.mu.Unlock()
	}()

	if err := s.executeTurn(turnCtx, runner, env); err != nil && s.cfg.Logger != nil {
		s.cfg.Logger.Warn("AX session turn failed",
			"pod", runner.podName, "task", env.TaskID, "err", err)
	}
}

func (s *AXSessionSpawner) executeTurn(ctx context.Context, runner *axSessionRunner, env *lib.Envelope) error {
	party := lib.Party{Session: runner.podName, AgentType: axSessionAgentType}
	exec, err := s.cfg.Bus.NewTaskExecution(env, party, runner.podName)
	if err != nil {
		return fmt.Errorf("build task execution for %s/%s: %w", runner.podName, env.TaskID, err)
	}
	if err := exec.PublishStatus(ctx, lib.StateWorking, false); err != nil {
		return fmt.Errorf("publish working status for %s/%s: %w", runner.podName, env.TaskID, err)
	}

	publishTerminal := func(state lib.TaskState, detail string) {
		pubCtx, cancel := context.WithTimeout(context.Background(), axEventPublishTimeout)
		defer cancel()
		var pubErr error
		if detail != "" {
			pubErr = publishAXSessionStatusWithText(pubCtx, s.cfg.Bus, runner.podName, party, env, state, true, detail)
		} else {
			pubErr = exec.PublishStatus(pubCtx, state, true)
		}
		if pubErr != nil && s.cfg.Logger != nil {
			s.cfg.Logger.Warn("failed to publish AX session terminal event",
				"pod", runner.podName, "task", env.TaskID, "state", state, "err", pubErr)
		}
	}

	atespace := s.cfg.Atespace
	if err := s.ensureGateway(ctx, atespace); err != nil {
		publishTerminal(axTerminalStateForErr(ctx, err), err.Error())
		return err
	}

	taskLock := s.client.AcquireTurn(atespace, runner.axTaskName)
	defer s.client.ReleaseTurnAndMaybeSuspend(atespace, runner.axTaskName, taskLock)

	createFn := func(createCtx context.Context, createAtespace, createTaskName string) (*axv1alpha1.Task, error) {
		return s.createSessionTask(createCtx, createAtespace, createTaskName, runner.podName, runner.sessionKey)
	}
	actor, actorUID, err := s.client.EnsureAndResumeTask(ctx, atespace, runner.axTaskName, taskLock, createFn)
	if err != nil {
		publishTerminal(axTerminalStateForErr(ctx, err), err.Error())
		return err
	}
	if actorUID != "" {
		runner.mu.Lock()
		runner.actorUID = actorUID
		runner.mu.Unlock()
	}

	history, err := s.loadHistory(ctx, runner.podName)
	if err != nil {
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	prompt := axPromptFromEnvelope(env)
	runner.mu.Lock()
	primer := runner.primer
	runner.mu.Unlock()
	if len(history) == 0 && primer != "" {
		if prompt != "" {
			prompt = primer + "\n\n" + prompt
		} else {
			prompt = primer
		}
	}

	prompt = axexec.AppendModelIdentity(prompt, s.resolveModelIdentity(ctx))

	policy, err := s.axToolPolicy()
	if err != nil {
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	envelopeBytes, err := json.Marshal(coreagentwire.Envelope{
		Message: prompt,
		Session: runner.podName,
		History: history,
		Policy:  policy,
	})
	if err != nil {
		publishTerminal(lib.StateFailed, err.Error())
		return fmt.Errorf("encode core-agent envelope: %w", err)
	}
	if len(envelopeBytes) > coreagentwire.MaxEnvelopeBytes {
		err = fmt.Errorf("core-agent envelope exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	envelopeBytes = append(envelopeBytes, '\n')

	var grantOpts *axexec.GrantOptions
	if s.cfg.RuntimeStateKV != nil || s.cfg.RequireGrants {
		expiresAt := s.now().Add(s.cfg.TaskDeadline)
		if dl, ok := ctx.Deadline(); ok && dl.After(s.now()) {
			expiresAt = dl
		}
		grantOpts = &axexec.GrantOptions{
			KV:       s.cfg.RuntimeStateKV,
			Required: true,
			Grant: axgrants.Grant{
				ActorUID:  actorUID,
				TaskName:  runner.axTaskName,
				SessionID: runner.podName,
				Atespace:  atespace,
				Profile:   axSessionProfileName,
				ExpiresAt: expiresAt,
			},
		}
	}

	res, err := s.client.RunProcess(ctx, atespace, actor, axexec.ProcessSpec{
		Command: []string{
			axCoreAgentBinary,
			"--model", s.cfg.Model,
			"--persona-dir", s.cfg.PersonaDir,
			"--persona-required",
		},
		Cwd:   s.cfg.Workdir,
		Env:   map[string]string{"A2A_SESSION_ID": runner.podName, "A2A_TASK_ID": env.TaskID},
		Stdin: envelopeBytes,
	}, grantOpts)
	if err != nil {
		publishTerminal(axTerminalStateForErr(ctx, err), err.Error())
		return err
	}

	decoded, err := decodeAXSessionCoreAgentOutput(res.Stdout)
	if err != nil {
		stderrText := strings.TrimSpace(string(res.Stderr))
		if stderrText != "" {
			err = fmt.Errorf("%w (exit %d; stderr: %s)", err, res.ExitCode, stderrText)
		} else {
			err = fmt.Errorf("%w (exit %d)", err, res.ExitCode)
		}
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	if !decoded.sawResult {
		stderrText := strings.TrimSpace(string(res.Stderr))
		if stderrText != "" {
			err = fmt.Errorf("core-agent-harness exited with code %d without a result event: %s", res.ExitCode, stderrText)
		} else {
			err = fmt.Errorf("core-agent-harness exited with code %d without a result event", res.ExitCode)
		}
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	if decoded.result.Failed {
		msg := strings.TrimSpace(decoded.result.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stderr))
		}
		if msg == "" {
			msg = fmt.Sprintf("core-agent-harness turn failed (exit %d)", res.ExitCode)
		}
		err = errors.New(msg)
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}

	updatedHistory := foldAXHistory(history, decoded.pending)
	if err := s.saveHistory(ctx, runner.podName, updatedHistory); err != nil {
		publishTerminal(lib.StateFailed, err.Error())
		return err
	}
	runner.mu.Lock()
	runner.primer = ""
	runner.mu.Unlock()

	pubCtx, cancel := context.WithTimeout(context.Background(), axEventPublishTimeout)
	defer cancel()
	if decoded.result.Text != "" {
		parts := []lib.Part{{Kind: "text", Text: chatanswer.VisibleOr(decoded.result.Text)}}
		if part, ok := chatanswer.ResultPart(decoded.result.Text); ok {
			parts = append(parts, part)
		}
		err := exec.PublishArtifactUpdate(pubCtx, lib.ArtifactUpdate{
			Artifact: lib.Artifact{
				ArtifactID: "artifact-" + env.TaskID + "-result",
				Name:       lib.ArtifactResult,
				Parts:      parts,
			},
			LastChunk: true,
		})
		var refused *lib.A2AError
		if err != nil && len(parts) > 1 && errors.As(err, &refused) && refused.Code == lib.CodeInvalidParams {
			s.cfg.Logger.Warn("AX session result too large with chat message; publishing text only",
				"session", runner.podName, "task", env.TaskID, "err", err)
			err = exec.PublishArtifactUpdate(pubCtx, lib.ArtifactUpdate{
				Artifact: lib.Artifact{
					ArtifactID: "artifact-" + env.TaskID + "-result",
					Name:       lib.ArtifactResult,
					Parts:      parts[:1],
				},
				LastChunk: true,
			})
		}
		if err != nil {
			publishTerminal(lib.StateFailed, err.Error())
			return fmt.Errorf("publish result artifact for %s/%s: %w", runner.podName, env.TaskID, err)
		}
	}
	if err := exec.PublishStatus(pubCtx, lib.StateCompleted, true); err != nil {
		return fmt.Errorf("publish completed status for %s/%s: %w", runner.podName, env.TaskID, err)
	}
	return nil
}

func (s *AXSessionSpawner) axToolPolicy() (coreagentwire.Policy, error) {
	grant, err := (toolgrant.Policy{
		ReadFiles: true,
		Shell:     true,
	}).CoreAgent(s.cfg.Workdir)
	if err != nil {
		return coreagentwire.Policy{}, fmt.Errorf("build core-agent tool policy: %w", err)
	}
	return coreagentwire.Policy{
		Tools:           grant.Builtins,
		Allow:           grant.Allow,
		Deny:            grant.Deny,
		WebSearch:       grant.GeminiGoogleSearch,
		AnyShellCommand: grant.AnyShellCommand,
	}, nil
}

func (s *AXSessionSpawner) historyKey(sessionID string) string {
	return axHistoryKVPrefix + sessionID
}

func (s *AXSessionSpawner) loadHistory(ctx context.Context, sessionID string) ([]json.RawMessage, error) {
	if s.cfg.RuntimeStateKV == nil {
		s.historyMu.Lock()
		cached := cloneAXRawMessages(s.memHistory[sessionID])
		s.historyMu.Unlock()
		return cached, nil
	}
	entry, err := s.cfg.RuntimeStateKV.Get(ctx, s.historyKey(sessionID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read AX session history %s: %w", sessionID, err)
	}
	raw := entry.Value()
	if len(raw) == 0 {
		return nil, nil
	}
	plain, err := decodeAXHistoryPayload(raw)
	if err != nil {
		return nil, fmt.Errorf("decode AX session history %s: %w", sessionID, err)
	}
	var history []json.RawMessage
	if err := json.Unmarshal(plain, &history); err != nil {
		return nil, fmt.Errorf("unmarshal AX session history %s: %w", sessionID, err)
	}
	return history, nil
}

func (s *AXSessionSpawner) saveHistory(ctx context.Context, sessionID string, history []json.RawMessage) error {
	if s.cfg.RuntimeStateKV == nil {
		s.historyMu.Lock()
		s.memHistory[sessionID] = cloneAXRawMessages(history)
		s.historyMu.Unlock()
		return nil
	}
	payload, err := encodeAXHistoryPayload(history)
	if err != nil {
		return fmt.Errorf("encode AX session history %s: %w", sessionID, err)
	}
	if _, err := s.cfg.RuntimeStateKV.Put(ctx, s.historyKey(sessionID), payload); err != nil {
		return fmt.Errorf("write AX session history %s: %w", sessionID, err)
	}
	return nil
}

func encodeAXHistoryPayload(history []json.RawMessage) ([]byte, error) {
	plain, err := json.Marshal(history)
	if err != nil {
		return nil, err
	}
	if len(plain) > coreagentwire.MaxEnvelopeBytes {
		return nil, fmt.Errorf("history size %d exceeds %d bytes", len(plain), coreagentwire.MaxEnvelopeBytes)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(plain); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeAXHistoryPayload(raw []byte) ([]byte, error) {
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		plain, err := io.ReadAll(io.LimitReader(gz, coreagentwire.MaxEnvelopeBytes+1))
		if err != nil {
			return nil, err
		}
		if len(plain) > coreagentwire.MaxEnvelopeBytes {
			return nil, fmt.Errorf("decompressed history exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
		}
		return plain, nil
	}
	if len(raw) > coreagentwire.MaxEnvelopeBytes {
		return nil, fmt.Errorf("raw history exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
	}
	return raw, nil
}

func cloneAXRawMessages(src []json.RawMessage) []json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make([]json.RawMessage, len(src))
	for i, item := range src {
		dst[i] = append(json.RawMessage(nil), item...)
	}
	return dst
}

func foldAXHistory(prior, pending []json.RawMessage) []json.RawMessage {
	updated := cloneAXRawMessages(prior)
	for _, ev := range pending {
		if coreagentwire.IsHistoryBoundary(ev) {
			updated = nil
		}
		updated = append(updated, append(json.RawMessage(nil), ev...))
	}
	return updated
}

type decodedAXSessionTurn struct {
	sawResult bool
	result    coreagentwire.Event
	pending   []json.RawMessage
}

func decodeAXSessionCoreAgentOutput(stdout []byte) (decodedAXSessionTurn, error) {
	reader := bufio.NewReaderSize(bytes.NewReader(stdout), 64<<10)
	var (
		out    decodedAXSessionTurn
		inited bool
		ended  bool
	)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return decodedAXSessionTurn{}, fmt.Errorf("read core-agent-harness output: %w", err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > coreagentwire.MaxEnvelopeBytes {
			return decodedAXSessionTurn{}, fmt.Errorf("core-agent-harness output line exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
		}
		if len(trimmed) > 0 {
			var ev coreagentwire.Event
			if uErr := json.Unmarshal(trimmed, &ev); uErr != nil {
				return decodedAXSessionTurn{}, fmt.Errorf("decode core-agent-harness event: %w", uErr)
			}
			switch {
			case ev.Type == coreagentwire.TypeInit:
				if !inited && !ended {
					inited = true
				}
			case ev.Type == coreagentwire.TypeResult && ev.Failed && !inited && !ended:
				ended = true
				out.sawResult = true
				out.result = ev
			case inited && !ended:
				switch ev.Type {
				case coreagentwire.TypeEvent:
					if len(ev.Event) > 0 {
						out.pending = append(out.pending, append(json.RawMessage(nil), ev.Event...))
					}
				case coreagentwire.TypeResult:
					ended = true
					out.sawResult = true
					out.result = ev
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return out, nil
}

func axPromptFromEnvelope(env *lib.Envelope) string {
	if env == nil || len(env.Payload) == 0 {
		return ""
	}
	var msg lib.Message
	if err := json.Unmarshal(env.Payload, &msg); err != nil {
		return ""
	}
	var parts []string
	for _, p := range msg.Parts {
		if p.Kind == "text" && strings.TrimSpace(p.Text) != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func axTerminalStateForErr(ctx context.Context, err error) lib.TaskState {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return lib.StateCanceled
	}
	return lib.StateFailed
}

func publishAXSessionStatusWithText(
	ctx context.Context,
	bus *lib.Client,
	addressee string,
	party lib.Party,
	origin *lib.Envelope,
	state lib.TaskState,
	final bool,
	text string,
) error {
	payload, err := json.Marshal(lib.StatusUpdate{
		TaskID:    origin.TaskID,
		ContextID: origin.ContextID,
		Status: lib.TaskStatus{
			State: state,
			Message: &lib.Message{
				Role:  "agent",
				Parts: []lib.Part{{Kind: "text", Text: text}},
			},
		},
		Final: final,
	})
	if err != nil {
		return err
	}
	env, err := lib.NewStatusUpdateEnvelope(
		party,
		origin.TaskID,
		origin.ContextID,
		origin.CorrelationID,
		payload,
	)
	if err != nil {
		return err
	}
	return bus.Publish(ctx, lib.TaskEventsSubject(addressee, origin.TaskID), env)
}

func waitWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
