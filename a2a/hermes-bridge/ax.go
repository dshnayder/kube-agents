package hermesbridge

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/nats-io/nats.go/jetstream"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/gke-labs/kube-agents/a2a/axgrants"
	"github.com/gke-labs/kube-agents/a2a/lib/coreagentwire"
	"github.com/gke-labs/kube-agents/a2a/lib/persona/toolgrant"
)

const (
	// ExecutorAX runs each turn inside a single-container AX task over atenet-router.
	ExecutorAX = "ax"

	// DefaultAXServerAddr is the in-cluster gRPC address for ax-server.
	DefaultAXServerAddr = "ax-server.ax-system.svc.cluster.local:8080"
	// DefaultAXAtespace is the default Substrate namespace for AX tasks.
	DefaultAXAtespace = "default"
	// DefaultAXTaskName is the default AX task name when the prompt names none.
	DefaultAXTaskName = "platform-agent"
	// AXTaskModeShared routes all non-cluster-agent turns to one shared AX task.
	AXTaskModeShared = "shared"
	// AXTaskModeSession creates one AX task per session ID and reaps idle tasks after AXSessionTTL.
	AXTaskModeSession = "session"
	// AXTaskModeEphemeral creates a new AX task per turn and deletes it when the turn finishes.
	AXTaskModeEphemeral = "ephemeral"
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
	DefaultAtenetRouterAddr = "atenet-router.ate-system.svc.cluster.local:443"
	// DefaultAtenetServerName is the TLS server name for atenet-router.
	DefaultAtenetServerName = "atenet-router.ate-system.svc"
	// DefaultAtenetCertFile is the projected PodCertificate bundle path.
	DefaultAtenetCertFile = "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
	// DefaultAtenetCAFile is the projected ClusterTrustBundle CA path.
	DefaultAtenetCAFile = "/run/servicedns-ca/trust-bundle.pem"

	axTargetActorHeader       = "ate-target-actor"
	axCoreAgentBinary         = "/usr/local/bin/core-agent-harness"
	axPlatformPersonaDir      = "/usr/share/kube-agents/persona/platform"
	axDefaultWorkdir          = "/workspace"
	axEgressCAPath            = "/run/ate/egress-trust-bundle/trust-bundle.pem"
	axTokenFile               = "/ax/token"
	axHistoryKVPrefix         = "ax-history."
	axActorJWTExpirationSecs  = int64(900)
	axStdinChunkBytes         = 64 << 10
	axResumeInitialBackoff    = 200 * time.Millisecond
	axResumeMaxBackoff        = 2 * time.Second
	axResumeRetryWindow       = 30 * time.Second
	axReadyPollInterval       = 250 * time.Millisecond
	axReResumeInterval        = time.Second
	axSuspendTimeout           = 30 * time.Second
	axDeleteTimeout            = 30 * time.Second
	axSessionReapInterval      = time.Minute
	axListPageSize             = int32(500)
	axSignalTimeout            = 5 * time.Second
	axGetProcessPollInterval   = 100 * time.Millisecond
	axMaxStreamReconnectErrors = 5
	axDefaultGrantTTL          = 2 * time.Hour
	axGrantCleanupTimeout      = 5 * time.Second
	credentialProxyTLSPort     = 8767
	credentialProxyAudienceID  = "kubeagents-credential-proxy"

	axLabelManagedBy      = "kube-agents.gke.io/managed-by"
	axLabelManagedByValue = "hermes-bridge"
	axLabelTaskMode       = "kube-agents.gke.io/task-mode"
	axLabelBaseTask       = "kube-agents.gke.io/base-task"
	axLabelSessionHash    = "kube-agents.gke.io/session-hash"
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
	cfg Config

	axConn     *grpc.ClientConn
	routerConn *grpc.ClientConn
	axClient   axv1alpha1.AXClient
	procClient ateenvv1alpha.ProcessServiceClient

	gatewayMu       sync.Mutex
	gatewaysEnsured map[string]bool

	lifecycleMu    sync.Mutex
	activeTurns    map[string]int
	lastActive     map[string]time.Time
	lifecycleLocks map[string]*sync.Mutex

	sessionTurns sessionTurns

	historyMu  sync.Mutex
	historyKV  jetstream.KeyValue
	memHistory map[string][]json.RawMessage

	resumeInitialBackoff   time.Duration
	resumeMaxBackoff       time.Duration
	resumeRetryWindow      time.Duration
	readyPollInterval      time.Duration
	reResumeInterval       time.Duration
	suspendTimeout         time.Duration
	deleteTimeout          time.Duration
	getProcessPollInterval time.Duration
	sessionReapInterval    time.Duration
	nowFunc                func() time.Time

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
	axAddr := stripGRPCScheme(cfg.AXServerAddr)
	if axAddr == "" {
		return nil, fmt.Errorf("executor %q requires AXServerAddr", ExecutorAX)
	}
	routerRaw := strings.TrimSpace(cfg.AtenetRouterAddr)
	useInsecure := cfg.AtenetInsecure || strings.HasPrefix(routerRaw, "http://")
	routerAddr := stripGRPCScheme(routerRaw)
	if routerAddr == "" {
		return nil, fmt.Errorf("executor %q requires AtenetRouterAddr", ExecutorAX)
	}

	axConn, err := grpc.NewClient(axAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial ax-server %q: %w", axAddr, err)
	}

	var routerCreds credentials.TransportCredentials
	if useInsecure {
		routerCreds = insecure.NewCredentials()
	} else {
		creds, err := buildAtenetTLSCredentials(cfg.AtenetCAFile, cfg.AtenetCertFile, cfg.AtenetServerName)
		if err != nil {
			_ = axConn.Close()
			return nil, err
		}
		routerCreds = creds
	}

	routerConn, err := grpc.NewClient(routerAddr, grpc.WithTransportCredentials(routerCreds))
	if err != nil {
		_ = axConn.Close()
		return nil, fmt.Errorf("dial atenet-router %q: %w", routerAddr, err)
	}

	exec := &axExecutor{
		cfg:                    cfg,
		axConn:                 axConn,
		routerConn:             routerConn,
		axClient:               axv1alpha1.NewAXClient(axConn),
		procClient:             ateenvv1alpha.NewProcessServiceClient(routerConn),
		gatewaysEnsured:        make(map[string]bool),
		activeTurns:            make(map[string]int),
		lastActive:             make(map[string]time.Time),
		lifecycleLocks:         make(map[string]*sync.Mutex),
		memHistory:             make(map[string][]json.RawMessage),
		resumeInitialBackoff:   axResumeInitialBackoff,
		resumeMaxBackoff:       axResumeMaxBackoff,
		resumeRetryWindow:      axResumeRetryWindow,
		readyPollInterval:      axReadyPollInterval,
		reResumeInterval:       axReResumeInterval,
		suspendTimeout:         axSuspendTimeout,
		deleteTimeout:          axDeleteTimeout,
		getProcessPollInterval: axGetProcessPollInterval,
		sessionReapInterval:    axSessionReapInterval,
		nowFunc:                time.Now,
	}
	if (cfg.AXTaskMode == AXTaskModeSession || cfg.AXTaskMode == AXTaskModeEphemeral) && cfg.AXSessionTTL > 0 {
		reaperCtx, cancel := context.WithCancel(context.Background())
		exec.reaperCancel = cancel
		exec.reaperWG.Add(1)
		go exec.runSessionReaper(reaperCtx)
	}
	return exec, nil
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

func buildAtenetTLSCredentials(caFile, certFile, serverName string) (credentials.TransportCredentials, error) {
	caPath := strings.TrimSpace(caFile)
	certPath := strings.TrimSpace(certFile)
	if caPath == "" {
		return nil, fmt.Errorf("executor %q requires AtenetCAFile when TLS is enabled", ExecutorAX)
	}
	if certPath == "" {
		return nil, fmt.Errorf("executor %q requires AtenetCertFile when TLS is enabled", ExecutorAX)
	}
	caPEM, err := os.ReadFile(caPath) // #nosec G304 -- path comes from operator configuration
	if err != nil {
		return nil, fmt.Errorf("read AtenetCAFile %q: %w", caPath, err)
	}
	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse AtenetCAFile %q: no PEM certificates found", caPath)
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: strings.TrimSpace(serverName),
		RootCAs:    rootCAs,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, loadErr := tls.LoadX509KeyPair(certPath, certPath)
			if loadErr != nil {
				return nil, fmt.Errorf("load client certificate %q: %w", certPath, loadErr)
			}
			return &cert, nil
		},
	}
	return credentials.NewTLS(tlsCfg), nil
}

func stripGRPCScheme(addr string) string {
	trimmed := strings.TrimSpace(addr)
	trimmed = strings.TrimPrefix(trimmed, "http://")
	trimmed = strings.TrimPrefix(trimmed, "https://")
	return strings.TrimSpace(trimmed)
}

func (e *axExecutor) Close() error {
	if e.reaperCancel != nil {
		e.reaperCancel()
		e.reaperWG.Wait()
	}
	var firstErr error
	if e.routerConn != nil {
		if err := e.routerConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.axConn != nil {
		if err := e.axConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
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
		if err := e.reconcileGateway(ctx, desired); err != nil {
			return err
		}
	}
	e.gatewaysEnsured[atespace] = true
	return nil
}

func (e *axExecutor) reconcileGateway(ctx context.Context, desired *axv1alpha1.Gateway) error {
	atespace := desired.GetMetadata().GetAtespace()
	name := desired.GetMetadata().GetName()
	existing, err := e.axClient.GetGateway(ctx, &axv1alpha1.GetGatewayRequest{
		Atespace: atespace,
		Name:     name,
	})
	if status.Code(err) == codes.NotFound {
		_, createErr := e.axClient.CreateGateway(ctx, &axv1alpha1.CreateGatewayRequest{
			Gateway: desired,
		})
		if createErr == nil {
			return nil
		}
		if status.Code(createErr) != codes.AlreadyExists {
			return fmt.Errorf("create AX gateway %s/%s: %w", atespace, name, createErr)
		}
		existing, err = e.axClient.GetGateway(ctx, &axv1alpha1.GetGatewayRequest{
			Atespace: atespace,
			Name:     name,
		})
	}
	if err != nil {
		return fmt.Errorf("get AX gateway %s/%s: %w", atespace, name, err)
	}
	if proto.Equal(existing.GetSpec(), desired.GetSpec()) {
		return nil
	}
	if _, err := e.axClient.UpdateGateway(ctx, &axv1alpha1.UpdateGatewayRequest{
		Gateway: desired,
	}); err != nil {
		return fmt.Errorf("update AX gateway %s/%s: %w", atespace, name, err)
	}
	return nil
}

func (e *axExecutor) now() time.Time {
	if e.nowFunc != nil {
		return e.nowFunc()
	}
	return time.Now()
}

func (e *axExecutor) taskKey(atespace, targetTask string) string {
	return atespace + "/" + targetTask
}

func (e *axExecutor) lockForKey(key string) *sync.Mutex {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	lk, ok := e.lifecycleLocks[key]
	if !ok {
		lk = &sync.Mutex{}
		e.lifecycleLocks[key] = lk
	}
	return lk
}

func (e *axExecutor) acquireTurn(key string) *sync.Mutex {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	e.activeTurns[key]++
	e.lastActive[key] = e.now()
	lk, ok := e.lifecycleLocks[key]
	if !ok {
		lk = &sync.Mutex{}
		e.lifecycleLocks[key] = lk
	}
	return lk
}

func (e *axExecutor) releaseTurnAndMaybeSuspend(atespace, targetTask string, taskLock *sync.Mutex) {
	key := e.taskKey(atespace, targetTask)
	e.lifecycleMu.Lock()
	e.activeTurns[key]--
	remaining := e.activeTurns[key]
	if remaining < 0 {
		e.activeTurns[key] = 0
		remaining = 0
	}
	e.lastActive[key] = e.now()
	e.lifecycleMu.Unlock()
	if remaining > 0 {
		return
	}

	taskLock.Lock()
	defer taskLock.Unlock()

	e.lifecycleMu.Lock()
	stillIdle := e.activeTurns[key] == 0
	e.lifecycleMu.Unlock()
	if !stillIdle {
		return
	}

	e.suspendSingleTask(atespace, targetTask)
}

func (e *axExecutor) releaseTurnAndDelete(atespace, targetTask string, taskLock *sync.Mutex) {
	key := e.taskKey(atespace, targetTask)
	e.lifecycleMu.Lock()
	e.activeTurns[key]--
	remaining := e.activeTurns[key]
	if remaining < 0 {
		e.activeTurns[key] = 0
		remaining = 0
	}
	e.lifecycleMu.Unlock()
	if remaining > 0 {
		return
	}

	taskLock.Lock()
	defer taskLock.Unlock()

	e.lifecycleMu.Lock()
	stillIdle := e.activeTurns[key] == 0
	e.lifecycleMu.Unlock()
	if !stillIdle {
		return
	}

	e.deleteSingleTask(atespace, targetTask)

	e.lifecycleMu.Lock()
	if e.activeTurns[key] == 0 {
		delete(e.activeTurns, key)
		delete(e.lastActive, key)
		delete(e.lifecycleLocks, key)
	}
	e.lifecycleMu.Unlock()
}

func (e *axExecutor) suspendSingleTask(atespace, taskName string) {
	suspendCtx, cancel := context.WithTimeout(context.Background(), e.suspendTimeout)
	defer cancel()
	if _, err := e.axClient.SuspendTask(suspendCtx, &axv1alpha1.SuspendTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	}); err != nil && status.Code(err) != codes.NotFound && e.cfg.Logger != nil {
		e.cfg.Logger.Warn("failed to suspend idle AX task", "atespace", atespace, "task", taskName, "err", err)
	}
}

func (e *axExecutor) deleteSingleTask(atespace, taskName string) {
	timeout := e.deleteTimeout
	if timeout <= 0 {
		timeout = axDeleteTimeout
	}
	delCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if _, err := e.axClient.DeleteTask(delCtx, &axv1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	}); err != nil && status.Code(err) != codes.NotFound && e.cfg.Logger != nil {
		e.cfg.Logger.Warn("failed to delete AX task", "atespace", atespace, "task", taskName, "err", err)
	}
}

// DeleteSessionTask deletes the session AX task for sessionID.
// It ignores NotFound errors and never deletes the shared base task.
func (e *axExecutor) DeleteSessionTask(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	atespace := e.cfg.AXAtespace
	targetTask := sessionTaskName(e.cfg.AXDefaultTask, sessionID)
	key := e.taskKey(atespace, targetTask)
	taskLock := e.lockForKey(key)
	taskLock.Lock()
	defer taskLock.Unlock()

	_, err := e.axClient.DeleteTask(ctx, &axv1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     targetTask,
	})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("delete AX session task %s/%s: %w", atespace, targetTask, err)
	}

	e.lifecycleMu.Lock()
	if e.activeTurns[key] == 0 {
		delete(e.activeTurns, key)
		delete(e.lastActive, key)
		delete(e.lifecycleLocks, key)
	}
	e.lifecycleMu.Unlock()
	return nil
}

func sanitizeDNSLabel(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(lower))
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-")
	if clean == "" {
		return "agent"
	}
	return clean
}

func managedTaskBase(baseTask string, suffixLen int) string {
	base := sanitizeDNSLabel(baseTask)
	maxBase := 63 - suffixLen
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-")
		if base == "" {
			base = "agent"
		}
	}
	return base
}

func sessionHash(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:])[:12]
}

// sessionTaskName builds a deterministic DNS-safe AX task name for one session.
func sessionTaskName(baseTask, sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		return baseTask
	}
	suffix := "-s-" + sessionHash(sessionID)
	return managedTaskBase(baseTask, len(suffix)) + suffix
}

// ephemeralTaskName builds a unique DNS-safe AX task name for one turn.
func ephemeralTaskName(baseTask string) (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate ephemeral AX task suffix: %w", err)
	}
	suffix := "-t-" + hex.EncodeToString(raw[:])
	return managedTaskBase(baseTask, len(suffix)) + suffix, nil
}

func isManagedTaskName(baseTask, taskMode, taskName string) bool {
	if strings.HasPrefix(taskName, "cluster-agent-") {
		return false
	}
	const suffixLen = 15 // "-s-" or "-t-" plus 12 hex characters
	base := managedTaskBase(baseTask, suffixLen)
	switch taskMode {
	case AXTaskModeSession:
		return strings.HasPrefix(taskName, base+"-s-")
	case AXTaskModeEphemeral:
		return strings.HasPrefix(taskName, base+"-t-")
	default:
		return false
	}
}

func (e *axExecutor) runSessionReaper(ctx context.Context) {
	defer e.reaperWG.Done()
	interval := e.sessionReapInterval
	if interval <= 0 {
		interval = axSessionReapInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.reapExpiredTasks(ctx)
		}
	}
}

func (e *axExecutor) reapExpiredTasks(ctx context.Context) {
	if e.cfg.AXSessionTTL <= 0 {
		return
	}
	atespace := e.cfg.AXAtespace
	now := e.now()
	var pageToken string
	for {
		if ctx.Err() != nil {
			return
		}
		resp, err := e.axClient.ListTasks(ctx, &axv1alpha1.ListTasksRequest{
			Atespace:  atespace,
			PageSize:  axListPageSize,
			PageToken: pageToken,
		})
		if err != nil {
			if ctx.Err() == nil && e.cfg.Logger != nil {
				e.cfg.Logger.Warn("failed to list AX tasks for TTL reap", "atespace", atespace, "err", err)
			}
			return
		}
		for _, task := range resp.GetTasks() {
			e.maybeReapTask(ctx, atespace, task, now)
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			return
		}
	}
}

func (e *axExecutor) maybeReapTask(ctx context.Context, atespace string, task *axv1alpha1.Task, now time.Time) {
	meta := task.GetMetadata()
	if meta == nil {
		return
	}
	labels := meta.GetLabels()
	if labels[axLabelManagedBy] != axLabelManagedByValue {
		return
	}
	mode := labels[axLabelTaskMode]
	if mode != AXTaskModeSession && mode != AXTaskModeEphemeral {
		return
	}
	taskName := meta.GetName()
	if taskName == "" || taskName == e.cfg.AXDefaultTask {
		return
	}
	baseTask := labels[axLabelBaseTask]
	if baseTask == "" {
		baseTask = e.cfg.AXDefaultTask
	}
	if !isManagedTaskName(baseTask, mode, taskName) {
		return
	}
	if mode == AXTaskModeSession {
		state := task.GetStatus().GetState()
		if state != axv1alpha1.TaskState_TASK_STATE_SUSPENDED &&
			state != axv1alpha1.TaskState_TASK_STATE_CRASHED &&
			state != axv1alpha1.TaskState_TASK_STATE_UNSPECIFIED {
			return
		}
	}

	key := e.taskKey(atespace, taskName)
	e.lifecycleMu.Lock()
	if e.activeTurns[key] > 0 {
		e.lifecycleMu.Unlock()
		return
	}
	localLast := e.lastActive[key]
	e.lifecycleMu.Unlock()

	lastSeen := taskLastActivityTime(task, localLast)
	if lastSeen.IsZero() || now.Sub(lastSeen) <= e.cfg.AXSessionTTL {
		return
	}

	taskLock := e.lockForKey(key)
	taskLock.Lock()
	defer taskLock.Unlock()

	e.lifecycleMu.Lock()
	if e.activeTurns[key] > 0 {
		e.lifecycleMu.Unlock()
		return
	}
	localLast = e.lastActive[key]
	e.lifecycleMu.Unlock()

	lastSeen = taskLastActivityTime(task, localLast)
	if lastSeen.IsZero() || now.Sub(lastSeen) <= e.cfg.AXSessionTTL {
		return
	}

	timeout := e.deleteTimeout
	if timeout <= 0 {
		timeout = axDeleteTimeout
	}
	delCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := e.axClient.DeleteTask(delCtx, &axv1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	}); err != nil && status.Code(err) != codes.NotFound {
		if e.cfg.Logger != nil {
			e.cfg.Logger.Warn("failed to reap expired AX task", "atespace", atespace, "task", taskName, "err", err)
		}
		return
	}

	e.lifecycleMu.Lock()
	if e.activeTurns[key] == 0 {
		delete(e.activeTurns, key)
		delete(e.lastActive, key)
		delete(e.lifecycleLocks, key)
	}
	e.lifecycleMu.Unlock()
}

// taskLastActivityTime computes the most recent activity timestamp for task
// across local turn state, resource metadata, and AX status conditions.
func taskLastActivityTime(task *axv1alpha1.Task, localLast time.Time) time.Time {
	meta := task.GetMetadata()
	best := maxTimestamp(localLast, protoTimestamp(meta.GetUpdateTime()), protoTimestamp(meta.GetCreateTime()))
	for _, cond := range task.GetStatus().GetConditions() {
		best = maxTimestamp(best, protoTimestamp(cond.GetUpdateTime()))
	}
	return best
}

func protoTimestamp(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

func maxTimestamp(times ...time.Time) time.Time {
	var best time.Time
	for _, t := range times {
		if t.After(best) {
			best = t
		}
	}
	return best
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
			targetTask = sessionTaskName(e.cfg.AXDefaultTask, sessionID)
			if strings.TrimSpace(sessionID) != "" {
				taskSession = sessionID
				taskLabels = map[string]string{
					axLabelManagedBy:   axLabelManagedByValue,
					axLabelTaskMode:    AXTaskModeSession,
					axLabelBaseTask:    e.cfg.AXDefaultTask,
					axLabelSessionHash: sessionHash(sessionID),
				}
			}
		case AXTaskModeEphemeral:
			targetTask, err = ephemeralTaskName(e.cfg.AXDefaultTask)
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
	key := e.taskKey(atespace, targetTask)
	taskLock := e.acquireTurn(key)
	if deleteAfter {
		defer e.releaseTurnAndDelete(atespace, targetTask, taskLock)
	} else {
		defer e.releaseTurnAndMaybeSuspend(atespace, targetTask, taskLock)
	}

	createFn := func(createCtx context.Context, createAtespace, createTaskName string) (*axv1alpha1.Task, error) {
		return e.createLazyAgentTask(createCtx, createAtespace, createTaskName, taskSession, taskLabels)
	}
	actor, actorUID, err := e.ensureAndResumeTask(ctx, atespace, targetTask, taskLock, createFn)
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

type lazyTaskCreator func(ctx context.Context, atespace, taskName string) (*axv1alpha1.Task, error)

func (e *axExecutor) ensureAndResumeTask(
	ctx context.Context,
	atespace, targetTask string,
	taskLock *sync.Mutex,
	createFn lazyTaskCreator,
) (actor, actorUID string, err error) {
	if err := e.ensureGateways(ctx, atespace); err != nil {
		return "", "", err
	}

	taskLock.Lock()
	defer taskLock.Unlock()

	task, err := e.axClient.GetTask(ctx, &axv1alpha1.GetTaskRequest{
		Atespace: atespace,
		Name:     targetTask,
	})
	if status.Code(err) == codes.NotFound {
		task, err = createFn(ctx, atespace, targetTask)
	}
	if err != nil {
		return "", "", fmt.Errorf("get or create AX task %s/%s: %w", atespace, targetTask, err)
	}

	if isTaskRunningAndReady(task) {
		return task.GetStatus().GetActor(), strings.TrimSpace(task.GetStatus().GetActorUid()), nil
	}

	if task.GetStatus().GetState() != axv1alpha1.TaskState_TASK_STATE_RUNNING {
		resumed, err := e.resumeWithBackoff(ctx, atespace, targetTask)
		if err != nil {
			return "", "", fmt.Errorf("resume AX task %s/%s: %w", atespace, targetTask, err)
		}
		if isTaskRunningAndReady(resumed) {
			return resumed.GetStatus().GetActor(), strings.TrimSpace(resumed.GetStatus().GetActorUid()), nil
		}
	}

	lastResume := time.Now()
	ticker := time.NewTicker(e.readyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-ticker.C:
		}

		task, err = e.axClient.GetTask(ctx, &axv1alpha1.GetTaskRequest{
			Atespace: atespace,
			Name:     targetTask,
		})
		if err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			if isTransientAXCode(status.Code(err)) {
				continue
			}
			return "", "", fmt.Errorf("poll AX task %s/%s: %w", atespace, targetTask, err)
		}
		if isTaskRunningAndReady(task) {
			return task.GetStatus().GetActor(), strings.TrimSpace(task.GetStatus().GetActorUid()), nil
		}

		needsResume := task.GetStatus().GetState() != axv1alpha1.TaskState_TASK_STATE_RUNNING ||
			!hasTaskConditionTrue(task, axv1alpha1.ConditionWorkspaceReady)
		if needsResume && time.Since(lastResume) >= e.reResumeInterval {
			lastResume = time.Now()
			resumed, resumeErr := e.resumeWithBackoff(ctx, atespace, targetTask)
			if resumeErr != nil && status.Code(resumeErr) != codes.FailedPrecondition {
				return "", "", fmt.Errorf("re-resume AX task %s/%s: %w", atespace, targetTask, resumeErr)
			}
			if isTaskRunningAndReady(resumed) {
				return resumed.GetStatus().GetActor(), strings.TrimSpace(resumed.GetStatus().GetActorUid()), nil
			}
		}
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
	}
	return e.createOrGetTask(ctx, atespace, targetTask, labels, spec)
}

func (e *axExecutor) createOrGetTask(ctx context.Context, atespace, taskName string, labels map[string]string, spec *axv1alpha1.TaskSpec) (*axv1alpha1.Task, error) {
	created, err := e.axClient.CreateTask(ctx, &axv1alpha1.CreateTaskRequest{
		Task: &axv1alpha1.Task{
			Metadata: &axv1alpha1.ObjectMeta{
				Atespace: atespace,
				Name:     taskName,
				Labels:   labels,
			},
			Spec: spec,
		},
	})
	if status.Code(err) == codes.AlreadyExists {
		return e.axClient.GetTask(ctx, &axv1alpha1.GetTaskRequest{
			Atespace: atespace,
			Name:     taskName,
		})
	}
	return created, err
}

func (e *axExecutor) resumeWithBackoff(ctx context.Context, atespace, targetTask string) (*axv1alpha1.Task, error) {
	deadline := time.Now().Add(e.resumeRetryWindow)
	backoff := e.resumeInitialBackoff
	for {
		task, err := e.axClient.ResumeTask(ctx, &axv1alpha1.ResumeTaskRequest{
			Atespace: atespace,
			Name:     targetTask,
		})
		if err == nil {
			return task, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !isTransientAXError(err) || time.Now().After(deadline) {
			return nil, err
		}
		wait := backoff
		if remaining := time.Until(deadline); wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > e.resumeMaxBackoff {
			backoff = e.resumeMaxBackoff
		}
	}
}

func isTransientAXError(err error) bool {
	if err == nil {
		return false
	}
	if isTransientAXCode(status.Code(err)) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "ResourceExhausted") || strings.Contains(msg, "no worker has room")
}

func isTransientAXCode(code codes.Code) bool {
	return code == codes.Unavailable || code == codes.ResourceExhausted || code == codes.Aborted
}

// isReconnectableStreamError reports whether the bridge can recover a
// StreamProcessOutput error from the last received byte offsets.
// Envoy route timeouts reset an active HTTP/2 stream after response headers.
// grpc-go reports these resets as Internal, Unknown, or Canceled while the
// caller context stays active.
func isReconnectableStreamError(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted,
		codes.Internal, codes.Unknown, codes.Canceled:
		return true
	default:
		return false
	}
}

func isTaskRunningAndReady(task *axv1alpha1.Task) bool {
	if task == nil || task.GetStatus() == nil {
		return false
	}
	st := task.GetStatus()
	return st.GetState() == axv1alpha1.TaskState_TASK_STATE_RUNNING &&
		strings.TrimSpace(st.GetActor()) != "" &&
		hasTaskConditionTrue(task, axv1alpha1.ConditionReady)
}

func hasTaskConditionTrue(task *axv1alpha1.Task, condType string) bool {
	if task == nil || task.GetStatus() == nil {
		return false
	}
	for _, cond := range task.GetStatus().GetConditions() {
		if cond.GetType() == condType && strings.EqualFold(cond.GetStatus(), "True") {
			return true
		}
	}
	return false
}

type actorProcessSpec struct {
	Command []string
	Cwd     string
	Env     map[string]string
	Stdin   []byte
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
	envelopeBytes, err := json.Marshal(coreagentwire.Envelope{
		Message: cleanPrompt,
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

	if kv := e.getHistoryKV(); kv != nil && actorUID != "" {
		now := e.now()
		expiresAt := now.Add(axDefaultGrantTTL)
		if deadline, ok := ctx.Deadline(); ok && deadline.After(now) {
			expiresAt = deadline
		}
		grant := axgrants.Grant{
			ActorUID:  actorUID,
			TaskName:  targetTask,
			SessionID: sessionID,
			Atespace:  atespace,
			Profile:   e.cfg.Profile,
			ExpiresAt: expiresAt,
		}
		if err := axgrants.Put(ctx, kv, grant); err != nil {
			return "", fmt.Errorf("publish AX actor grant for %s: %w", targetTask, err)
		}
		defer func() {
			delCtx, cancel := context.WithTimeout(context.Background(), axGrantCleanupTimeout)
			defer cancel()
			if delErr := axgrants.Delete(delCtx, kv, actorUID); delErr != nil && e.cfg.Logger != nil {
				e.cfg.Logger.Warn("failed to delete AX actor grant", "actor_uid", actorUID, "task", targetTask, "err", delErr)
			}
		}()
	}

	stdoutBytes, stderrBytes, exitCode, err := e.runProcessInActor(ctx, atespace, actor, actorProcessSpec{
		Command: []string{
			axCoreAgentBinary,
			"--model", e.axModelName(),
			"--persona-dir", axPlatformPersonaDir,
			"--persona-required",
		},
		Cwd:   axDefaultWorkdir,
		Env:   env,
		Stdin: envelopeBytes,
	})
	if err != nil {
		return "", err
	}

	decoded, err := decodeCoreAgentOutput(stdoutBytes)
	if err != nil {
		stderrText := strings.TrimSpace(string(stderrBytes))
		if stderrText != "" {
			return "", fmt.Errorf("%w (exit %d; stderr: %s)", err, exitCode, stderrText)
		}
		return "", fmt.Errorf("%w (exit %d)", err, exitCode)
	}
	if !decoded.sawResult {
		stderrText := strings.TrimSpace(string(stderrBytes))
		if stderrText != "" {
			return "", fmt.Errorf("core-agent-harness exited with code %d without a result event: %s", exitCode, stderrText)
		}
		return "", fmt.Errorf("core-agent-harness exited with code %d without a result event", exitCode)
	}
	if decoded.result.Failed {
		msg := strings.TrimSpace(decoded.result.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(stderrBytes))
		}
		if msg == "" {
			return "", fmt.Errorf("core-agent-harness turn failed (exit %d)", exitCode)
		}
		return "", fmt.Errorf("core-agent-harness turn failed: %s", msg)
	}

	updatedHistory := foldHistory(history, decoded.pending)
	if err := e.saveHistory(ctx, sessionID, updatedHistory); err != nil {
		return "", err
	}
	return decoded.result.Text, nil
}

func (e *axExecutor) runProcessInActor(ctx context.Context, atespace, actor string, spec actorProcessSpec) ([]byte, []byte, int32, error) {
	targetHeader := atespace + "/" + actor
	outCtx := metadata.AppendToOutgoingContext(ctx, axTargetActorHeader, targetHeader)

	useStdin := len(spec.Stdin) > 0
	proc, err := e.procClient.StartProcess(outCtx, &ateenvv1alpha.StartProcessRequest{
		Command: spec.Command,
		Cwd:     spec.Cwd,
		Env:     spec.Env,
		Stdin:   useStdin,
	})
	if err != nil {
		return nil, nil, 0, fmt.Errorf("start process in actor %s: %w", targetHeader, err)
	}
	processID := proc.GetProcessId()

	var exited atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			if exited.Load() {
				return
			}
			sigBase := metadata.AppendToOutgoingContext(context.Background(), axTargetActorHeader, targetHeader)
			sigCtx, cancel := context.WithTimeout(sigBase, axSignalTimeout)
			defer cancel()
			_, _ = e.procClient.SignalProcess(sigCtx, &ateenvv1alpha.SignalProcessRequest{
				ProcessId: processID,
				Signal:    ateenvv1alpha.Signal_SIGNAL_TERM,
			})
		case <-done:
		}
	}()

	var stdinErrCh chan error
	if useStdin {
		stdinErrCh = make(chan error, 1)
		go func() {
			stdinErrCh <- e.writeProcessStdin(outCtx, processID, spec.Stdin)
		}()
	}

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	sawExit := false
	var exitCode int32
	consecutiveErrors := 0

streamLoop:
	for {
		stream, err := e.procClient.StreamProcessOutput(outCtx, &ateenvv1alpha.StreamProcessOutputRequest{
			ProcessId:    processID,
			StdoutOffset: int64(stdoutBuf.Len()),
			StderrOffset: int64(stderrBuf.Len()),
			Follow:       true,
		})
		if err != nil {
			if outCtx.Err() == nil && isReconnectableStreamError(err) &&
				e.shouldRetryStreamError(outCtx, processID, &consecutiveErrors, axMaxStreamReconnectErrors) {
				if e.cfg.Logger != nil {
					e.cfg.Logger.Warn("reopen AX process output stream after open error",
						"actor", targetHeader,
						"process_id", processID,
						"stdout_offset", stdoutBuf.Len(),
						"stderr_offset", stderrBuf.Len(),
						"code", status.Code(err).String(),
						"err", err)
				}
				if waitErr := waitStreamRetry(outCtx, e.getProcessPollInterval); waitErr != nil {
					return nil, nil, 0, waitErr
				}
				continue streamLoop
			}
			return nil, nil, 0, fmt.Errorf("stream process %s output in actor %s: %w", processID, targetHeader, err)
		}

		for {
			msg, recvErr := stream.Recv()
			if msg != nil {
				gotBytes := false
				if outBytes := msg.GetStdout(); len(outBytes) > 0 {
					_, _ = stdoutBuf.Write(outBytes)
					gotBytes = true
				}
				if errBytes := msg.GetStderr(); len(errBytes) > 0 {
					_, _ = stderrBuf.Write(errBytes)
					gotBytes = true
				}
				if gotBytes {
					consecutiveErrors = 0
				}
				if exitProc := msg.GetExit(); exitProc != nil {
					sawExit = true
					exitCode = exitProc.GetExitCode()
					exited.Store(true)
				}
			}
			if errors.Is(recvErr, io.EOF) {
				break streamLoop
			}
			if recvErr != nil {
				if sawExit {
					break streamLoop
				}
				if outCtx.Err() == nil && isReconnectableStreamError(recvErr) &&
					e.shouldRetryStreamError(outCtx, processID, &consecutiveErrors, axMaxStreamReconnectErrors) {
					if e.cfg.Logger != nil {
						e.cfg.Logger.Warn("reopen AX process output stream after recv error",
							"actor", targetHeader,
							"process_id", processID,
							"stdout_offset", stdoutBuf.Len(),
							"stderr_offset", stderrBuf.Len(),
							"code", status.Code(recvErr).String(),
							"err", recvErr)
					}
					if waitErr := waitStreamRetry(outCtx, e.getProcessPollInterval); waitErr != nil {
						return nil, nil, 0, waitErr
					}
					continue streamLoop
				}
				return nil, nil, 0, fmt.Errorf("read process %s output in actor %s: %w", processID, targetHeader, recvErr)
			}
		}
	}

	if stdinErrCh != nil {
		if writeErr := <-stdinErrCh; writeErr != nil && !sawExit && outCtx.Err() != nil {
			return nil, nil, 0, writeErr
		}
	}

	if !sawExit {
		code, pollErr := e.waitForProcessExit(outCtx, processID, targetHeader)
		if pollErr != nil {
			return nil, nil, 0, pollErr
		}
		exitCode = code
		exited.Store(true)
	}

	return stdoutBuf.Bytes(), stderrBuf.Bytes(), exitCode, nil
}

func (e *axExecutor) writeProcessStdin(ctx context.Context, processID string, data []byte) error {
	stream, err := e.procClient.WriteProcessInput(ctx)
	if err != nil {
		return fmt.Errorf("open WriteProcessInput stream for %s: %w", processID, err)
	}
	for offset := 0; offset < len(data); offset += axStdinChunkBytes {
		end := min(offset+axStdinChunkBytes, len(data))
		isLast := end == len(data)
		msg := &ateenvv1alpha.WriteProcessInputRequest{
			Data:  data[offset:end],
			Close: isLast,
		}
		if offset == 0 {
			msg.ProcessId = processID
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
	_, err = stream.CloseAndRecv()
	return err
}

// shouldRetryStreamError checks whether the bridge should reopen StreamProcessOutput
// after a reconnectable error. It resets consecutiveErrors when GetProcess confirms
// that the process still runs. It stops immediately on NotFound and caps
// consecutive failures otherwise.
func (e *axExecutor) shouldRetryStreamError(ctx context.Context, processID string, consecutiveErrors *int, maxErrors int) bool {
	if ctx.Err() != nil {
		return false
	}
	proc, err := e.procClient.GetProcess(ctx, &ateenvv1alpha.GetProcessRequest{
		ProcessId: processID,
	})
	if ctx.Err() != nil {
		return false
	}
	if err == nil {
		if proc.GetState() == ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING {
			*consecutiveErrors = 0
			return true
		}
		*consecutiveErrors++
		return *consecutiveErrors <= maxErrors
	}
	if status.Code(err) == codes.NotFound {
		return false
	}
	*consecutiveErrors++
	return *consecutiveErrors <= maxErrors
}

func waitStreamRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (e *axExecutor) waitForProcessExit(ctx context.Context, processID, targetHeader string) (int32, error) {
	ticker := time.NewTicker(e.getProcessPollInterval)
	defer ticker.Stop()
	for {
		proc, err := e.procClient.GetProcess(ctx, &ateenvv1alpha.GetProcessRequest{
			ProcessId: processID,
		})
		if err != nil {
			return 0, fmt.Errorf("poll process %s in actor %s: %w", processID, targetHeader, err)
		}
		if proc.GetState() == ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED {
			return proc.GetExitCode(), nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}
