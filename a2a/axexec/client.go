// Package axexec provides reusable Agent Executor (AX) and Agent Substrate
// (atenet-router) transport, gateway reconciliation, task lifecycle, process
// execution, and TTL reaping primitives.
package axexec

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	// DefaultServerAddr is the in-cluster gRPC address for ax-server.
	DefaultServerAddr = "ax-server.ax-system.svc.cluster.local:8080"
	// DefaultRouterAddr is the in-cluster gRPC address for atenet-router.
	DefaultRouterAddr = "atenet-router.ate-system.svc.cluster.local:443"
	// DefaultRouterServerName is the TLS server name for atenet-router.
	DefaultRouterServerName = "atenet-router.ate-system.svc"
	// DefaultCertFile is the projected PodCertificate bundle path.
	DefaultCertFile = "/run/podidentity.podcert.ate.dev/credential-bundle.pem"
	// DefaultCAFile is the projected ClusterTrustBundle CA path.
	DefaultCAFile = "/run/servicedns-ca/trust-bundle.pem"
	// DefaultAtespace is the default Substrate namespace for AX tasks.
	DefaultAtespace = "default"

	// TargetActorHeader is the gRPC metadata key that routes atenet-router RPCs.
	TargetActorHeader = "ate-target-actor"

	// TaskModeShared routes turns to one shared AX task.
	TaskModeShared = "shared"
	// TaskModeSession creates one AX task per session ID.
	TaskModeSession = "session"
	// TaskModeEphemeral creates one AX task per turn and deletes it after the turn.
	TaskModeEphemeral = "ephemeral"

	// LabelManagedBy identifies the component that owns a managed AX task.
	LabelManagedBy = "kube-agents.gke.io/managed-by"
	// LabelTaskMode records the task isolation mode on a managed AX task.
	LabelTaskMode = "kube-agents.gke.io/task-mode"
	// LabelBaseTask records the base task name on a managed AX task.
	LabelBaseTask = "kube-agents.gke.io/base-task"
	// LabelSessionHash records the short SHA-256 hash of the session ID.
	LabelSessionHash = "kube-agents.gke.io/session-hash"
	// LabelGatewayHash records the deterministic SHA-256 hash of the bound AX
	// Gateway specification at task creation time.
	LabelGatewayHash = "kube-agents.gke.io/gateway-hash"

	defaultResumeInitialBackoff   = 200 * time.Millisecond
	defaultResumeMaxBackoff       = 2 * time.Second
	defaultResumeRetryWindow      = 30 * time.Second
	defaultReadyPollInterval      = 250 * time.Millisecond
	defaultReResumeInterval       = time.Second
	defaultSuspendTimeout         = 30 * time.Second
	defaultDeleteTimeout          = 30 * time.Second
	defaultGetProcessPollInterval = 100 * time.Millisecond
	defaultSignalTimeout          = 5 * time.Second
	defaultGrantTTL               = 2 * time.Hour
	defaultGrantCleanupTimeout    = 5 * time.Second
)

// Config configures a reusable AX and atenet-router Client.
type Config struct {
	AXServerAddr     string
	RouterAddr       string
	RouterServerName string
	CAFile           string
	CertFile         string
	Insecure         bool
	Logger           *slog.Logger

	ResumeInitialBackoff   time.Duration
	ResumeMaxBackoff       time.Duration
	ResumeRetryWindow      time.Duration
	ReadyPollInterval      time.Duration
	ReResumeInterval       time.Duration
	SuspendTimeout         time.Duration
	DeleteTimeout          time.Duration
	GetProcessPollInterval time.Duration
	SignalTimeout          time.Duration
	GrantTTL               time.Duration
	GrantCleanupTimeout    time.Duration
	Now                    func() time.Time
}

func (c *Config) applyDefaults() {
	if c.ResumeInitialBackoff <= 0 {
		c.ResumeInitialBackoff = defaultResumeInitialBackoff
	}
	if c.ResumeMaxBackoff <= 0 {
		c.ResumeMaxBackoff = defaultResumeMaxBackoff
	}
	if c.ResumeRetryWindow <= 0 {
		c.ResumeRetryWindow = defaultResumeRetryWindow
	}
	if c.ReadyPollInterval <= 0 {
		c.ReadyPollInterval = defaultReadyPollInterval
	}
	if c.ReResumeInterval <= 0 {
		c.ReResumeInterval = defaultReResumeInterval
	}
	if c.SuspendTimeout <= 0 {
		c.SuspendTimeout = defaultSuspendTimeout
	}
	if c.DeleteTimeout <= 0 {
		c.DeleteTimeout = defaultDeleteTimeout
	}
	if c.GetProcessPollInterval <= 0 {
		c.GetProcessPollInterval = defaultGetProcessPollInterval
	}
	if c.SignalTimeout <= 0 {
		c.SignalTimeout = defaultSignalTimeout
	}
	if c.GrantTTL <= 0 {
		c.GrantTTL = defaultGrantTTL
	}
	if c.GrantCleanupTimeout <= 0 {
		c.GrantCleanupTimeout = defaultGrantCleanupTimeout
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// TaskCreator creates a missing AX task on demand.
type TaskCreator func(ctx context.Context, atespace, taskName string) (*axv1alpha1.Task, error)

// Client manages gRPC connections to ax-server and atenet-router and provides
// task lifecycle, gateway reconciliation, process execution, and TTL reaping.
type Client struct {
	cfg Config

	axConn     *grpc.ClientConn
	routerConn *grpc.ClientConn
	axClient   axv1alpha1.AXClient
	procClient ateenvv1alpha.ProcessServiceClient

	lifecycleMu    sync.Mutex
	activeTurns    map[string]int
	lastActive     map[string]time.Time
	lifecycleLocks map[string]*sync.Mutex
}

// NewClient dials ax-server and atenet-router and returns a ready Client.
func NewClient(cfg Config) (*Client, error) {
	cfg.applyDefaults()
	axAddr := StripGRPCScheme(cfg.AXServerAddr)
	if axAddr == "" {
		return nil, fmt.Errorf("axexec requires AXServerAddr")
	}
	routerRaw := strings.TrimSpace(cfg.RouterAddr)
	useInsecure := cfg.Insecure || strings.HasPrefix(routerRaw, "http://")
	routerAddr := StripGRPCScheme(routerRaw)
	if routerAddr == "" {
		return nil, fmt.Errorf("axexec requires RouterAddr")
	}

	axConn, err := grpc.NewClient(axAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial ax-server %q: %w", axAddr, err)
	}

	var routerCreds credentials.TransportCredentials
	if useInsecure {
		routerCreds = insecure.NewCredentials()
	} else {
		creds, err := BuildAtenetTLSCredentials(cfg.CAFile, cfg.CertFile, cfg.RouterServerName)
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

	return &Client{
		cfg:            cfg,
		axConn:         axConn,
		routerConn:     routerConn,
		axClient:       axv1alpha1.NewAXClient(axConn),
		procClient:     ateenvv1alpha.NewProcessServiceClient(routerConn),
		activeTurns:    make(map[string]int),
		lastActive:     make(map[string]time.Time),
		lifecycleLocks: make(map[string]*sync.Mutex),
	}, nil
}

// Close closes the underlying gRPC connections.
func (c *Client) Close() error {
	var firstErr error
	if c.routerConn != nil {
		if err := c.routerConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if c.axConn != nil {
		if err := c.axConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// AXClient returns the underlying ax-server gRPC client.
func (c *Client) AXClient() axv1alpha1.AXClient {
	return c.axClient
}

// ProcessClient returns the underlying atenet-router ProcessService gRPC client.
func (c *Client) ProcessClient() ateenvv1alpha.ProcessServiceClient {
	return c.procClient
}

// SetTiming overrides timing parameters. Intended for tests.
func (c *Client) SetTiming(resumeInitial, resumeMax, readyPoll, reResume, getProcessPoll time.Duration) {
	if resumeInitial > 0 {
		c.cfg.ResumeInitialBackoff = resumeInitial
	}
	if resumeMax > 0 {
		c.cfg.ResumeMaxBackoff = resumeMax
	}
	if readyPoll > 0 {
		c.cfg.ReadyPollInterval = readyPoll
	}
	if reResume > 0 {
		c.cfg.ReResumeInterval = reResume
	}
	if getProcessPoll > 0 {
		c.cfg.GetProcessPollInterval = getProcessPoll
	}
}

// SetNow overrides the clock function. Intended for tests.
func (c *Client) SetNow(fn func() time.Time) {
	if fn != nil {
		c.cfg.Now = fn
	}
}

// BuildAtenetTLSCredentials builds SPIFFE mTLS credentials that reload the
// projected PodCertificate bundle on each TLS handshake.
func BuildAtenetTLSCredentials(caFile, certFile, serverName string) (credentials.TransportCredentials, error) {
	caPath := strings.TrimSpace(caFile)
	certPath := strings.TrimSpace(certFile)
	if caPath == "" {
		return nil, fmt.Errorf("axexec requires CAFile when TLS is enabled")
	}
	if certPath == "" {
		return nil, fmt.Errorf("axexec requires CertFile when TLS is enabled")
	}
	caPEM, err := os.ReadFile(caPath) // #nosec G304 -- path comes from operator configuration
	if err != nil {
		return nil, fmt.Errorf("read CAFile %q: %w", caPath, err)
	}
	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse CAFile %q: no PEM certificates found", caPath)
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

// StripGRPCScheme removes http:// or https:// prefixes from a gRPC target address.
func StripGRPCScheme(addr string) string {
	trimmed := strings.TrimSpace(addr)
	trimmed = strings.TrimPrefix(trimmed, "http://")
	trimmed = strings.TrimPrefix(trimmed, "https://")
	return strings.TrimSpace(trimmed)
}

func (c *Client) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

func taskKey(atespace, taskName string) string {
	return atespace + "/" + taskName
}

// EnsureGateway creates or updates an AX Gateway so its spec matches desired.
func (c *Client) EnsureGateway(ctx context.Context, desired *axv1alpha1.Gateway) error {
	atespace := desired.GetMetadata().GetAtespace()
	name := desired.GetMetadata().GetName()
	existing, err := c.axClient.GetGateway(ctx, &axv1alpha1.GetGatewayRequest{
		Atespace: atespace,
		Name:     name,
	})
	if status.Code(err) == codes.NotFound {
		_, createErr := c.axClient.CreateGateway(ctx, &axv1alpha1.CreateGatewayRequest{
			Gateway: desired,
		})
		if createErr == nil {
			return nil
		}
		if status.Code(createErr) != codes.AlreadyExists {
			return fmt.Errorf("create AX gateway %s/%s: %w", atespace, name, createErr)
		}
		existing, err = c.axClient.GetGateway(ctx, &axv1alpha1.GetGatewayRequest{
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
	if _, err := c.axClient.UpdateGateway(ctx, &axv1alpha1.UpdateGatewayRequest{
		Gateway: desired,
	}); err != nil {
		return fmt.Errorf("update AX gateway %s/%s: %w", atespace, name, err)
	}
	return nil
}

// LockForTask returns the per-task lifecycle mutex.
func (c *Client) LockForTask(atespace, taskName string) *sync.Mutex {
	key := taskKey(atespace, taskName)
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	lk, ok := c.lifecycleLocks[key]
	if !ok {
		lk = &sync.Mutex{}
		c.lifecycleLocks[key] = lk
	}
	return lk
}

// AcquireTurn increments the active turn counter for a task and returns its mutex.
func (c *Client) AcquireTurn(atespace, taskName string) *sync.Mutex {
	key := taskKey(atespace, taskName)
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	c.activeTurns[key]++
	c.lastActive[key] = c.now()
	lk, ok := c.lifecycleLocks[key]
	if !ok {
		lk = &sync.Mutex{}
		c.lifecycleLocks[key] = lk
	}
	return lk
}

// ReleaseTurnAndMaybeSuspend decrements active turns and suspends the task when idle.
func (c *Client) ReleaseTurnAndMaybeSuspend(atespace, taskName string, taskLock *sync.Mutex) {
	key := taskKey(atespace, taskName)
	c.lifecycleMu.Lock()
	c.activeTurns[key]--
	remaining := c.activeTurns[key]
	if remaining < 0 {
		c.activeTurns[key] = 0
		remaining = 0
	}
	c.lastActive[key] = c.now()
	c.lifecycleMu.Unlock()
	if remaining > 0 {
		return
	}

	if taskLock == nil {
		taskLock = c.LockForTask(atespace, taskName)
	}
	taskLock.Lock()
	defer taskLock.Unlock()

	c.lifecycleMu.Lock()
	stillIdle := c.activeTurns[key] == 0
	c.lifecycleMu.Unlock()
	if !stillIdle {
		return
	}

	suspendCtx, cancel := context.WithTimeout(context.Background(), c.cfg.SuspendTimeout)
	defer cancel()
	if err := c.SuspendTask(suspendCtx, atespace, taskName); err != nil && c.cfg.Logger != nil {
		c.cfg.Logger.Warn("failed to suspend idle AX task", "atespace", atespace, "task", taskName, "err", err)
	}
}

// ReleaseTurnAndDelete decrements active turns and deletes the task when idle.
func (c *Client) ReleaseTurnAndDelete(atespace, taskName string, taskLock *sync.Mutex) {
	key := taskKey(atespace, taskName)
	c.lifecycleMu.Lock()
	c.activeTurns[key]--
	remaining := c.activeTurns[key]
	if remaining < 0 {
		c.activeTurns[key] = 0
		remaining = 0
	}
	c.lifecycleMu.Unlock()
	if remaining > 0 {
		return
	}

	if taskLock == nil {
		taskLock = c.LockForTask(atespace, taskName)
	}
	taskLock.Lock()
	defer taskLock.Unlock()

	c.lifecycleMu.Lock()
	stillIdle := c.activeTurns[key] == 0
	c.lifecycleMu.Unlock()
	if !stillIdle {
		return
	}

	delCtx, cancel := context.WithTimeout(context.Background(), c.cfg.DeleteTimeout)
	defer cancel()
	if _, err := c.axClient.DeleteTask(delCtx, &axv1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	}); err != nil && status.Code(err) != codes.NotFound && c.cfg.Logger != nil {
		c.cfg.Logger.Warn("failed to delete AX task", "atespace", atespace, "task", taskName, "err", err)
	}

	c.lifecycleMu.Lock()
	if c.activeTurns[key] == 0 {
		delete(c.activeTurns, key)
		delete(c.lastActive, key)
		delete(c.lifecycleLocks, key)
	}
	c.lifecycleMu.Unlock()
}

// SuspendTask suspends an AX task and ignores NotFound errors.
func (c *Client) SuspendTask(ctx context.Context, atespace, taskName string) error {
	_, err := c.axClient.SuspendTask(ctx, &axv1alpha1.SuspendTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("suspend AX task %s/%s: %w", atespace, taskName, err)
	}
	return nil
}

// DeleteTask deletes an AX task under its lifecycle lock and ignores NotFound errors.
func (c *Client) DeleteTask(ctx context.Context, atespace, taskName string) error {
	key := taskKey(atespace, taskName)
	taskLock := c.LockForTask(atespace, taskName)
	taskLock.Lock()
	defer taskLock.Unlock()

	_, err := c.axClient.DeleteTask(ctx, &axv1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("delete AX task %s/%s: %w", atespace, taskName, err)
	}

	c.lifecycleMu.Lock()
	if c.activeTurns[key] == 0 {
		delete(c.activeTurns, key)
		delete(c.lastActive, key)
		delete(c.lifecycleLocks, key)
	}
	c.lifecycleMu.Unlock()
	return nil
}

// CreateOrGetTask creates an AX task or returns the existing task on AlreadyExists.
func (c *Client) CreateOrGetTask(ctx context.Context, atespace, taskName string, labels map[string]string, spec *axv1alpha1.TaskSpec) (*axv1alpha1.Task, error) {
	created, err := c.axClient.CreateTask(ctx, &axv1alpha1.CreateTaskRequest{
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
		return c.axClient.GetTask(ctx, &axv1alpha1.GetTaskRequest{
			Atespace: atespace,
			Name:     taskName,
		})
	}
	return created, err
}

// EnsureAndResumeTask ensures the target AX task exists, resumes it with retry
// backoff on ResourceExhausted or transient errors, waits until it is ready,
// and returns its actor name and actor UID.
func (c *Client) EnsureAndResumeTask(
	ctx context.Context,
	atespace, targetTask string,
	taskLock *sync.Mutex,
	createFn TaskCreator,
) (actor, actorUID string, err error) {
	if taskLock == nil {
		taskLock = c.LockForTask(atespace, targetTask)
	}
	taskLock.Lock()
	defer taskLock.Unlock()

	task, err := c.axClient.GetTask(ctx, &axv1alpha1.GetTaskRequest{
		Atespace: atespace,
		Name:     targetTask,
	})
	if status.Code(err) == codes.NotFound && createFn != nil {
		task, err = createFn(ctx, atespace, targetTask)
	}
	if err != nil {
		return "", "", fmt.Errorf("get or create AX task %s/%s: %w", atespace, targetTask, err)
	}

	if IsTaskRunningAndReady(task) {
		return task.GetStatus().GetActor(), strings.TrimSpace(task.GetStatus().GetActorUid()), nil
	}

	if task.GetStatus().GetState() != axv1alpha1.TaskState_TASK_STATE_RUNNING {
		resumed, err := c.resumeWithBackoff(ctx, atespace, targetTask)
		if err != nil {
			return "", "", fmt.Errorf("resume AX task %s/%s: %w", atespace, targetTask, err)
		}
		if IsTaskRunningAndReady(resumed) {
			return resumed.GetStatus().GetActor(), strings.TrimSpace(resumed.GetStatus().GetActorUid()), nil
		}
	}

	lastResume := time.Now()
	ticker := time.NewTicker(c.cfg.ReadyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-ticker.C:
		}

		task, err = c.axClient.GetTask(ctx, &axv1alpha1.GetTaskRequest{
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
		if IsTaskRunningAndReady(task) {
			return task.GetStatus().GetActor(), strings.TrimSpace(task.GetStatus().GetActorUid()), nil
		}

		needsResume := task.GetStatus().GetState() != axv1alpha1.TaskState_TASK_STATE_RUNNING ||
			!HasTaskConditionTrue(task, axv1alpha1.ConditionWorkspaceReady)
		if needsResume && time.Since(lastResume) >= c.cfg.ReResumeInterval {
			lastResume = time.Now()
			resumed, resumeErr := c.resumeWithBackoff(ctx, atespace, targetTask)
			if resumeErr != nil && status.Code(resumeErr) != codes.FailedPrecondition {
				return "", "", fmt.Errorf("re-resume AX task %s/%s: %w", atespace, targetTask, resumeErr)
			}
			if IsTaskRunningAndReady(resumed) {
				return resumed.GetStatus().GetActor(), strings.TrimSpace(resumed.GetStatus().GetActorUid()), nil
			}
		}
	}
}

func (c *Client) resumeWithBackoff(ctx context.Context, atespace, targetTask string) (*axv1alpha1.Task, error) {
	deadline := time.Now().Add(c.cfg.ResumeRetryWindow)
	backoff := c.cfg.ResumeInitialBackoff
	for {
		task, err := c.axClient.ResumeTask(ctx, &axv1alpha1.ResumeTaskRequest{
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
		if backoff > c.cfg.ResumeMaxBackoff {
			backoff = c.cfg.ResumeMaxBackoff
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

// IsTaskRunningAndReady reports whether task is running with a non-empty actor
// and a True Ready condition.
func IsTaskRunningAndReady(task *axv1alpha1.Task) bool {
	if task == nil || task.GetStatus() == nil {
		return false
	}
	st := task.GetStatus()
	return st.GetState() == axv1alpha1.TaskState_TASK_STATE_RUNNING &&
		strings.TrimSpace(st.GetActor()) != "" &&
		HasTaskConditionTrue(task, axv1alpha1.ConditionReady)
}

// HasTaskConditionTrue reports whether task has condType set to True.
func HasTaskConditionTrue(task *axv1alpha1.Task, condType string) bool {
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

// SanitizeDNSLabel converts s into a lowercase DNS label.
func SanitizeDNSLabel(s string) string {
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

// ManagedTaskBase truncates baseTask so baseTask plus suffixLen fits in 63 bytes.
func ManagedTaskBase(baseTask string, suffixLen int) string {
	base := SanitizeDNSLabel(baseTask)
	maxBase := 63 - suffixLen
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-")
		if base == "" {
			base = "agent"
		}
	}
	return base
}

// SessionHash returns the 12-hex-character SHA-256 prefix of sessionID.
func SessionHash(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:])[:12]
}

// SessionTaskName builds a deterministic DNS-safe AX task name for one session.
func SessionTaskName(baseTask, sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		return baseTask
	}
	suffix := "-s-" + SessionHash(sessionID)
	return ManagedTaskBase(baseTask, len(suffix)) + suffix
}

// EphemeralTaskName builds a unique DNS-safe AX task name for one turn.
func EphemeralTaskName(baseTask string) (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate ephemeral AX task suffix: %w", err)
	}
	suffix := "-t-" + hex.EncodeToString(raw[:])
	return ManagedTaskBase(baseTask, len(suffix)) + suffix, nil
}

// IsManagedTaskName reports whether taskName matches the managed naming scheme
// for baseTask and taskMode.
func IsManagedTaskName(baseTask, taskMode, taskName string) bool {
	if strings.HasPrefix(taskName, "cluster-agent-") {
		return false
	}
	const suffixLen = 15 // "-s-" or "-t-" plus 12 hex characters
	base := ManagedTaskBase(baseTask, suffixLen)
	switch taskMode {
	case TaskModeSession:
		return strings.HasPrefix(taskName, base+"-s-")
	case TaskModeEphemeral:
		return strings.HasPrefix(taskName, base+"-t-")
	default:
		return false
	}
}
