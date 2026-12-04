package hermesbridge

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/nats-io/nats.go/jetstream"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"

	"github.com/gke-labs/kube-agents/a2a/axexec"
	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
	"github.com/gke-labs/kube-agents/a2a/lib/persona/toolgrant"
)

const (
	// ExecutorAX runs each turn inside a single-container AX task over atenet-router.
	ExecutorAX = "ax"

	// DefaultAXServerAddr is the in-cluster gRPC address for ax-server.
	DefaultAXServerAddr = axexec.DefaultServerAddr
	// DefaultAXAtespace is the default Substrate namespace for AX tasks.
	DefaultAXAtespace = axexec.DefaultAtespace
	// DefaultAXTaskName is the default AX task name when the prompt names none.
	DefaultAXTaskName = "platform-agent"
	// AXTaskModeShared routes all non-cluster-agent turns to one shared AX task.
	AXTaskModeShared = axexec.TaskModeShared
	// AXTaskModeSession creates one AX task per session ID and reaps idle tasks after AXSessionTTL.
	AXTaskModeSession = axexec.TaskModeSession
	// AXTaskModeEphemeral creates a new AX task per turn and deletes it when the turn finishes.
	AXTaskModeEphemeral = axexec.TaskModeEphemeral
	// DefaultAXTaskMode is the fallback AX task isolation mode when AXTaskMode is unset.
	DefaultAXTaskMode = AXTaskModeShared
	// DefaultAXSessionTTL is the idle time before the reaper deletes a managed AX task.
	DefaultAXSessionTTL = 24 * time.Hour
	// DefaultAXAgentGatewayName is the default AX Gateway bound to agent tasks.
	DefaultAXAgentGatewayName = "kube-agents-agent-gw"
	// DefaultAXGatewayName aliases DefaultAXAgentGatewayName.
	DefaultAXGatewayName = DefaultAXAgentGatewayName
	// DefaultAXTaskCPU is the default CPU limit for created AX tasks.
	DefaultAXTaskCPU = "500m"
	// DefaultAXTaskMemory is the default memory limit for created AX tasks.
	DefaultAXTaskMemory = "1Gi"
	// DefaultAXNamespace is the fallback Kubernetes namespace for in-cluster service DNS names.
	DefaultAXNamespace = "kubeagents-system"
	// DefaultAXOIDCIssuerURL is the default OIDC issuer URL for ATE actor tokens.
	DefaultAXOIDCIssuerURL = "https://idp.ate-system.svc"
	// DefaultAtenetRouterAddr is the in-cluster gRPC address for atenet-router.
	DefaultAtenetRouterAddr = axexec.DefaultRouterAddr
	// DefaultAtenetServerName is the TLS server name for atenet-router.
	DefaultAtenetServerName = axexec.DefaultRouterServerName
	// DefaultAtenetCertFile is the projected PodCertificate bundle path.
	DefaultAtenetCertFile = axexec.DefaultCertFile
	// DefaultAtenetCAFile is the projected ClusterTrustBundle CA path.
	DefaultAtenetCAFile = axexec.DefaultCAFile

	axTargetActorHeader       = axexec.TargetActorHeader
	axCoreAgentBinary         = "/usr/local/bin/core-agent-harness"
	axPlatformPersonaDir      = "/usr/share/kube-agents/persona/platform"
	axDefaultWorkdir          = "/workspace"
	axEgressCAPath            = "/run/ate/egress-trust-bundle/trust-bundle.pem"
	axTokenFile               = "/ax/token"
	axHistoryKVPrefix         = "ax-history."
	axActorJWTExpirationSecs   = int64(900)
	axSessionReapInterval      = time.Minute
	axMaxStreamReconnectErrors = axexec.MaxStreamReconnectErrors
	credentialProxyTLSPort     = 8767
	credentialProxyAudienceID = "kubeagents-credential-proxy"

	axLabelManagedBy      = axexec.LabelManagedBy
	axLabelManagedByValue = "hermes-bridge"
	axLabelTaskMode       = axexec.LabelTaskMode
	axLabelBaseTask       = axexec.LabelBaseTask
	axLabelSessionHash    = axexec.LabelSessionHash
	axLabelGatewayHash    = axexec.LabelGatewayHash
)

var clusterAgentPrefixRe = regexp.MustCompile(`^@(cluster-agent-[A-Za-z0-9-]+)(?:\s+(?s:(.*)))?$`)

// RouteClusterAgentPrompt extracts an optional @cluster-agent-NNN target prefix from prompt.
func RouteClusterAgentPrompt(defaultTask, prompt string) (targetTask, cleanPrompt string, err error) {
	trimmedLeft := strings.TrimLeftFunc(prompt, unicode.IsSpace)
	if !strings.HasPrefix(trimmedLeft, "@cluster-agent-") {
		return defaultTask, prompt, nil
	}
	matches := clusterAgentPrefixRe.FindStringSubmatch(trimmedLeft)
	if matches == nil {
		return "", "", fmt.Errorf("malformed @cluster-agent target prefix")
	}
	targetTask = matches[1]
	cleanPrompt = strings.TrimSpace(matches[2])
	if cleanPrompt == "" {
		return "", "", fmt.Errorf("prompt after @%s is empty", targetTask)
	}
	return targetTask, cleanPrompt, nil
}

type axExecutor struct {
	cfg    Config
	client *axexec.Client

	gatewayMu       sync.Mutex
	gatewaysEnsured map[string]bool

	sessionTurns sessionTurns

	historyMu  sync.Mutex
	historyKV  jetstream.KeyValue
	memHistory map[string][]json.RawMessage

	modelIdentityMu sync.Mutex
	modelIdentity   *axexec.ModelIdentityResolver

	sessionReapInterval time.Duration
	nowFunc             func() time.Time

	reaperCancel context.CancelFunc
	reaperWG     sync.WaitGroup
}

func validateAXTaskMode(mode string) (string, error) {
	trimmed := strings.TrimSpace(mode)
	if trimmed == "" {
		return DefaultAXTaskMode, nil
	}
	switch trimmed {
	case AXTaskModeShared, AXTaskModeSession, AXTaskModeEphemeral:
		return trimmed, nil
	default:
		return "", fmt.Errorf("unknown AXTaskMode %q: want %q, %q, or %q", mode, AXTaskModeShared, AXTaskModeSession, AXTaskModeEphemeral)
	}
}

func newAXExecutor(cfg Config) (*axExecutor, error) {
	cfg.defaults()
	taskMode, err := validateAXTaskMode(cfg.AXTaskMode)
	if err != nil {
		return nil, err
	}
	cfg.AXTaskMode = taskMode

	exec := &axExecutor{
		cfg:                 cfg,
		gatewaysEnsured:     make(map[string]bool),
		memHistory:          make(map[string][]json.RawMessage),
		sessionReapInterval: axSessionReapInterval,
		nowFunc:             time.Now,
	}

	client, err := axexec.NewClient(axexec.Config{
		AXServerAddr:     cfg.AXServerAddr,
		RouterAddr:       cfg.AtenetRouterAddr,
		RouterServerName: cfg.AtenetServerName,
		CAFile:           cfg.AtenetCAFile,
		CertFile:         cfg.AtenetCertFile,
		Insecure:         cfg.AtenetInsecure,
		Logger:           cfg.Logger,
		Now:              func() time.Time { return exec.now() },
	})
	if err != nil {
		return nil, err
	}
	exec.client = client

	if (cfg.AXTaskMode == AXTaskModeSession || cfg.AXTaskMode == AXTaskModeEphemeral) && cfg.AXSessionTTL > 0 {
		reaperCtx, cancel := context.WithCancel(context.Background())
		exec.reaperCancel = cancel
		exec.reaperWG.Add(1)
		go func() {
			defer exec.reaperWG.Done()
			exec.client.RunReaper(reaperCtx, exec.sessionReapInterval, exec.reapFilter())
		}()
	}
	return exec, nil
}

func (e *axExecutor) reapFilter() axexec.ReapFilter {
	return axexec.ReapFilter{
		Atespace:     e.cfg.AXAtespace,
		ManagedBy:    axLabelManagedByValue,
		DefaultTask:  e.cfg.AXDefaultTask,
		TTL:          e.cfg.AXSessionTTL,
		AllowedModes: []string{AXTaskModeSession, AXTaskModeEphemeral},
	}
}

func (e *axExecutor) reapExpiredTasks(ctx context.Context) {
	e.client.ReapExpiredTasks(ctx, e.reapFilter())
}

func (e *axExecutor) setHistoryKV(kv jetstream.KeyValue) {
	e.historyMu.Lock()
	e.historyKV = kv
	e.historyMu.Unlock()
}

func (e *axExecutor) getHistoryKV() jetstream.KeyValue {
	e.historyMu.Lock()
	kv := e.historyKV
	e.historyMu.Unlock()
	return kv
}

func (e *axExecutor) Close() error {
	if e.reaperCancel != nil {
		e.reaperCancel()
		e.reaperWG.Wait()
	}
	if e.client != nil {
		return e.client.Close()
	}
	return nil
}

func (e *axExecutor) now() time.Time {
	if e.nowFunc != nil {
		return e.nowFunc()
	}
	return time.Now()
}

func (e *axExecutor) serviceNamespace() string {
	if ns := strings.TrimSpace(e.cfg.PodNamespace); ns != "" {
		return ns
	}
	return DefaultAXNamespace
}

func (e *axExecutor) platformAgentName() string {
	if name := strings.TrimSpace(e.cfg.PlatformAgentName); name != "" {
		return name
	}
	if name := strings.TrimSpace(e.cfg.AXDefaultTask); name != "" {
		return name
	}
	return DefaultAXTaskName
}

func (e *axExecutor) inferenceGatewayURL() string {
	return fmt.Sprintf("http://inference-gateway.%s.svc.cluster.local", e.serviceNamespace())
}

func (e *axExecutor) kubeProxyURL() string {
	return fmt.Sprintf("https://%s-kube-proxy.%s.svc:8443", e.platformAgentName(), e.serviceNamespace())
}

func (e *axExecutor) credentialProxyURL() string {
	return fmt.Sprintf("https://%s-credential-proxy.%s.svc:%d", e.platformAgentName(), e.serviceNamespace(), credentialProxyTLSPort)
}

func (e *axExecutor) axModelName() string {
	model := strings.TrimSpace(e.cfg.APIModel)
	if model == "" || model == "hermes-default" {
		return DefaultAPIModel
	}
	return model
}

func (e *axExecutor) resolveModelIdentity(ctx context.Context) string {
	e.modelIdentityMu.Lock()
	resolver := e.modelIdentity
	if resolver == nil {
		resolver = axexec.NewModelIdentityResolver(axexec.ModelIdentityConfig{
			BaseURL:         e.inferenceGatewayURL(),
			ConfiguredModel: e.axModelName(),
			Now:             func() time.Time { return e.now() },
		})
		e.modelIdentity = resolver
	}
	e.modelIdentityMu.Unlock()
	return resolver.ResolveBlock(ctx)
}

// buildAgentGateway returns the single AX Gateway for the agent task.
func (e *axExecutor) buildAgentGateway(atespace string) *axv1alpha1.Gateway {
	ns := e.serviceNamespace()
	agentName := e.platformAgentName()
	kubeProxySvc := agentName + "-kube-proxy"
	credProxySvc := agentName + "-credential-proxy"
	inferenceRule := &ateapipb.HttpRule{
		Hostnames: []string{
			"inference-gateway." + ns + ".svc.cluster.local",
			"inference-gateway." + ns + ".svc",
		},
		Ports: &ateapipb.Ports{Numbers: []int32{80}},
	}
	if credURI := strings.TrimSpace(e.cfg.AXInferenceCredentialURI); credURI != "" {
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
			Name:     e.cfg.AXAgentGatewayName,
		},
		Spec: &axv1alpha1.GatewaySpec{
			Egress: []*ateapipb.EgressRule{
				{
					Http: inferenceRule,
				},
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
									Audiences:         []string{e.kubeProxyURL()},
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
						Ports: &ateapipb.Ports{Numbers: []int32{credentialProxyTLSPort}},
						Effects: &ateapipb.HttpRuleEffects{
							ReplaceHeaders: []*ateapipb.CredentialHeader{{
								Header: "Authorization",
								Prefix: "Bearer ",
								ActorJwt: &ateapipb.ActorJwtSource{
									Audiences:         []string{credentialProxyAudienceID},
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

func (e *axExecutor) ensureGateways(ctx context.Context, atespace string) error {
	e.gatewayMu.Lock()
	defer e.gatewayMu.Unlock()
	if e.gatewaysEnsured[atespace] {
		return nil
	}
	desired := e.buildAgentGateway(atespace)
	if strings.TrimSpace(desired.GetMetadata().GetName()) != "" {
		if err := e.client.EnsureGateway(ctx, desired); err != nil {
			return err
		}
	}
	e.gatewaysEnsured[atespace] = true
	return nil
}

// DeleteSessionTask deletes the session AX task for sessionID.
// It ignores NotFound errors and never deletes the shared base task.
func (e *axExecutor) DeleteSessionTask(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	targetTask := axexec.SessionTaskName(e.cfg.AXDefaultTask, sessionID)
	return e.client.DeleteTask(ctx, e.cfg.AXAtespace, targetTask)
}

func sessionTaskName(baseTask, sessionID string) string {
	return axexec.SessionTaskName(baseTask, sessionID)
}

func sessionHash(sessionID string) string {
	return axexec.SessionHash(sessionID)
}

// RunTurn ensures the target AX task is active, runs one core-agent-harness turn,
// and suspends or deletes the task according to AXTaskMode.
func (e *axExecutor) RunTurn(ctx context.Context, sessionID, prompt string) (string, error) {
	trimmedLeft := strings.TrimLeftFunc(prompt, unicode.IsSpace)
	isClusterAgent := strings.HasPrefix(trimmedLeft, "@cluster-agent-")

	var (
		targetTask  string
		cleanPrompt string
		deleteAfter bool
		taskLabels  map[string]string
		taskSession string
		err         error
	)

	if isClusterAgent {
		targetTask, cleanPrompt, err = RouteClusterAgentPrompt(e.cfg.AXDefaultTask, prompt)
		if err != nil {
			return "", err
		}
	} else {
		cleanPrompt = prompt
		switch e.cfg.AXTaskMode {
		case AXTaskModeSession:
			targetTask = axexec.SessionTaskName(e.cfg.AXDefaultTask, sessionID)
			if strings.TrimSpace(sessionID) != "" {
				taskSession = sessionID
				taskLabels = map[string]string{
					axLabelManagedBy:   axLabelManagedByValue,
					axLabelTaskMode:    AXTaskModeSession,
					axLabelBaseTask:    e.cfg.AXDefaultTask,
					axLabelSessionHash: axexec.SessionHash(sessionID),
				}
			}
		case AXTaskModeEphemeral:
			targetTask, err = axexec.EphemeralTaskName(e.cfg.AXDefaultTask)
			if err != nil {
				return "", err
			}
			deleteAfter = true
			taskSession = sessionID
			taskLabels = map[string]string{
				axLabelManagedBy: axLabelManagedByValue,
				axLabelTaskMode:  AXTaskModeEphemeral,
				axLabelBaseTask:  e.cfg.AXDefaultTask,
			}
		default:
			targetTask = e.cfg.AXDefaultTask
		}
	}

	releaseSession := e.sessionTurns.acquire(ctx, sessionID)
	if releaseSession == nil {
		return "", ctx.Err()
	}
	defer releaseSession()

	atespace := e.cfg.AXAtespace
	taskLock := e.client.AcquireTurn(atespace, targetTask)
	if deleteAfter {
		defer e.client.ReleaseTurnAndDelete(atespace, targetTask, taskLock)
	} else {
		defer e.client.ReleaseTurnAndMaybeSuspend(atespace, targetTask, taskLock)
	}

	if err := e.ensureGateways(ctx, atespace); err != nil {
		return "", err
	}

	createFn := func(createCtx context.Context, createAtespace, createTaskName string) (*axv1alpha1.Task, error) {
		return e.createLazyAgentTask(createCtx, createAtespace, createTaskName, taskSession, taskLabels)
	}
	actor, actorUID, err := e.client.EnsureAndResumeTask(ctx, atespace, targetTask, taskLock, createFn)
	if err != nil {
		return "", err
	}
	return e.execInActor(ctx, atespace, targetTask, actor, actorUID, sessionID, cleanPrompt)
}

func (e *axExecutor) gkeEnvVars() []*axv1alpha1.EnvVar {
	var vars []*axv1alpha1.EnvVar
	if v := strings.TrimSpace(e.cfg.GKEProjectID); v != "" {
		vars = append(vars, &axv1alpha1.EnvVar{Name: "GKE_PROJECT_ID", Value: v})
	}
	if v := strings.TrimSpace(e.cfg.GKEClusterName); v != "" {
		vars = append(vars, &axv1alpha1.EnvVar{Name: "GKE_CLUSTER_NAME", Value: v})
	}
	if v := strings.TrimSpace(e.cfg.GKELocation); v != "" {
		vars = append(vars, &axv1alpha1.EnvVar{Name: "GKE_LOCATION", Value: v})
	}
	if v := strings.TrimSpace(e.cfg.GitHubOrg); v != "" {
		vars = append(vars, &axv1alpha1.EnvVar{Name: "GITHUB_ORG", Value: v})
	}
	return vars
}

func (e *axExecutor) applyGKEEnv(dst map[string]string) {
	if v := strings.TrimSpace(e.cfg.GKEProjectID); v != "" {
		dst["GKE_PROJECT_ID"] = v
	}
	if v := strings.TrimSpace(e.cfg.GKEClusterName); v != "" {
		dst["GKE_CLUSTER_NAME"] = v
	}
	if v := strings.TrimSpace(e.cfg.GKELocation); v != "" {
		dst["GKE_LOCATION"] = v
	}
	if v := strings.TrimSpace(e.cfg.GitHubOrg); v != "" {
		dst["GITHUB_ORG"] = v
	}
}

func (e *axExecutor) buildTaskResources() *axv1alpha1.ResourcesSpec {
	cpu := strings.TrimSpace(e.cfg.AXTaskCPU)
	mem := strings.TrimSpace(e.cfg.AXTaskMemory)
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

// createLazyAgentTask creates the single-container AX Task with empty Commands.
func (e *axExecutor) createLazyAgentTask(ctx context.Context, atespace, targetTask, sessionID string, labels map[string]string) (*axv1alpha1.Task, error) {
	env := []*axv1alpha1.EnvVar{
		{Name: "GOOGLE_GEMINI_BASE_URL", Value: e.inferenceGatewayURL()},
		{Name: "KUBE_PROXY_URL", Value: e.kubeProxyURL()},
		{Name: "KUBE_PROXY_CA_FILE", Value: axEgressCAPath},
		{Name: "CREDENTIAL_PROXY_URL", Value: e.credentialProxyURL()},
		{Name: "CREDENTIAL_PROXY_CA_FILE", Value: axEgressCAPath},
		{Name: "CREDENTIAL_PROXY_TOKEN_FILE", Value: axTokenFile},
		{Name: "SSL_CERT_FILE", Value: axEgressCAPath},
		{Name: "HOME", Value: "/home/agent"},
		{Name: "PLATFORM_AGENT_HOME", Value: "/opt/data"},
	}
	env = append(env, e.gkeEnvVars()...)
	spec := &axv1alpha1.TaskSpec{
		Debug: true,
		Profile: &axv1alpha1.Profile{
			Image:     strings.TrimSpace(e.cfg.AXAgentImage),
			Resources: e.buildTaskResources(),
		},
		Env:       env,
		SessionId: sessionID,
	}
	if gw := strings.TrimSpace(e.cfg.AXAgentGatewayName); gw != "" {
		spec.Gateway = &axv1alpha1.GatewayRef{Name: gw}
		stamped := make(map[string]string, len(labels)+1)
		for k, v := range labels {
			stamped[k] = v
		}
		stamped[axexec.LabelGatewayHash] = axexec.GatewaySpecHash(e.buildAgentGateway(atespace).GetSpec())
		labels = stamped
	}
	return e.client.CreateOrGetTask(ctx, atespace, targetTask, labels, spec)
}

func axToolPolicy() (coreagentwire.Policy, error) {
	grant, err := (toolgrant.Policy{
		ReadFiles: true,
		Shell:     true,
	}).CoreAgent(axDefaultWorkdir)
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

func (e *axExecutor) historyKey(sessionID string) string {
	return axHistoryKVPrefix + sessionID
}

func (e *axExecutor) loadHistory(ctx context.Context, sessionID string) ([]json.RawMessage, error) {
	e.historyMu.Lock()
	kv := e.historyKV
	if kv == nil {
		cached := e.memHistory[sessionID]
		e.historyMu.Unlock()
		return cloneRawMessages(cached), nil
	}
	e.historyMu.Unlock()

	entry, err := kv.Get(ctx, e.historyKey(sessionID))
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
	plain, err := decodeHistoryPayload(raw)
	if err != nil {
		return nil, fmt.Errorf("decode AX session history %s: %w", sessionID, err)
	}
	var history []json.RawMessage
	if err := json.Unmarshal(plain, &history); err != nil {
		return nil, fmt.Errorf("unmarshal AX session history %s: %w", sessionID, err)
	}
	return history, nil
}

func (e *axExecutor) saveHistory(ctx context.Context, sessionID string, history []json.RawMessage) error {
	e.historyMu.Lock()
	kv := e.historyKV
	if kv == nil {
		e.memHistory[sessionID] = cloneRawMessages(history)
		e.historyMu.Unlock()
		return nil
	}
	e.historyMu.Unlock()

	payload, err := encodeHistoryPayload(history)
	if err != nil {
		return fmt.Errorf("encode AX session history %s: %w", sessionID, err)
	}
	if _, err := kv.Put(ctx, e.historyKey(sessionID), payload); err != nil {
		return fmt.Errorf("write AX session history %s: %w", sessionID, err)
	}
	return nil
}

func encodeHistoryPayload(history []json.RawMessage) ([]byte, error) {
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

func decodeHistoryPayload(raw []byte) ([]byte, error) {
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

func cloneRawMessages(src []json.RawMessage) []json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make([]json.RawMessage, len(src))
	for i, item := range src {
		dst[i] = append(json.RawMessage(nil), item...)
	}
	return dst
}

func foldHistory(prior, pending []json.RawMessage) []json.RawMessage {
	updated := cloneRawMessages(prior)
	for _, ev := range pending {
		if coreagentwire.IsHistoryBoundary(ev) {
			updated = nil
		}
		updated = append(updated, append(json.RawMessage(nil), ev...))
	}
	return updated
}

type decodedCoreAgentTurn struct {
	sawResult bool
	result    coreagentwire.Event
	pending   []json.RawMessage
}

func decodeCoreAgentOutput(stdout []byte) (decodedCoreAgentTurn, error) {
	reader := bufio.NewReaderSize(bytes.NewReader(stdout), 64<<10)
	var (
		out    decodedCoreAgentTurn
		inited bool
		ended  bool
	)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return decodedCoreAgentTurn{}, fmt.Errorf("read core-agent-harness output: %w", err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > coreagentwire.MaxEnvelopeBytes {
			return decodedCoreAgentTurn{}, fmt.Errorf("core-agent-harness output line exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
		}
		if len(trimmed) > 0 {
			var ev coreagentwire.Event
			if uErr := json.Unmarshal(trimmed, &ev); uErr != nil {
				return decodedCoreAgentTurn{}, fmt.Errorf("decode core-agent-harness event: %w", uErr)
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

func (e *axExecutor) execInActor(ctx context.Context, atespace, targetTask, actor, actorUID, sessionID, cleanPrompt string) (string, error) {
	history, err := e.loadHistory(ctx, sessionID)
	if err != nil {
		return "", err
	}
	policy, err := axToolPolicy()
	if err != nil {
		return "", err
	}
	turnPrompt := axexec.AppendModelIdentity(cleanPrompt, e.resolveModelIdentity(ctx))
	envelopeBytes, err := json.Marshal(coreagentwire.Envelope{
		Message: turnPrompt,
		Session: sessionID,
		History: history,
		Policy:  policy,
	})
	if err != nil {
		return "", fmt.Errorf("encode core-agent envelope: %w", err)
	}
	if len(envelopeBytes) > coreagentwire.MaxEnvelopeBytes {
		return "", fmt.Errorf("core-agent envelope exceeds %d bytes", coreagentwire.MaxEnvelopeBytes)
	}
	envelopeBytes = append(envelopeBytes, '\n')

	env := map[string]string{
		"HERMES_SESSION_ID": sessionID,
	}
	e.applyGKEEnv(env)

	var grantOpts *axexec.GrantOptions
	if kv := e.getHistoryKV(); kv != nil {
		grantOpts = &axexec.GrantOptions{
			KV:       kv,
			Required: true,
			Grant: axgrants.Grant{
				ActorUID:  actorUID,
				TaskName:  targetTask,
				SessionID: sessionID,
				Atespace:  atespace,
				Profile:   e.cfg.Profile,
			},
		}
	}

	res, err := e.client.RunProcess(ctx, atespace, actor, axexec.ProcessSpec{
		Command: []string{
			axCoreAgentBinary,
			"--model", e.axModelName(),
			"--persona-dir", axPlatformPersonaDir,
			"--persona-required",
		},
		Cwd:   axDefaultWorkdir,
		Env:   env,
		Stdin: envelopeBytes,
	}, grantOpts)
	if err != nil {
		return "", err
	}

	decoded, err := decodeCoreAgentOutput(res.Stdout)
	if err != nil {
		stderrText := strings.TrimSpace(string(res.Stderr))
		if stderrText != "" {
			return "", fmt.Errorf("%w (exit %d; stderr: %s)", err, res.ExitCode, stderrText)
		}
		return "", fmt.Errorf("%w (exit %d)", err, res.ExitCode)
	}
	if !decoded.sawResult {
		stderrText := strings.TrimSpace(string(res.Stderr))
		if stderrText != "" {
			return "", fmt.Errorf("core-agent-harness exited with code %d without a result event: %s", res.ExitCode, stderrText)
		}
		return "", fmt.Errorf("core-agent-harness exited with code %d without a result event", res.ExitCode)
	}
	if decoded.result.Failed {
		msg := strings.TrimSpace(decoded.result.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stderr))
		}
		if msg == "" {
			return "", fmt.Errorf("core-agent-harness turn failed (exit %d)", res.ExitCode)
		}
		return "", fmt.Errorf("core-agent-harness turn failed: %s", msg)
	}

	updatedHistory := foldHistory(history, decoded.pending)
	if err := e.saveHistory(ctx, sessionID, updatedHistory); err != nil {
		return "", err
	}
	return decoded.result.Text, nil
}
